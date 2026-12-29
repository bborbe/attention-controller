// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sweepGateVaultName returns the vault-api vault name for a vault given as
// either the enumerator's vault path or the name itself.
//
// ⚠️ vault-api keys vaults by NAME (`private-personal`) while the subject
// enumerator reports the vault PATH
// (`…/vaults/private-personal`, stamped on
// SweepGateSubject.Vault by the daemon subject lister). The classifier passes
// the subject's vault straight through, so comparing `goal.Vault != vault`
// against the path matched no goal and no topic and every change-wake failed
// open with `no subject page` (measured 2026-12-15).
func sweepGateVaultName(vault string) string {
	trimmed := strings.TrimRight(vault, "/")
	if trimmed == "" {
		return ""
	}
	return filepath.Base(trimmed)
}

// SweepGateSubjectBranch is which kind of page a subject resolved to.
type SweepGateSubjectBranch string

const (
	// SweepGateSubjectGoal is a goal page: its own name is the only member.
	SweepGateSubjectGoal SweepGateSubjectBranch = "goal"
	// SweepGateSubjectTopic is a topic page: its declared `## Goals` list is the
	// membership.
	SweepGateSubjectTopic SweepGateSubjectBranch = "topic"
)

// SweepGateIndexStaleThreshold is the index age above which a subject that is
// missing from the lists is reported as an unready index rather than as a
// genuine absence.
//
// ⚠️ It is a named constant, not a literal at the call site: the spec asserts on
// this value and the pull request cites it. It sits far above the healthy steady
// state measured on 2026-12-14 (`index_age_seconds` = 10 on two reads of
// `/api/v1/goals`) and below the rebuild window that produced the 2026-12-13
// flap, where every subject in flight failed open for ~30 minutes.
const SweepGateIndexStaleThreshold = 5 * time.Minute

// sweepGateIndexAgeReporter is the optional capability a vault-api client
// exposes when it can report how old the index behind its last list response
// was.
//
// ⚠️ Optional on purpose. The age belongs to a response the concrete client
// already decoded, so it is NOT part of `vaultapi.Client`: adding it there would
// force every test fake in the repo to grow a stub for a signal only this
// resolver reads.
type sweepGateIndexAgeReporter interface {
	LastIndexAgeSeconds() (int64, bool)
}

// SweepGateResolveSubject resolves `subject` to its branch and member names.
//
// The gate's subject list unions the declared-manager state (which records
// `branch: goal`) with the topic pages, so a GOAL subject reaches this gate by
// design. A resolver that only knew topics would raise on a goal subject and
// drive the fail-open path on every tick.
//
// ⚠️ Both-match and no-match are refusals, never a silent preference. Goal and
// topic titles are not namespaced, so a name held by both is a real ambiguity,
// and picking one would gate a tree the operator did not name.
//
// ⚠️ "No match" splits into two reasons. A missing subject on a READY index is
// `no subject page`; the same miss on an unready index (a 503, a
// `{"status":"starting"}` body, or an `index_age_seconds` above
// SweepGateIndexStaleThreshold) is an unready index. Reporting both as
// `no subject page` is what made a 30-minute index flap look like 28 subjects
// whose pages had been deleted (2026-12-13).
func SweepGateResolveSubject(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
	subject string,
) (SweepGateSubjectBranch, []string, error) {
	vault = sweepGateVaultName(vault)
	goals, err := client.ListGoals(ctx)
	if err != nil {
		return "", nil, sweepGateResolveListError(ctx, err, subject, "goals")
	}
	topics, err := client.ListTopics(ctx)
	if err != nil {
		return "", nil, sweepGateResolveListError(ctx, err, subject, "topics")
	}

	isGoal := false
	for _, goal := range goals {
		if goal.Vault != vault || goal.Title != subject {
			continue
		}
		isGoal = true
		break
	}

	var topic *vaultapi.TopicItem
	for i := range topics {
		if topics[i].Vault != vault || topics[i].Title != subject {
			continue
		}
		topic = &topics[i]
		break
	}

	switch {
	case isGoal && topic != nil:
		return "", nil, errors.Errorf(
			ctx,
			"ambiguous subject: %q resolves as both a goal and a topic",
			subject,
		)
	case isGoal:
		return SweepGateSubjectGoal, []string{subject}, nil
	case topic != nil:
		members, err := sweepGateTopicMembers(ctx, client, topic)
		if err != nil {
			return "", nil, errors.Wrapf(ctx, err, "resolve topic %q failed", subject)
		}
		return SweepGateSubjectTopic, members, nil
	}
	if reason := sweepGateStaleIndexReason(client); reason != "" {
		return "", nil, errors.Errorf(ctx, "resolve subject %q failed: %s", subject, reason)
	}
	return "", nil, errors.Errorf(
		ctx,
		"no subject page for %q in 24 Goals/ or 23 Topics/",
		subject,
	)
}

