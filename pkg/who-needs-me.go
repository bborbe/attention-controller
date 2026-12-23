// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// whoNeedsMeTimeFormat is the wire timestamp format for this feed.
const whoNeedsMeTimeFormat = "2006-01-02T15:04:05Z07:00"

// Source status values for the per-source block.
const (
	// sourceOK means the read succeeded.
	sourceOK = "ok"
	// sourceFailed means the read was attempted and failed.
	sourceFailed = "failed"
)

// WhoNeedsMeSources reports whether each host read succeeded, so a caller can
// tell "no sessions" from "registry down".
type WhoNeedsMeSources struct {
	// Store is the attention store read.
	Store string `json:"store"`
	// Registry is the session-registry read.
	Registry string `json:"registry"`
	// Panes is the WezTerm pane listing.
	Panes string `json:"panes"`
}

// WhoNeedsMeRow is one open attention item joined to its provenance, as DATA.
//
// ⚠️ This is not a rendering: every field is a structured value the caller
// formats itself. A JSON envelope around one rendered feed would satisfy a
// content-type check while being exactly the renderer the charter forbids.
type WhoNeedsMeRow struct {
	// ItemID is the store's item id (unchanged from /api/1.0/attention). In
	// replay mode it equals DedupKey, because there is no store id.
	ItemID string `json:"item_id"`
	// DedupKey is the event log's item id — the classifiers' join key.
	DedupKey string `json:"dedup_key"`
	// SessionID is the session the item belongs to, or "".
	SessionID string `json:"session_id"`
	// Kind is `permission` or `question`; `ack` items are omitted.
	Kind string `json:"kind"`
	// Text is the operator-facing payload.
	Text string `json:"text"`
	// State is the item's lifecycle state.
	State string `json:"state"`
	// CreatedAt is the creation instant, RFC3339.
	CreatedAt string `json:"created_at"`
	// AgeSeconds is the whole seconds since CreatedAt.
	AgeSeconds int64 `json:"age_seconds"`
	// Pane is the resolved, owned pane id, or "".
	Pane string `json:"pane"`
	// PaneListingUnreadable is whether the pane listing failed on this read, so
	// a recorded pane could not be validated.
	PaneListingUnreadable bool `json:"pane_listing_unreadable"`
	// RecordedPane is the pane the event recorded, unvalidated, or "".
	RecordedPane string `json:"recorded_pane"`
	// Routable is whether the recorded pane is proven to be this session's.
	Routable bool `json:"routable"`
	// SessionName is the registry's user-chosen name for the session, or "".
	SessionName string `json:"session_name"`
	// Host is the producer's machine.
	Host string `json:"host"`
	// Cwd is the producer's working directory.
	Cwd string `json:"cwd"`
	// Tool is the tool the producer was waiting on, when this is a tool gate.
	Tool string `json:"tool"`
	// Task is the vault task title this session is anchored to, or "".
	Task string `json:"task"`
	// Goal is the task's first goal title, or "".
	Goal string `json:"goal"`
	// Topic is the goal's topic title, or "".
	Topic string `json:"topic"`
	// Options are the choices a message item offers, verbatim.
	Options []string `json:"options,omitempty"`
	// Headless reports whether the session is a headless worker.
	Headless bool `json:"headless"`
	// Target is the item's controller-computed routing target (`operator`,
	// `goal:<title>`, `topic:<title>`, `fleet`), or "" when it has none.
	//
	// ⚠️ **This is the field a manager's gate feed filters on.** The target model
	// routes every item to exactly one tier, and a manager's feed renders only the
	// items whose target is its own subject — a consumer that cannot see `target`
	// cannot tell its own cards from every other manager's. `omitempty` is
	// deliberate: an item with no target reads as the operator's (the board's own
	// fail-open), and a consumer that finds the key absent must treat it that way.
	Target string `json:"target,omitempty"`
	// Source names where this row came from: `store` or `event-log`.
	Source string `json:"source"`
	// Replayed is true on the store-down fallback.
	Replayed bool `json:"replayed"`
}

