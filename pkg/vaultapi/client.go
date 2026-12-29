// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package vaultapi is the controller's only reader of the vault: it asks
// vault-api's typed read endpoints instead of opening, walking or parsing the
// vault's files itself.
//
// ⚠️ The boundary this package exists to hold: no caller in this repo opens a
// file under the vault root. Two processes parsing the same frontmatter are two
// definitions of a task, and they drift — the vault-api index is the one
// definition, and a reader that disagrees with it is wrong by construction
// rather than by bug.
package vaultapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// requestTimeout bounds one TASK read — `ListTasks` and `GetTask`.
//
// ⚠️ It stays short on purpose. The task index builds synchronously in its
// constructor, so this bound is also the process's startup delay: a longer one
// stalls `init step=build-task-index` past the readiness probe and the whole
// binary never comes up (measured 2026-12-13 — raising it to 60 s failed the e2e
// BeforeSuite with `binary did not become ready` after 39 s).
//
// ⚠️ The cost is that a task list slower than this bound never loads, so a worker
// card cannot resolve to its task. That is the pre-existing behaviour and it is
// tracked separately: the fix is to make the read cheap, not to block startup on
// it.
const requestTimeout = 5 * time.Second

// pageListTimeout bounds the GOAL and TOPIC list reads.
//
// ⚠️ It must sit above the live endpoint's latency, and that is a correctness
// bound rather than a comfort setting: the goal scope treats a timeout as "the
// list could not be read", which it answers with "this session has no subject" —
// so a bound below the real latency silently reclassifies every topic manager as
// unowned. Measured 2026-12-13 against the live vault-api: `/api/v1/topics`
// 21.8 s / 3.0 s / 17.5 s and `/api/v1/goals` 3.9 s / 1.7 s / 0.04 s. The
// previous 5 s bound was under every topic read, which is why `ownerTierOf` fell
// through to `fleet` for every card whose subject was a topic manager.
//
// ⚠️ It bounds the BACKGROUND read only. `Pages` gives a request that arrives
// before any snapshot exists `coldReadTimeout` instead, because a caller on a
// render path must never wait this long — measured 2026-12-13: letting the first
// load use this bound stalled the board until the e2e suite's 10 s expectations
// failed.
const pageListTimeout = 60 * time.Second

// coldReadTimeout bounds the very first page-list read, the one a request pays
// because there is no snapshot to serve yet.
//
// ⚠️ A caller must not block longer than this on a vault read. The cost is that
// the first load usually fails against a slow vault-api and the board renders
// without goal links for one TTL; the background refresh that the next call
// starts populates the snapshot, and `Stale()` reports the degraded window.
const coldReadTimeout = 5 * time.Second

// DefaultBaseURL is the local vault-api the launchd service exposes.
const DefaultBaseURL = "http://127.0.0.1:9091"

// maxResponseBytes bounds one response body. The whole private-personal task
// list is a few megabytes; the limit guards against a misrouted request
// returning something enormous, not against a working constraint.
const maxResponseBytes = 64 << 20

// TaskFilter is the set of `GET /api/v1/tasks` query parameters this package
// sends.
//
// ⚠️ It is deliberately closed. vault-api refuses a parameter it does not know
// rather than ignoring it, so a filter field added here without a matching
// parameter is a 400 at runtime, not a silently wider match set.
type TaskFilter struct {
	// Vault narrows to one vault, e.g. `private-personal`. Empty reads every
	// indexed vault, which is almost never what a single-vault controller
	// wants: two vaults may hold a task of the same title.
	Vault string
	// Status narrows to one task status (`completed`, `in_progress`, …).
	Status string
	// Phase narrows to one phase (`execution`, `done`, …).
	Phase string
	// UpdatedSince returns only tasks whose page changed at or after this
	// instant — the incremental refresh the index used to get from fsnotify.
	UpdatedSince time.Time
	// Fresh rebuilds vault-api's index from the working tree before answering.
	// A caller that cannot tolerate a cached set asks for it; the cost is a
	// full rebuild, so it is not the default.
	Fresh bool
	// Fields projects each row to the named JSON fields vault-api serves,
	// cutting the payload and decode to what the caller reads. Every name must
	// be a served TaskItem JSON field: vault-api refuses an unknown name with
	// 400 unknown_field. Empty sends no projection and receives every field.
	Fields []string
}