// sweepGateTopicMembers returns a topic subject's member set: the `## Goals`
// section vault-api parses for the topic content route, unioned with the page's
// frontmatter `goals:` list.
//
// ⚠️ The list projection's `goals` field is the page's FRONTMATTER key only,
// and 4 of the 5 topics measured on 2026-12-26 declare their goals only in the
// `## Goals` body. A resolver that trusts `topic.Goals` alone returns an empty
// member set for them, tracks zero rows and reports "nothing changed" forever
// (measured: `echo-sky-run` resolved 0 rows against claude-wrapper's 239). The
// `## Goals` members come from vault-api's topic content route — the same
// `members` field claude-wrapper's own gate reads — so both gates resolve one
// membership.
//
// ⚠️ The frontmatter list stays in the union so a topic that declares goals
// only in frontmatter still resolves; when both exist they are deduplicated by
// bare title (the frontmatter form is a raw wikilink, the body form a bare
// title).
//
// ⚠️ A failed content read is an ERROR, never a silent fall back to the
// frontmatter list: a topic with no frontmatter `goals:` would resolve zero
// rows and report a zero-row fail-open instead of the real read failure.
func sweepGateTopicMembers(
	ctx context.Context,
	client vaultapi.Client,
	topic *vaultapi.TopicItem,
) ([]string, error) {
	members := append([]string(nil), topic.Goals...)
	reader, ok := client.(vaultapi.TopicMembersReader)
	if !ok {
		return members, nil
	}
	section, err := reader.TopicMembers(ctx, topic.Vault, topic.ID)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read ## Goals members for topic %q failed", topic.Title)
	}
	seen := make(map[string]struct{}, len(members)+len(section))
	merged := make([]string, 0, len(members)+len(section))
	for _, member := range append(members, section...) {
		title := sweepGateMemberTitle(member)
		if title == "" {
			continue
		}
		if _, ok := seen[title]; ok {
			continue
		}
		seen[title] = struct{}{}
		merged = append(merged, member)
	}
	return merged, nil
}

// sweepGateResolveListError is the reason a list read failed. An unready index
// keeps its own text, which names the index and the answer that proved it.
func sweepGateResolveListError(
	ctx context.Context,
	err error,
	subject string,
	kind string,
) error {
	if unready := vaultapi.UnreadyIndexErrorOf(err); unready != nil {
		return errors.Wrapf(ctx, unready, "resolve subject %q failed", subject)
	}
	return errors.Wrapf(ctx, err, "resolve subject %q: list %s failed", subject, kind)
}

// sweepGateStaleIndexReason reports the unready-index reason when the client's
// last list response carried an age above the threshold, and the empty string
// otherwise (including when the client cannot report an age at all).
func sweepGateStaleIndexReason(client vaultapi.Client) string {
	reporter, ok := client.(sweepGateIndexAgeReporter)
	if !ok {
		return ""
	}
	age, seen := reporter.LastIndexAgeSeconds()
	if !seen || age <= int64(SweepGateIndexStaleThreshold/time.Second) {
		return ""
	}
	return fmt.Sprintf(
		"vault-api index is stale: index_age_seconds=%d exceeds %d, "+
			"so a missing subject may only mean the index is not ready",
		age, int64(SweepGateIndexStaleThreshold/time.Second),
	)
}

// SweepGateResolveTracked returns the tasks a member set tracks.
//
// A member may be a goal (admits tasks whose `goals:` name it) or a task (admits
// itself). Selection is the list read; every selected row then costs one
// `GetTask` for the body-derived fields the verdict reads.
//
// ⚠️ The script walked `25 Tasks/` and cached `{goals}` per file because a full
// re-read was ~2.9 M file reads per loop pass. Over vault-api the selection is the
// list endpoint's own job, so the cache has no counterpart here — and none is
// wanted: the index is the one definition of a task, and a second cache would be
// a second one.
func SweepGateResolveTracked(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
	members []string,
) ([]*SweepGateTask, error) {
	items, err := client.ListTasks(ctx, vaultapi.TaskFilter{Vault: sweepGateVaultName(vault)})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "resolve tracked: list tasks failed")
	}
	memberSet := make(map[string]struct{}, len(members))
	for _, member := range members {
		if title := sweepGateMemberTitle(member); title != "" {
			memberSet[title] = struct{}{}
		}
	}

	tracked := make([]*SweepGateTask, 0, len(items))
	for _, item := range items {
		if !sweepGateIsMember(item, memberSet) {
			continue
		}
		task, err := sweepGateReadTask(ctx, client, item)
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "resolve tracked: read task %q failed", item.Title)
		}
		tracked = append(tracked, task)
	}
	sort.Slice(tracked, func(i, j int) bool { return tracked[i].Name < tracked[j].Name })
	return tracked, nil
}