// WhoNeedsMeSession is one registry session, reduced to the fields the callers'
// `--ages` and `--pane-for` sub-commands derive.
type WhoNeedsMeSession struct {
	// SessionID is the registry key.
	SessionID string `json:"session_id"`
	// Name is the name the session holds now, or "".
	Name string `json:"name"`
	// AgeState is the session's transcript classification: `quiet` when the
	// transcript is stale (or absent), `active` when fresh, `unknown` when the
	// read failed. It carries the same value as Classification so a consumer that
	// already reads age_state gets the real signal, not the constant "ok".
	AgeState string `json:"age_state"`
	// Classification is `quiet` | `active` | `unknown` | `ambiguous` — the
	// `--ages` verdict for this session.
	Classification string `json:"classification"`
	// AgeSeconds is the seconds since the transcript's last write; 0 when absent.
	AgeSeconds int64 `json:"age_seconds"`
	// Pane is the pane id whose title equals the session's name, or "".
	Pane string `json:"pane"`
}

// WhoNeedsMeSectionRow is one row in a rendered section, as DATA.
//
// ⚠️ This is not a rendering: it is the typed record a caller formats itself.
// The sections it fills are `board_missing`, `rendered_panels`, `stuck`,
// `reapable`, `idle_turn_ended` and `last_closers` — the six the Python
// `who-needs-me.py` renders beyond `needs-you`.
type WhoNeedsMeSectionRow struct {
	// ItemID is the record's item id (the event log's `item_id`).
	ItemID string `json:"item_id"`
	// SessionID is the session the record belongs to, or "".
	SessionID string `json:"session_id"`
	// Kind is `permission`, `question`, `idle` or `tool`.
	Kind string `json:"kind"`
	// Event is the harness event that wrote the record (`Stop`, …), or "".
	Event string `json:"event,omitempty"`
	// Detail is the record's human-readable detail, single-lined.
	Detail string `json:"detail"`
	// Pane is the record's pane id, or "".
	Pane string `json:"pane,omitempty"`
	// AgeSeconds is the whole seconds since the record's timestamp.
	AgeSeconds int64 `json:"age_seconds"`
	// CreatedAt is the record's timestamp, RFC3339.
	CreatedAt string `json:"created_at"`
	// Closer is the session's live `👤 You:` closer line, or the record detail.
	Closer string `json:"closer,omitempty"`
	// Class is the `last_closers` class: `ask`, `routine`, `parked-wait` or
	// `none`. Empty on every other section.
	Class string `json:"class,omitempty"`
}

// WhoNeedsMePane is one live WezTerm pane.
type WhoNeedsMePane struct {
	// PaneID is WezTerm's pane number.
	PaneID int `json:"pane_id"`
	// Title is the pane's title.
	Title string `json:"title"`
}

// WhoNeedsMeFeed is the whole answer.
type WhoNeedsMeFeed struct {
	// Source is `store` or `event-log`.
	Source string `json:"source"`
	// Sources reports whether each host read succeeded.
	Sources WhoNeedsMeSources `json:"sources"`
	// GeneratedAt is the instant this answer was built, RFC3339.
	GeneratedAt string `json:"generated_at"`
	// Items are the open gates, oldest first.
	Items []WhoNeedsMeRow `json:"items"`
	// Sessions are the registry sessions.
	Sessions []WhoNeedsMeSession `json:"sessions"`
	// Panes is the live pane listing.
	Panes []WhoNeedsMePane `json:"panes"`
	// RenderedPanels is the `Rendered panels` section: `Stop`-written closer
	// panels still waiting on the operator.
	RenderedPanels []WhoNeedsMeSectionRow `json:"rendered_panels"`
	// Stuck is the `Probably stuck > Nm` section: tool calls open past the
	// threshold.
	Stuck []WhoNeedsMeSectionRow `json:"stuck"`
	// Reapable is the `Reapable` section: close gates whose anchored task is done.
	Reapable []WhoNeedsMeSectionRow `json:"reapable"`
	// IdleTurnEnded is the `Idle, turn ended` section.
	IdleTurnEnded []WhoNeedsMeSectionRow `json:"idle_turn_ended"`
	// LastClosers is the `Last closers` section: one row per live session, its
	// last-turn closer and class (`ask` / `routine` / `parked-wait` / `none`).
	LastClosers []WhoNeedsMeSectionRow `json:"last_closers"`
	// BoardMissing is the `Board card missing` section: open gates the event log
	// holds and the store did not card.
	BoardMissing []WhoNeedsMeSectionRow `json:"board_missing"`
}