// TaskItem is one task page as vault-api's list endpoint reports it.
//
// ⚠️ It is the LIST projection. The page body is not here — a task's subtask
// text (the production-touching marker) needs GetTask, which is one document
// per task rather than one per list entry.
type TaskItem struct {
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Path            string   `json:"path"`
	Status          string   `json:"status"`
	Phase           string   `json:"phase"`
	TaskType        string   `json:"task_type"`
	Stage           string   `json:"stage"`
	Assignee        string   `json:"assignee"`
	Goals           []string `json:"goals"`
	Cluster         *string  `json:"cluster"`
	Flag            bool     `json:"flag"`
	Running         bool     `json:"running"`
	Vault           string   `json:"vault"`
	UpdatedAt       string   `json:"updated_at"`
	CompletedDate   *string  `json:"completed_date"`
	BlockedBy       []string `json:"blocked_by"`
	Priority        int      `json:"priority"`
	DueDate         *string  `json:"due_date"`
	PlannedDate     *string  `json:"planned_date"`
	ClaudeSessionID string   `json:"claude_session_id"`
	// MetricsSessions is every session id the page records in its `metrics_sessions` list, in
	// declaration order.
	//
	// ⚠️ The task index anchors a task under EVERY session it records, not only
	// `claude_session_id`: a worker whose run appears only in `metrics_sessions` still
	// resolves to its task. Without this field a list-only index silently drops those
	// anchors.
	MetricsSessions []string `json:"metrics_sessions"`
	Mode            string   `json:"mode"`
	Role            string   `json:"role"`
	Stopped         bool     `json:"stopped"`
	FlagSetBy       string   `json:"flag_set_by"`
	// DeferDateRaw is the page's `defer_date` as written — a bare `YYYY-MM-DD` or
	// an RFC 3339 instant. The sweep gate classifier reads it to detect a
	// defer_date coming due (the `defer due` actionable transition).
	DeferDateRaw string `json:"defer_date_raw"`
}

// TaskDocument is one task page's full content: the typed frontmatter plus the
// markdown body below it.
type TaskDocument struct {
	ID          string                 `json:"id"`
	Title       string                 `json:"title"`
	Frontmatter map[string]interface{} `json:"frontmatter"`
	Body        string                 `json:"body"`
}

// PageDocument is one page's markdown as GET /api/v1/pages/{path} serves it.
//
// Only Content is declared, and deliberately: the endpoint also returns `links`
// and `embeds` for a renderer, which nothing here reads, and pinning them would
// make a renderer-shaped change break a parser that only wants the text. Content
// carries the whole page — the frontmatter block included — so a caller can read
// a body section the list endpoints do not serve (a topic's `## Goals`).
type PageDocument struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// GoalItem is one goal page as vault-api's list endpoint reports it.
type GoalItem struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Path   string   `json:"path"`
	Status string   `json:"status"`
	Phase  string   `json:"phase"`
	Themes []string `json:"themes"`
	// Topics is the goal page's frontmatter `topics:` list, raw as written (a
	// `[[wikilink]]` entry keeps its brackets). It is the typed field the
	// goal-to-topic resolver reads instead of parsing the page's frontmatter.
	Topics []string `json:"topics"`
	// MetricsSessions is every session id the page records in its
	// `metrics_sessions` list, in declaration order.
	MetricsSessions []string `json:"metrics_sessions"`
	Priority        int      `json:"priority"`
	Vault           string   `json:"vault"`
	Flag            bool     `json:"flag"`
	Running         bool     `json:"running"`
	ClaudeSessionID string   `json:"claude_session_id"`
	Role            string   `json:"role"`
	Mode            string   `json:"mode"`
	FlagSetBy       string   `json:"flag_set_by"`
}