// sweepGateMemberTitle returns the bare title a member or a task's `goals:`
// entry names, with the wikilink brackets, any alias and the YAML quotes
// stripped.
//
// ⚠️ vault-api returns `goals:` entries as the raw wikilinks the page carries
// (`[[Some Goal]]`), while a goal subject's member is the bare title
// (`Some Goal`). Comparing the raw strings matched nothing for a goal subject,
// so a resolved goal tracked zero tasks (snapshot `tasks: {}`, 2026-12-18).
func sweepGateMemberTitle(raw string) string {
	entry := strings.TrimSpace(raw)
	if len(entry) >= 2 {
		first, last := entry[0], entry[len(entry)-1]
		if (first == '"' || first == '\'') && first == last {
			entry = strings.TrimSpace(entry[1 : len(entry)-1])
			if first == '\'' {
				entry = strings.ReplaceAll(entry, "''", "'")
			}
		}
	}
	if open := strings.Index(entry, "[["); open >= 0 {
		rest := entry[open+2:]
		if end := strings.Index(rest, "]]"); end >= 0 {
			entry = rest[:end]
		}
	}
	if alias := strings.Index(entry, "|"); alias >= 0 {
		entry = entry[:alias]
	}
	return strings.TrimSpace(entry)
}

// sweepGateIsMember reports whether one list row belongs to the member set: the
// row is a declared task entry, or one of its goals is a member.
func sweepGateIsMember(item vaultapi.TaskItem, memberSet map[string]struct{}) bool {
	if _, ok := memberSet[sweepGateMemberTitle(item.Title)]; ok {
		return true
	}
	for _, goal := range item.Goals {
		if _, ok := memberSet[sweepGateMemberTitle(goal)]; ok {
			return true
		}
	}
	return false
}

// sweepGateReadTask builds one tracked row from the list projection plus the
// page body.
func sweepGateReadTask(
	ctx context.Context,
	client vaultapi.Client,
	item vaultapi.TaskItem,
) (*SweepGateTask, error) {
	document, err := client.GetTask(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	task := &SweepGateTask{
		Name:         item.Title,
		Status:       item.Status,
		Phase:        item.Phase,
		Session:      item.ClaudeSessionID,
		SessionIDs:   sweepGateSessionIDs(item.ClaudeSessionID, item.MetricsSessions),
		Goals:        append([]string(nil), item.Goals...),
		ProgressHash: SweepGateProgressHash(document.Body),
		Met:          SweepGateCheckboxCount(document.Body),
		UpdatedAt:    sweepGateUpdatedAt(item.UpdatedAt),
		DeferDate:    item.DeferDateRaw,
		Liveness:     SweepGateLivenessNone,
	}
	// A task's log file, when it exists, is the sweep's change signal: a worker
	// that logs to its log file no longer writes `# Progress` on the page, so
	// hashing the page would read a working worker as stuck.
	content, hasLog, err := sweepGateReadLogFile(ctx, client, item)
	if err != nil {
		return nil, err
	}
	if hasLog {
		task.HasLog = true
		task.ProgressHash = SweepGateLogProgressHash(content)
	}
	return task, nil
}

// sweepGatePageExistence is the narrow vault-api capability that tells an
// absent page from a failed read. The concrete client implements it; a fake
// that does not gets the original read error propagated.
type sweepGatePageExistence interface {
	PageExists(ctx context.Context, vault, path string) (bool, error)
}

// sweepGateReadLogFile reads the task's log file through vault-api.
//
// An absent log file or an empty body answers "no log file", which keeps the
// page as the change signal exactly as today. A read ERROR is returned so the
// tick fails open: a transient vault-api failure must never fall back to the
// page — a log-backed task whose page has not moved would read as stuck on
// that tick.
func sweepGateReadLogFile(
	ctx context.Context,
	client vaultapi.Client,
	item vaultapi.TaskItem,
) (string, bool, error) {
	path := SweepGateLogPath(item.Title)
	page, err := client.GetPage(ctx, item.Vault, path)
	if err != nil {
		lookup, ok := client.(sweepGatePageExistence)
		if !ok {
			return "", false, err
		}
		exists, lookupErr := lookup.PageExists(ctx, item.Vault, path)
		if lookupErr != nil {
			return "", false, lookupErr
		}
		if exists {
			return "", false, err
		}
		return "", false, nil
	}
	if strings.TrimSpace(page.Content) == "" {
		return "", false, nil
	}
	return page.Content, true, nil
}

// sweepGateUpdatedAt parses the list projection's `updated_at`. An unparseable
// instant is the zero time, which the idle-stuck rule then reads as "no age to
// measure" rather than as an ancient page.
func sweepGateUpdatedAt(raw string) time.Time {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}
	}
	instant, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return instant
}

// sweepGateSessionIDs is the row's whole id set: `claude_session_id` first, then
// each session id the list projection carries in `metrics_sessions`, deduplicated
// in declaration order.
//
// ⚠️ The reader that defines `—` reads exactly these two places, and the gate
// must not read a narrower set than the cell's own definition names.
func sweepGateSessionIDs(own string, metricsSessions []string) []string {
	ids := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	appendID := func(id string) {
		id = strings.Trim(strings.TrimSpace(id), "'\"")
		if id == "" || id == "null" || id == "~" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	appendID(own)
	for _, id := range metricsSessions {
		appendID(id)
	}
	return ids
}