//counterfeiter:generate -o ../mocks/who-needs-me-reader.go --fake-name WhoNeedsMeReader . WhoNeedsMeReader

// WhoNeedsMeReader answers the who-needs-me data feed.
type WhoNeedsMeReader interface {
	// Read returns the joined feed. It never fails on a store outage: it falls
	// back to the hook-written event logs and names that source.
	Read(ctx context.Context) (WhoNeedsMeFeed, error)
}

// NewWhoNeedsMeReader creates the reader over the store, the provenance
// resolver, the pane lister, the transcript reader and the registry.
//
// ⚠️ The vault task status is read through vault-api (`client` + `vaultName`),
// never from a vault file: an empty vaultName disables that read, matching the
// rest of the process's vault-api wiring.
func NewWhoNeedsMeReader(
	store AttentionStore,
	provenance ProvenanceResolver,
	panes PaneLister,
	transcripts TranscriptReader,
	sessionsDir string,
	stateDir string,
	client vaultapi.Client,
	vaultName string,
	now libtime.CurrentDateTimeGetter,
) WhoNeedsMeReader {
	return &whoNeedsMeReader{
		store:       store,
		provenance:  provenance,
		panes:       panes,
		transcripts: transcripts,
		sessionsDir: sessionsDir,
		stateDir:    stateDir,
		now:         now,
		caches:      newWhoNeedsMeCaches(client, vaultName),
	}
}

type whoNeedsMeReader struct {
	store       AttentionStore
	provenance  ProvenanceResolver
	panes       PaneLister
	transcripts TranscriptReader
	sessionsDir string
	stateDir    string
	now         libtime.CurrentDateTimeGetter
	caches      *whoNeedsMeCaches

	// feedMu guards the memoised feed and the one in-flight build. The feed is a
	// read-only view built from the store, the state dir and the transcript
	// tree; building it measured 0.28 s per request on 2026-12-21 (0.15 s of it
	// the state-dir listing scan), so a repeat request inside whoNeedsMeFeedTTL
	// returns the last feed.
	feedMu   sync.Mutex
	feed     *WhoNeedsMeFeed
	feedAt   time.Time
	inflight *feedBuild
}

// feedBuild is one in-flight feed build shared by every concurrent reader.
// The build runs on its own context (the caller's cancellation detached, with
// its own bounded timeout) so the first caller's disconnect does not fail the
// build: it runs on to its bound and fills the memo, so the next caller gets
// the result instead of restarting the work from zero.
type feedBuild struct {
	done chan struct{}
	feed WhoNeedsMeFeed
	err  error
	// waiters counts the callers blocked in waitBuild on this build, guarded by
	// feedMu. A spec waits on it so it cancels or panics only once a waiter is
	// really inside waitBuild.
	waiters int
}

// whoNeedsMeFeedTTL bounds how stale a memoised feed may be.
const whoNeedsMeFeedTTL = 10 * time.Second