// TopicItem is one topic page as vault-api's list endpoint reports it.
//
// ⚠️ Goals is the topic page's frontmatter `goals:` list, NOT its `## Goals`
// body — vault-api projects only the frontmatter key. The two disagree often:
// measured 2026-12-13, 1 of 37 topics carried `goals:` frontmatter while 29
// carried goals in the body, so a reader that trusts this field alone resolves
// almost nothing. Pages.TopicOfGoal is the reader: it checks this list first
// because it is free, then falls back to the body and to the goal's own
// `topics:`.
type TopicItem struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Path   string   `json:"path"`
	Status string   `json:"status"`
	Phase  string   `json:"phase"`
	Goals  []string `json:"goals"`
	Themes []string `json:"themes"`
	// MetricsSessions is every session id the page records in its
	// `metrics_sessions` list, in declaration order.
	MetricsSessions []string `json:"metrics_sessions"`
	Priority        int      `json:"priority"`
	Vault           string   `json:"vault"`
	Flag            bool     `json:"flag"`
	Running         bool     `json:"running"`
	ClaudeSessionID string   `json:"claude_session_id"`
	Role            string   `json:"role"`
	Mode            string   `json:"mode"`
	FlagSetBy       string   `json:"flag_set_by"`
}

// VaultInfo is one vault vault-cli's config declares, as GET /api/v1/vaults
// reports it: the name the list endpoints filter on and the vault's path on
// disk.
type VaultInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ListVaults returns the vaults the vault-api service serves.
//
// ⚠️ It is a package-level function, not a Client method: the vault list is
// configuration, not vault content, and adding it to Client would force every
// test fake in the repo to grow a stub for a call only the two CLI commands make.
func ListVaults(
	ctx context.Context,
	baseURL, gatewaySecret string,
) ([]VaultInfo, error) {
	c := newClient(baseURL, gatewaySecret)
	response, err := getJSON[listResponse[VaultInfo]](ctx, c, "/api/v1/vaults", nil)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list vaults failed")
	}
	return response.Items, nil
}

// Client reads the vault through vault-api.
//
//counterfeiter:generate -o ../../mocks/vaultapi-client.go --fake-name VaultAPIClient . Client
type Client interface {
	// ListTasks returns the tasks matching filter.
	ListTasks(ctx context.Context, filter TaskFilter) ([]TaskItem, error)
	// GetTask returns one task page's frontmatter and body.
	GetTask(ctx context.Context, id string) (TaskDocument, error)
	// ListGoals returns every goal page.
	ListGoals(ctx context.Context) ([]GoalItem, error)
	// ListTopics returns every topic page.
	ListTopics(ctx context.Context) ([]TopicItem, error)
	// GetPage returns one page's markdown by vault-relative path, e.g.
	// "23 Topics/Development Pipeline Throughput.md".
	//
	// ⚠️ `vault` is not optional in a multi-vault deployment. The list endpoints
	// report pages from every vault the service serves, while `/pages/{path}`
	// resolves against the PRIMARY vault unless told otherwise — so reading a
	// topic that lives in another vault without naming it answers 404, not 200.
	// Measured 2026-12-14: 330 such 404s in ~1 h, every one a topic the list had
	// just handed over. Pass the item's own `Vault`; an empty vault keeps the
	// single-vault behaviour.
	GetPage(ctx context.Context, vault, path string) (PageDocument, error)
}

// PageLookup reports whether a page exists in the vault. It is the narrow
// interface the board's subject check consumes; the concrete client satisfies
// it, and keeping it off Client avoids forcing every test fake to grow a stub.
//
//counterfeiter:generate -o ../../mocks/page-lookup.go --fake-name PageLookup . PageLookup
type PageLookup interface {
	PageExists(ctx context.Context, vault, path string) (bool, error)
}

// TopicMembersReader reads one topic page's declared `## Goals` members.
//
// ⚠️ It is a narrow interface on the same terms as PageLookup: the concrete
// client satisfies it, and keeping it off Client avoids forcing every test fake
// to grow a stub. vault-api parses the `## Goals` section server-side and serves
// it as `members` on the topic content route — the same field claude-wrapper's
// own sweep gate reads, so the two gates resolve one membership rather than two
// parsers of the same body.
//
//counterfeiter:generate -o ../../mocks/topic-members-reader.go --fake-name TopicMembersReader . TopicMembersReader
type TopicMembersReader interface {
	TopicMembers(ctx context.Context, vault, id string) ([]string, error)
}