// whoNeedsMeBuildTimeout is the upper bound of one feed build. A build whose
// callers have all timed out keeps running to this bound and fills the memo:
// measured on 2026-12-23 an uncontended build took 4.3 s cold and 1.0 s warm on
// this host, well under the callers' 15 s curl timeout, so this is a ceiling
// rather than an expected duration.
const whoNeedsMeBuildTimeout = 60 * time.Second

// whoNeedsMeRetainedBytesBound is the ceiling the who-needs-me feed's retained
// memory must stay under when driven with many rows and large transcripts. The
// feed keeps only derived facts: one 256 KiB transcript tail per session held
// across a build would put 64 sessions at ~16 MiB, over this bound.
const whoNeedsMeRetainedBytesBound = 8 << 20

// Read returns the who-needs-me feed, memoised for whoNeedsMeFeedTTL, falling
// back to the event log when the store is down.
func (r *whoNeedsMeReader) Read(ctx context.Context) (WhoNeedsMeFeed, error) {
	if r.now != nil {
		now := r.now.Now().Time()
		r.feedMu.Lock()
		if r.feed != nil && !now.Before(r.feedAt) &&
			now.Sub(r.feedAt) < whoNeedsMeFeedTTL {
			feed := *r.feed
			r.feedMu.Unlock()
			return feed, nil
		}
		r.feedMu.Unlock()
	}
	return r.readShared(ctx)
}

// readShared joins the one in-flight build, or starts it when none runs. The
// first caller runs the build itself; the rest wait on its done channel.
//
// ⚠️ One build at a time. Before this every concurrent request ran its own
// build (measured 2026-12-23: 6 to 14 `whoNeedsMeReader.Read` goroutines in
// flight, 340 MB in `readTranscriptWindow` flat, heap 717 MB against a 512 MiB
// GOMEMLIMIT), because the memo lock was released before build() and the 10 s
// memo is shorter than a build. A caller that times out stops waiting; the
// build itself keeps running to whoNeedsMeBuildTimeout and fills the memo, so
// the next caller receives its result instead of starting over.
func (r *whoNeedsMeReader) readShared(ctx context.Context) (WhoNeedsMeFeed, error) {
	if err := checkCanceled(ctx); err != nil {
		return WhoNeedsMeFeed{}, err
	}
	r.feedMu.Lock()
	if b := r.inflight; b != nil {
		b.waiters++
		r.feedMu.Unlock()
		return r.waitBuild(ctx, b)
	}
	buildCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), whoNeedsMeBuildTimeout,
	)
	b := &feedBuild{done: make(chan struct{})}
	r.inflight = b
	r.feedMu.Unlock()
	defer cancel()

	feed, err := r.buildRecovered(buildCtx)
	r.publishBuild(b, feed, err)
	if err == nil && ctx.Err() != nil {
		return WhoNeedsMeFeed{}, errors.Wrap(ctx, ctx.Err(), "who-needs-me read cancelled")
	}
	return feed, err
}

// buildRecovered runs build and converts a panic into an error, so a panicking
// build still publishes its outcome: inflight is cleared and done is closed,
// and every waiter gets an error instead of waiting until the process
// restarts. The panic is logged with its stack through glog, the repo's
// non-fatal reporting path — never swallowed silently.
func (r *whoNeedsMeReader) buildRecovered(ctx context.Context) (WhoNeedsMeFeed, error) {
	var (
		feed WhoNeedsMeFeed
		err  error
	)
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				glog.Errorf("who-needs-me: build panicked: %v\n%s", rec, debug.Stack())
				feed = WhoNeedsMeFeed{}
				err = errors.Errorf(ctx, "who-needs-me build panicked: %v", rec)
			}
		}()
		feed, err = r.build(ctx)
	}()
	return feed, err
}