// topicContent is the part of vault-api's topic content route this package
// reads.
type topicContent struct {
	Members []string `json:"members"`
}

// DecisionRecordCreator writes a Decision Record page through vault-api. It is
// a narrow interface on the same terms as PageLookup: only the writer needs it,
// so the big Client interface stays unchanged for the other callers' fakes.
//
//counterfeiter:generate -o ../../mocks/decision-record-creator.go --fake-name DecisionRecordCreator . DecisionRecordCreator
type DecisionRecordCreator interface {
	CreateDecisionRecord(
		ctx context.Context,
		request DecisionRecordRequest,
	) (DecisionRecordResponse, error)
}

// DecisionRecordRequest is the body of vault-api's POST /api/v1/decision-records.
// Title names the page (the server owns the filename), DedupKey makes a re-push
// reuse the existing page, and Content is the full markdown page.
type DecisionRecordRequest struct {
	Title    string `json:"title"`
	DedupKey string `json:"dedup_key"`
	Content  string `json:"content"`
}

// DecisionRecordResponse is vault-api's answer to a Decision Record create:
// the vault-relative path of the page and whether this call created it.
type DecisionRecordResponse struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

// decisionRecordTimeout bounds one Decision Record write. The write reaches
// git-rest and its commit window, so it gets more room than a read.
const decisionRecordTimeout = 30 * time.Second

// subjectLookupTimeout bounds one PageExists call. It sits on the board render
// path, so it must stay short: a slow vault-api degrades a row to "no link",
// never stalls the whole board.
const subjectLookupTimeout = 3 * time.Second

// listResponse is vault-api's envelope around every list endpoint.
type listResponse[T any] struct {
	Items           []T      `json:"items"`
	Total           int      `json:"total"`
	Warnings        Warnings `json:"warnings"`
	IndexAgeSeconds int64    `json:"index_age_seconds"`
	Vaults          []string `json:"vaults"`
}

// Warnings is the envelope's `warnings` field.
//
// ⚠️ It is a COUNT, not a list: vault-api declares `Warnings int` and documents
// it as "files excluded from the index because they could not be parsed or carry
// a value outside the enum" (vault-api pkg/model.go). This package declared it
// `[]string` once, and that single disagreement took the board down — every list
// decode failed with "cannot unmarshal number into Go struct field
// listResponse[...].warnings of type []string", the task index went empty, and
// /api/1.0/attention/board answered 500 then timed out writing it (2026-12-12,
// 18 459 log lines over ~1h15).
//
// ⚠️ So it decodes permissively on purpose. Nothing here reads the value, which
// means a shape this client does not expect can only ever cost a diagnostic —
// never the board — and the decode must never be what fails a list read. A
// number, a string list and null all decode; anything else is zero.
type Warnings int

// UnmarshalJSON accepts every shape the field has had on the wire. It never
// returns an error: the value is diagnostic, so an unrecognised shape is a zero,
// not a failed read of the items beside it.
func (w *Warnings) UnmarshalJSON(data []byte) error {
	// A JSON number (the producer's documented shape) and null both land here.
	var count float64
	if json.Unmarshal(data, &count) == nil {
		*w = Warnings(count)
		return nil
	}
	// A string list, in case a producer ever reports the excluded files by name
	// instead of counting them.
	var list []string
	if json.Unmarshal(data, &list) == nil {
		*w = Warnings(len(list))
		return nil
	}
	*w = 0
	return nil
}

// NewClient returns a client against baseURL. An empty baseURL falls back to
// DefaultBaseURL; an empty gatewaySecret sends no X-Gateway-Secret header,
// which is what the unauthenticated local service expects.
func NewClient(baseURL, gatewaySecret string) Client {
	return newClient(baseURL, gatewaySecret)
}

// NewPageLookup returns the narrow subject-existence lookup against vault-api,
// backed by the same concrete client NewClient builds.
func NewPageLookup(baseURL, gatewaySecret string) PageLookup {
	return newClient(baseURL, gatewaySecret)
}

// NewDecisionRecordCreator returns the narrow Decision Record writer against
// vault-api, backed by the same concrete client NewClient builds.
func NewDecisionRecordCreator(baseURL, gatewaySecret string) DecisionRecordCreator {
	return newClient(baseURL, gatewaySecret)
}