// waitBuild blocks until the shared build finishes or the waiter's caller
// leaves. Leaving does not cancel the build: it continues to its own bound and
// fills the memo for the next caller.
func (r *whoNeedsMeReader) waitBuild(
	ctx context.Context,
	b *feedBuild,
) (WhoNeedsMeFeed, error) {
	defer func() {
		r.feedMu.Lock()
		b.waiters--
		r.feedMu.Unlock()
	}()
	select {
	case <-b.done:
		return b.feed, b.err
	case <-ctx.Done():
		select {
		case <-b.done:
			return b.feed, b.err
		default:
		}
		return WhoNeedsMeFeed{}, errors.Wrap(ctx, ctx.Err(), "who-needs-me read cancelled")
	}
}

// publishBuild publishes the build's result to every waiter and memoises the
// feed on success only, so a failed build is retried by the next caller rather
// than served for the TTL.
func (r *whoNeedsMeReader) publishBuild(b *feedBuild, feed WhoNeedsMeFeed, err error) {
	b.feed, b.err = feed, err
	r.feedMu.Lock()
	if err == nil && r.now != nil {
		f := feed
		r.feed = &f
		r.feedAt = r.now.Now().Time()
	}
	if r.inflight == b {
		r.inflight = nil
	}
	r.feedMu.Unlock()
	close(b.done)
}

// build builds the feed once: the store read, falling back to the event log
// when the store is down.
func (r *whoNeedsMeReader) build(ctx context.Context) (WhoNeedsMeFeed, error) {
	items, err := r.store.Read(ctx)
	if err != nil {
		// A build that hit whoNeedsMeBuildTimeout is not a store outage: do not
		// fall back to the event log for a build that is already over.
		if cancelErr := checkCanceled(ctx); cancelErr != nil {
			return WhoNeedsMeFeed{}, cancelErr
		}
		// A stopped store must blind no manager. The source is named so a caller
		// cannot mistake a replay for a live read.
		glog.V(2).Infof("who-needs-me: store read failed, using event log: %v", err)
		return r.fallback(ctx)
	}
	return r.fromStore(ctx, items)
}

// fromStore joins the store's open items to provenance and the host snapshot.
func (r *whoNeedsMeReader) fromStore(ctx context.Context, items Items) (WhoNeedsMeFeed, error) {
	now := r.now.Now().Time()
	provenances := r.provenance.Resolve(ctx, items)
	rows := make([]WhoNeedsMeRow, 0, len(items))
	for _, item := range items {
		row, ok := rowFromItem(item, provenances[item.ItemID], now)
		if !ok {
			continue
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt < rows[j].CreatedAt })
	sessions, panes, panesByID, sources := r.hostSnapshot(ctx, now)
	// The store's carded set is the session ids it returned, keyed the way the
	// script's store_session_ids keys them (the item's ProducerID); the event
	// log's uncarded gates are `board_missing`.
	carded := make(map[string]struct{}, len(items))
	for _, item := range items {
		if sessionID := storeItemSessionID(item); sessionID != "" {
			carded[sessionID] = struct{}{}
		}
	}
	sections := r.buildSections(
		ctx, now, storeNeeds(items, provenances), carded, true,
		liveSessionSet(sessions), sources.Registry == sourceOK,
		panesByID, sessionPanesOf(sessions),
	)
	// A cancelled build returns an error rather than a partial feed, so the
	// cancelled result is neither memoised nor served to a waiter.
	if err := checkCanceled(ctx); err != nil {
		return WhoNeedsMeFeed{}, err
	}
	return WhoNeedsMeFeed{
		Source: "store",
		Sources: WhoNeedsMeSources{
			Store:    sourceOK,
			Registry: sources.Registry,
			Panes:    sources.Panes,
		},
		GeneratedAt:    now.Format(whoNeedsMeTimeFormat),
		Items:          rows,
		Sessions:       sessions,
		Panes:          panes,
		RenderedPanels: sections.RenderedPanels,
		Stuck:          sections.Stuck,
		Reapable:       sections.Reapable,
		IdleTurnEnded:  sections.IdleTurnEnded,
		LastClosers:    sections.LastClosers,
		BoardMissing:   sections.BoardMissing,
	}, nil
}