func newClient(baseURL, gatewaySecret string) *client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &client{
		baseURL:       strings.TrimRight(baseURL, "/"),
		gatewaySecret: gatewaySecret,
		httpClient:    &http.Client{Timeout: pageListTimeout},
	}
}

type client struct {
	baseURL       string
	gatewaySecret string
	httpClient    *http.Client

	// ageMu guards the lastIndexAge pair. One client is shared by every job in
	// the process, so the age is recorded under the lock rather than as a bare
	// field.
	ageMu         sync.Mutex
	lastIndexAge  int64
	lastIndexAgeS bool
}

// LastIndexAgeSeconds reports the `index_age_seconds` carried by the most recent
// list response this client decoded, and whether any list response was seen.
//
// ⚠️ It is deliberately NOT on the Client interface. The age is a property of a
// response this client already read, and adding a method to the interface would
// force every test fake in the repo to grow a stub for it. Callers that need the
// signal type-assert it.
func (c *client) LastIndexAgeSeconds() (int64, bool) {
	c.ageMu.Lock()
	defer c.ageMu.Unlock()
	return c.lastIndexAge, c.lastIndexAgeS
}

// recordIndexAge stores the age one list response carried.
func (c *client) recordIndexAge(seconds int64) {
	c.ageMu.Lock()
	defer c.ageMu.Unlock()
	c.lastIndexAge = seconds
	c.lastIndexAgeS = true
}

// ListTasks implements Client.
func (c *client) ListTasks(ctx context.Context, filter TaskFilter) ([]TaskItem, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	query := url.Values{}
	if filter.Vault != "" {
		query.Set("vault", filter.Vault)
	}
	if filter.Status != "" {
		query.Set("status", filter.Status)
	}
	if filter.Phase != "" {
		query.Set("phase", filter.Phase)
	}
	if !filter.UpdatedSince.IsZero() {
		query.Set("updated_since", filter.UpdatedSince.UTC().Format(time.RFC3339))
	}
	if filter.Fresh {
		query.Set("fresh", "1")
	}
	if len(filter.Fields) > 0 {
		query.Set("fields", strings.Join(filter.Fields, ","))
	}
	response, err := getJSON[listResponse[TaskItem]](ctx, c, "/api/v1/tasks", query)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list tasks failed")
	}
	c.recordIndexAge(response.IndexAgeSeconds)
	return response.Items, nil
}

// GetTask implements Client.
func (c *client) GetTask(ctx context.Context, id string) (TaskDocument, error) {
	if strings.TrimSpace(id) == "" {
		return TaskDocument{}, errors.New(ctx, "get task: id is empty")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	document, err := getJSON[TaskDocument](
		ctx, c, "/api/v1/tasks/"+url.PathEscape(id), nil,
	)
	if err != nil {
		return TaskDocument{}, errors.Wrapf(ctx, err, "get task %s failed", id)
	}
	return document, nil
}

// ListGoals implements Client.
func (c *client) ListGoals(ctx context.Context) ([]GoalItem, error) {
	response, err := getJSON[listResponse[GoalItem]](ctx, c, "/api/v1/goals", nil)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list goals failed")
	}
	c.recordIndexAge(response.IndexAgeSeconds)
	return response.Items, nil
}

// ListTopics implements Client.
func (c *client) ListTopics(ctx context.Context) ([]TopicItem, error) {
	response, err := getJSON[listResponse[TopicItem]](ctx, c, "/api/v1/topics", nil)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list topics failed")
	}
	c.recordIndexAge(response.IndexAgeSeconds)
	return response.Items, nil
}

// GetPage implements Client.
func (c *client) GetPage(ctx context.Context, vault, path string) (PageDocument, error) {
	if strings.TrimSpace(path) == "" {
		return PageDocument{}, errors.New(ctx, "get page: path is empty")
	}
	query := url.Values{}
	if strings.TrimSpace(vault) != "" {
		query.Set("vault", vault)
	}
	document, err := getJSON[PageDocument](
		ctx, c, "/api/v1/pages/"+escapePagePath(path), query,
	)
	if err != nil {
		return PageDocument{}, errors.Wrapf(ctx, err, "get page %s failed", path)
	}
	return document, nil
}

// TopicMembers implements TopicMembersReader: the `members` vault-api parses
// from the topic page's `## Goals` section.
//
// ⚠️ The route is `GET /api/v1/topics/{id}/content`, not the list projection:
// the list's `goals` field is the page's frontmatter key only, and 4 of the 5
// topics measured on 2026-12-26 declare their goals only in the body. `vault`
// is passed as the query qualifier because the list endpoints report pages from
// every vault the service serves.
func (c *client) TopicMembers(ctx context.Context, vault, id string) ([]string, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New(ctx, "topic members: id is empty")
	}
	query := url.Values{}
	if strings.TrimSpace(vault) != "" {
		query.Set("vault", vault)
	}
	payload, err := getJSON[topicContent](
		ctx, c, "/api/v1/topics/"+url.PathEscape(id)+"/content", query,
	)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "topic members %s failed", id)
	}
	return payload.Members, nil
}

// PageExists reports whether vault-api holds a page at the vault-relative path.
//
// ⚠️ A 404 is the answer "absent" and every other non-2xx is an error: reading
// an unreachable or unready vault-api as "absent" would silently drop every
// subject link from the board.
func (c *client) PageExists(ctx context.Context, vault, path string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, nil
	}
	query := url.Values{}
	if strings.TrimSpace(vault) != "" {
		query.Set("vault", vault)
	}
	target := c.baseURL + "/api/v1/pages/" + escapePagePath(path)
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	requestCtx, cancel := context.WithTimeout(ctx, subjectLookupTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		return false, errors.Wrapf(ctx, err, "build request %s failed", path)
	}
	if c.gatewaySecret != "" {
		request.Header.Set("X-Gateway-Secret", c.gatewaySecret)
	}
	request.Header.Set("Accept", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		glog.V(2).Infof("vault-api /api/v1/pages/%s failed: %v", path, err)
		return false, errors.Wrapf(ctx, err, "request %s failed", path)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return false, errors.Wrapf(ctx, err, "read %s body failed", path)
	}
	switch response.StatusCode {
	case http.StatusOK:
		glog.V(3).Infof("vault-api /api/v1/pages/%s exists=true", path)
		return true, nil
	case http.StatusNotFound:
		glog.V(3).Infof("vault-api /api/v1/pages/%s exists=false", path)
		return false, nil
	default:
		if isUnreadyIndexAnswer(response.StatusCode, body) {
			return false, &UnreadyIndexError{
				Path:   "/api/v1/pages/" + path,
				Status: response.StatusCode,
				Body:   string(body),
			}
		}
		return false, errors.Errorf(
			ctx, "request %s answered %d: %s",
			path, response.StatusCode, truncate(string(body)),
		)
	}
}

// CreateDecisionRecord writes a Decision Record page through vault-api.
func (c *client) CreateDecisionRecord(
	ctx context.Context,
	request DecisionRecordRequest,
) (DecisionRecordResponse, error) {
	var zero DecisionRecordResponse
	payload, err := json.Marshal(request)
	if err != nil {
		return zero, errors.Wrap(ctx, err, "encode decision record request failed")
	}
	requestCtx, cancel := context.WithTimeout(ctx, decisionRecordTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		c.baseURL+"/api/v1/decision-records",
		bytes.NewReader(payload),
	)
	if err != nil {
		return zero, errors.Wrap(ctx, err, "build decision record request failed")
	}
	if c.gatewaySecret != "" {
		req.Header.Set("X-Gateway-Secret", c.gatewaySecret)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	response, err := c.httpClient.Do(req)
	if err != nil {
		glog.V(2).Infof("vault-api /api/v1/decision-records failed: %v", err)
		return zero, errors.Wrap(ctx, err, "create decision record failed")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return zero, errors.Wrap(ctx, err, "read decision record response failed")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		glog.V(2).Infof(
			"vault-api /api/v1/decision-records answered %d: %s",
			response.StatusCode, truncate(string(body)),
		)
		return zero, errors.Errorf(
			ctx, "decision record answered %d: %s",
			response.StatusCode, truncate(string(body)),
		)
	}
	var decoded DecisionRecordResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return zero, errors.Wrap(ctx, err, "decode decision record response failed")
	}
	glog.V(3).Infof(
		"vault-api /api/v1/decision-records answered %s created=%t",
		decoded.Path, decoded.Created,
	)
	return decoded, nil
}