// rowFromItem projects one store item plus its provenance into a row.
func rowFromItem(item Item, provenance Provenance, now time.Time) (WhoNeedsMeRow, bool) {
	kind, ok := kindFromMechanism(item.AnswerMechanism)
	if !ok {
		// An `ack` is not a gate; rendering it as one would invent a block.
		return WhoNeedsMeRow{}, false
	}
	return WhoNeedsMeRow{
		ItemID:                string(item.ItemID),
		DedupKey:              string(item.DedupKey),
		SessionID:             sessionIDFromItem(item),
		Kind:                  kind,
		Text:                  singleLine(string(item.Payload)),
		State:                 string(item.State),
		CreatedAt:             item.CreatedAt.Time().UTC().Format(whoNeedsMeTimeFormat),
		AgeSeconds:            int64(now.Sub(item.CreatedAt.Time()).Seconds()),
		Pane:                  provenance.Pane,
		PaneListingUnreadable: provenance.PaneListingUnreadable,
		RecordedPane:          provenance.RecordedPane,
		Routable:              provenance.Routable,
		SessionName:           singleLine(provenance.SessionName),
		Host:                  singleLine(provenance.Host),
		Cwd:                   singleLine(provenance.Cwd),
		Tool:                  singleLine(provenance.Tool),
		Task:                  singleLine(provenance.TaskName),
		Goal:                  singleLine(provenance.GoalName),
		Topic:                 singleLine(provenance.TopicName),
		Options:               optionsOf(item),
		Headless:              provenance.Headless,
		Target:                string(item.Target),
		Source:                "store",
	}, true
}

// singleLine collapses a value's whitespace runs — including newlines — to
// single spaces, so no data field carries a multi-line preformatted feed (AC1).
func singleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// kindFromMechanism maps the store's mechanism enum to the reader's kind
// vocabulary; `ack` maps to nothing.
func kindFromMechanism(mechanism AnswerMechanism) (string, bool) {
	switch mechanism {
	case PermissionAnswerMechanism:
		return "permission", true
	case MessageAnswerMechanism:
		return "question", true
	default:
		return "", false
	}
}

// optionsOf returns a message item's option labels, or nil.
func optionsOf(item Item) []string {
	if len(item.Options) == 0 {
		return nil
	}
	labels := make([]string, 0, len(item.Options))
	for _, option := range item.Options {
		labels = append(labels, option.Label)
	}
	return labels
}

// hostSnapshot reads the registry and the pane listing. It returns the pane
// listing both as rows and as the id-keyed map the liveness filter reads; the
// map is nil when the listing failed (the script's `pmap is None`).
func (r *whoNeedsMeReader) hostSnapshot(
	ctx context.Context,
	now time.Time,
) ([]WhoNeedsMeSession, []WhoNeedsMePane, map[int]Pane, WhoNeedsMeSources) {
	panesByID, panesErr := r.panes.List(ctx)
	sources := WhoNeedsMeSources{Registry: sourceOK, Panes: sourceOK}
	if panesErr != nil {
		// ⚠️ A failed listing is not "no panes" — it makes no claim at all.
		glog.V(2).Infof("who-needs-me: pane listing failed: %v", panesErr)
		sources.Panes = sourceFailed
		panesByID = nil
	}
	names, err := readSessionNamesWithError(ctx, r.sessionsDir)
	if err != nil {
		sources.Registry = sourceFailed
	}
	sessions := make([]WhoNeedsMeSession, 0, len(names))
	// One pass for every session's transcript path. Calling transcripts.Path per
	// session globs the whole project tree per session — O(sessions × files),
	// which saturated the process (2026-11-19); Paths builds the same answer from
	// a single scan.
	paths := r.transcripts.Paths()
	for sessionID, entry := range names {
		sessions = append(sessions, r.sessionRow(sessionID, entry, panesByID, paths, now))
	}
	sort.SliceStable(
		sessions,
		func(i, j int) bool { return sessions[i].SessionID < sessions[j].SessionID },
	)
	return sessions, paneRows(panesByID), panesByID, sources
}