// escapePagePath escapes each segment of a vault-relative path and leaves the
// separators alone.
//
// ⚠️ Not url.PathEscape on the whole string: it encodes the slashes too, and the
// server's `{path:.+}` route then sees one segment named
// "23%20Topics%2FSome%20Topic.md" and answers 404. Only the spaces and other
// reserved bytes inside a segment need escaping.
func escapePagePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// UnreadyIndexError reports that vault-api answered from an index that is not
// ready yet, as opposed to failing for any other reason.
//
// ⚠️ It exists so a caller can tell "the index could not answer" from "the index
// answered and the page is not in it". Before this type both arrived as one
// opaque string, and the sweep gate reported an unready index as
// `no subject page` for every subject in flight (2026-12-13, 28 of 34 ledgers).
type UnreadyIndexError struct {
	// Path is the request path that was answered unready.
	Path string
	// Status is the HTTP status vault-api answered with.
	Status int
	// Body is the truncated response body, which carries vault-api's own
	// `{"status":"starting"}` marker when that is how it reported unreadiness.
	Body string
}

// Error implements error.
func (e *UnreadyIndexError) Error() string {
	return "vault-api index not ready: " + e.Path +
		" answered " + strconv.Itoa(e.Status) + ": " + truncate(e.Body)
}

// UnreadyIndexErrorOf returns the UnreadyIndexError err is or wraps, or nil.
func UnreadyIndexErrorOf(err error) *UnreadyIndexError {
	var target *UnreadyIndexError
	if errors.As(err, &target) {
		return target
	}
	return nil
}

// isUnreadyIndexAnswer reports whether a non-2xx answer means the index is not
// ready: the service's own 503, or any answer whose body carries the
// `{"status":"starting"}` marker.
func isUnreadyIndexAnswer(status int, body []byte) bool {
	if status == http.StatusServiceUnavailable {
		return true
	}
	return strings.Contains(string(body), `"status":"starting"`)
}

// getJSON performs one GET and decodes the JSON body into T.
//
// A non-2xx answer is an error carrying the status, never an empty slice: the
// callers distinguish "the vault holds nothing" (a legal answer) from "vault-api
// could not answer" (a degraded read), and an empty slice for both would erase
// that distinction at the one place it is still visible.
func getJSON[T any](
	ctx context.Context,
	c *client,
	path string,
	query url.Values,
) (T, error) {
	var zero T
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return zero, errors.Wrapf(ctx, err, "build request %s failed", path)
	}
	if c.gatewaySecret != "" {
		request.Header.Set("X-Gateway-Secret", c.gatewaySecret)
	}
	request.Header.Set("Accept", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		// One line per boundary call, on both outcomes: the error is returned
		// with context, but a caller that swallows it would otherwise leave no
		// trace that vault-api was ever asked.
		glog.V(2).Infof("vault-api %s failed: %v", path, err)
		return zero, errors.Wrapf(ctx, err, "request %s failed", path)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return zero, errors.Wrapf(ctx, err, "read %s body failed", path)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if isUnreadyIndexAnswer(response.StatusCode, body) {
			return zero, &UnreadyIndexError{
				Path:   path,
				Status: response.StatusCode,
				Body:   string(body),
			}
		}
		return zero, errors.Errorf(
			ctx, "request %s answered %d: %s",
			path, response.StatusCode, truncate(string(body)),
		)
	}
	var decoded T
	if err := json.Unmarshal(body, &decoded); err != nil {
		return zero, errors.Wrapf(ctx, err, "decode %s failed", path)
	}
	glog.V(3).Infof("vault-api %s answered %d bytes", path, len(body))
	return decoded, nil
}

// errorBodyLimit is how many bytes of an error body an error message carries.
const errorBodyLimit = 200

// truncate shortens s to at most errorBodyLimit bytes for an error message.
func truncate(s string) string {
	if len(s) <= errorBodyLimit {
		return s
	}
	return s[:errorBodyLimit] + "…"
}