// sessionPanesOf maps a registered session id to its resolved pane, the input
// `resolveMissingPanes` uses to fill an empty recorded pane.
func sessionPanesOf(sessions []WhoNeedsMeSession) map[string]string {
	out := make(map[string]string, len(sessions))
	for _, session := range sessions {
		if session.Pane != "" {
			out[session.SessionID] = session.Pane
		}
	}
	return out
}

// sessionRow builds one session row, including its transcript age and pane.
func (r *whoNeedsMeReader) sessionRow(
	sessionID string,
	entry sessionName,
	panesByID map[int]Pane,
	paths map[string]string,
	now time.Time,
) WhoNeedsMeSession {
	// An absent transcript is honestly stale (`quiet`), a failed read is
	// `unknown` — the same two-fact split the script's `_transcript_age_read`
	// keeps. `age_state` carries the classification so an existing consumer gets
	// the real signal.
	row := WhoNeedsMeSession{SessionID: sessionID, Name: entry.Name}
	row.Classification, row.AgeSeconds = classifyTranscript(paths[sessionID], now)
	row.AgeState = row.Classification
	row.Pane = resolveSessionPane(panesByID, entry.Name)
	return row
}

// classifyTranscript returns the session's `--ages` classification and age from
// its transcript path: `quiet` when the transcript is absent or stale, `active`
// when fresh, `unknown` when the stat fails.
func classifyTranscript(path string, now time.Time) (string, int64) {
	if path == "" {
		return "quiet", 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return "unknown", 0
	}
	age := int64(now.Sub(info.ModTime()).Seconds())
	if age >= stallTranscriptSeconds {
		return "quiet", age
	}
	return "active", age
}

// resolveSessionPane finds the pane whose glyph-stripped title equals the
// session's name and which the session provably owns.
func resolveSessionPane(panesByID map[int]Pane, name string) string {
	if name == "" {
		return ""
	}
	wanted := StripStatusGlyph(name)
	for paneID, pane := range panesByID {
		if StripStatusGlyph(pane.Title) != wanted {
			continue
		}
		if !OwnsPane(panesByID, paneID, name) {
			continue
		}
		return strconv.Itoa(paneID)
	}
	return ""
}

// liveSessionSet is the session-id set the session registry reports, which is
// the liveness membership the open/recent record window keeps regardless of
// age. A session without a resolved pane (headless, unnamed, title-mismatched)
// is still live.
func liveSessionSet(sessions []WhoNeedsMeSession) map[string]struct{} {
	out := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		out[session.SessionID] = struct{}{}
	}
	return out
}

// paneRows flattens the pane listing into a stable, sorted slice.
func paneRows(panesByID map[int]Pane) []WhoNeedsMePane {
	rows := make([]WhoNeedsMePane, 0, len(panesByID))
	for paneID, pane := range panesByID {
		rows = append(rows, WhoNeedsMePane{PaneID: paneID, Title: pane.Title})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].PaneID < rows[j].PaneID })
	return rows
}

// fallback folds every session's event log into currently-open items.
//
// ⚠️ The source is `event-log` and every row carries Replayed, so a caller can
// tell a replayed gate from a live one — a fallback that announced nothing
// would be indistinguishable from a healthy store.
func (r *whoNeedsMeReader) fallback(ctx context.Context) (WhoNeedsMeFeed, error) {
	now := r.now.Now().Time()
	records, err := r.foldEventLogs(ctx)
	if err != nil {
		return WhoNeedsMeFeed{}, errors.Wrap(ctx, err, "fold event logs failed")
	}
	rows := make([]WhoNeedsMeRow, 0, len(records))
	for _, record := range records {
		row, ok := rowFromEvent(record, now)
		if !ok {
			continue
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt < rows[j].CreatedAt })
	// ⚠️ The host snapshot is still readable when only the store is down, so the
	// fallback populates sessions/panes and their source status too — AC1's
	// arrays and per-source block must hold on this path, not only the store path.
	sessions, panes, panesByID, hostSources := r.hostSnapshot(ctx, now)
	sections := r.buildSections(
		ctx, now, nil, nil, false,
		liveSessionSet(sessions), hostSources.Registry == sourceOK,
		panesByID, sessionPanesOf(sessions),
	)
	if err := checkCanceled(ctx); err != nil {
		return WhoNeedsMeFeed{}, err
	}
	return WhoNeedsMeFeed{
		Source: "event-log",
		Sources: WhoNeedsMeSources{
			Store:    sourceFailed,
			Registry: hostSources.Registry,
			Panes:    hostSources.Panes,
		},
		GeneratedAt:    now.Format(whoNeedsMeTimeFormat),
		Items:          rows,
		Sessions:       sessions,
		Panes:          panes,
		RenderedPanels: sections.RenderedPanels,
		Stuck:          sections.Stuck,
		Reapable:       sections.Reapable,
		IdleTurnEnded:  sections.IdleTurnEnded,
		LastClosers:    sections.LastClosers,
		BoardMissing:   sections.BoardMissing,
	}, nil
}

// foldEventLogs reads every `<sid>.events.jsonl` under the state dir and
// returns the open records, using the repo's one event decoder.
func (r *whoNeedsMeReader) foldEventLogs(ctx context.Context) ([]EventIngestRecord, error) {
	if r.stateDir == "" {
		return nil, nil
	}
	paths, err := filepath.Glob(filepath.Join(r.stateDir, "*.events.jsonl"))
	if err != nil {
		return nil, errors.Wrap(ctx, err, "glob event logs failed")
	}
	out := make([]EventIngestRecord, 0, len(paths))
	for _, path := range paths {
		select {
		case <-ctx.Done():
			return out, nil
		default:
		}
		out = append(out, foldEventFile(path)...)
	}
	return out, nil
}

// foldEventFile folds one log into its open records.
func foldEventFile(path string) []EventIngestRecord {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	// ⚠️ The LAST record per item id decides: a key opened, closed, then
	// RE-opened has its last record Open and must stay open. Tracking separate
	// opened/closed sets dropped it, which the spec's "last record per dedup key
	// has Open: true" rule forbids.
	last := map[string]EventIngestRecord{}
	for _, raw := range strings.Split(string(content), "\n") {
		record, ok := decodeEventRecord([]byte(raw))
		if !ok {
			continue
		}
		last[record.ItemID] = record
	}
	open := make([]EventIngestRecord, 0, len(last))
	for _, record := range last {
		if record.Open {
			open = append(open, record)
		}
	}
	return open
}

// rowFromEvent projects one folded event record into a fallback row.
func rowFromEvent(record EventIngestRecord, now time.Time) (WhoNeedsMeRow, bool) {
	if record.Kind != "permission" && record.Kind != "question" {
		// Only real gates are rows; `idle` and tool records are not.
		return WhoNeedsMeRow{}, false
	}
	created := now.UTC()
	if record.TS != nil {
		created = time.Unix(int64(*record.TS), 0).UTC()
	}
	return WhoNeedsMeRow{
		ItemID:     record.ItemID,
		DedupKey:   record.ItemID,
		SessionID:  record.SessionID,
		Kind:       record.Kind,
		Text:       singleLine(record.Detail),
		State:      "open",
		CreatedAt:  created.Format(whoNeedsMeTimeFormat),
		AgeSeconds: int64(now.Sub(created).Seconds()),
		Source:     "event-log",
		Replayed:   true,
	}, true
}
