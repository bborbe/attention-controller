// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

//counterfeiter:generate -o ../mocks/task-index.go --fake-name TaskIndex . TaskIndex

// TaskIndex resolves the vault task a session is anchored to.
//
// The vault is the only source that knows *what* a session is working on: the
// event log and the session registry both describe where a session runs, and
// neither names the task behind it.
//
// ⚠️ It is an index rather than a lookup because the join is the expensive
// half. The vault holds thousands of task files and each candidate must be
// examined to see which session it records, so the set is read once and every
// page load is a map hit.
//
// ⚠️ It reads the vault through vault-api only — `ListTasks`, `ListGoals`,
// `ListTopics` and, for the production-touching marker, `GetTask`. Nothing here
// opens a file under the vault root: two processes parsing the same frontmatter
// are two definitions of a task, and they drift.
type TaskIndex interface {
	// Lookup returns the task recorded for sessionID. ok is false when the
	// session anchors no task: an unnamed or unknown session, a vault that was
	// not configured, or one that could not be read.
	Lookup(sessionID string) (Task, bool)
	// SubjectTitles returns every goal title and every topic title the vault
	// holds — the set a manager session's name can name. Worker coverage needs
	// the whole set to decide whether a truncated registry name identifies
	// exactly one subject.
	SubjectTitles() []string
}

// Task is the vault task a session is anchored to, plus the rung above it.
type Task struct {
	// Name is the task's title, which is its filename without the `.md`
	// suffix.
	Name string
	// Path is the task file's path relative to the vault root, e.g.
	// `25 Tasks/Fix the board.md`.
	Path string
	// GoalName is the title of the goal the task names first in its `goals:`
	// list. Empty when the task names no goal, when no entry is a valid
	// wikilink, or when no file of that title exists under `24 Goals/`.
	GoalName string
	// GoalPath is the goal file's path relative to the vault root, e.g.
	// `24 Goals/Fix the board.md`. Empty exactly when GoalName is.
	GoalPath string
	// Goals is every title the task's `goals:` list names that exists as a goal
	// file, in declaration order. GoalName is its first entry.
	//
	// ⚠️ It exists for worker coverage, which must consider every declared goal:
	// claude-supervisor's `manager_on_chain` walks the whole `goals:` list, so a
	// task whose second goal has a live manager is covered. Reading GoalName
	// alone would call that worker uncovered and put its card on the board.
	Goals []string
	// TopicName is the title of the topic page that lists this goal under its
	// `## Goals` heading. Empty when no topic lists it.
	TopicName string
	// TopicPath is the topic file's path relative to the vault root, e.g.
	// `23 Topics/Attention Board Polish.md`. Empty exactly when TopicName is.
	TopicPath string
	// ProductionTouching reports whether this task's own page declares a
	// production-touching step — the operator's authored
	// `- [ ] ⚠️ production-touching — <command>` marker on one of the task's
	// subtask lines. It costs one `GetTask` per anchored task, because the marker
	// lives in the page body rather than in the list projection.
	ProductionTouching bool
}

type taskIndex struct {
	// ctx is the context a refresh runs under. Lookup carries no context of its
	// own, so when it finds the serving index past its refresh window it passes
	// this construction context — the same context the boot build ran under.
	ctx context.Context
	// client reads the vault through vault-api.
	client vaultapi.Client
	// vaultName is the vault-api name tasks are filtered on.
	vaultName string
	// stale records that the last vault-api refresh failed. It is read by the
	// board row so a degraded picture is visible rather than silently old.
	stale bool
	// currentDateTimeGetter stamps each published index and measures the refresh
	// windows. Injected, never time.Now(), so the bounds are testable.
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	// mu guards the fields below. It is an RWMutex because Lookup is a map hit on
	// the common path and many renders read it concurrently, while only a
	// refresh's swap takes the write side.
	mu sync.RWMutex
	// refreshMu serialises refreshes so a burst of lookups that all observe a
	// lapsed window performs ONE read of the vault. Callers that find it held
	// serve the published index; only when none exists yet do they wait. It is never held while a reader takes mu: install takes mu
	// inside it, in that order only.
	refreshMu sync.Mutex
	// builtAt is the clock reading at which the serving index was published.
	builtAt libtime.DateTime
	// resyncedAt is the clock reading at which the serving index was last built
	// from a COMPLETE read, and it is the clock the resync window measures from.
	//
	// ⚠️ It is deliberately NOT builtAt. Every delta refresh installs and so moves
	// builtAt; measuring the resync window from builtAt therefore reset the
	// 5-minute clock every 30 s, and on a busy daemon the complete read NEVER
	// fired. Measured 2026-12-14 by SC4(b): a renamed probe page still resolved
	// under its old name and a deleted one still resolved at all, both six minutes
	// after the change — a delete or rename was invisible forever, which is the
	// one thing the delta read cannot see.
	resyncedAt libtime.DateTime
	// lastAttemptAt is the clock reading of the most recent refresh ATTEMPT,
	// successful or not. refreshDue consults it so a failing build cannot turn a
	// per-window refresh into a per-lookup one.
	//
	// ⚠️ It is deliberately NOT builtAt. builtAt doubles as the delta window —
	// buildFromAPI copies it into `UpdatedSince` — so advancing it on a failure
	// would start the next delta AFTER the window that failed and silently drop
	// every task that changed during it. This field tracks the attempt; builtAt
	// keeps tracking the last SUCCESSFUL build.
	lastAttemptAt libtime.DateTime
	// bySession maps a session id to the task it anchors.
	bySession map[string]taskEntry
	// byPath holds every indexed task keyed by its vault-relative path, carrying
	// the sessions it was indexed under. It is the source of truth bySession is
	// derived from by the tie-break in recomputeSession.
	byPath map[string]taskCandidate
	// bySessionPaths maps a session id to the paths indexed under it, so the
	// winner for one session is recomputed from that session's own candidates —
	// measured at most 6 in the live vault — rather than scanning every indexed
	// task.
	bySessionPaths map[string]map[string]struct{}
	// goals is the set of titles the vault holds as goal files under
	// `24 Goals/`. It is the existence guard a task's `goals:` entry must pass
	// before it resolves: the title comes from frontmatter, so it is never
	// trusted as a path. A nil or empty set resolves no goal.
	goals map[string]struct{}
	// goalTopics maps a goal title to the topic page that lists it under its
	// `## Goals` heading. A nil or empty map resolves no topic.
	goalTopics map[string]goalTopic
	// topics is the set of titles the vault holds as topic pages under
	// `23 Topics/`. A nil or empty set holds no topic.
	topics map[string]struct{}
	// markers remembers each task's production-touching verdict by task id and
	// page `updated_at`, so a complete rebuild re-reads only the pages that
	// changed since the verdict was recorded — see production-touching-cache.go.
	// It is shared across builds (every fresh index carries the serving one's
	// pointer) and survives an install.
	markers *productionTouchingCache
}

// taskEntry is one indexed task: the task itself plus the only other field
// read, kept solely to break a tie between tasks sharing a session id.
type taskEntry struct {
	task     Task
	terminal bool
	// declaredGoals is the task's `goals:` list as wikilink titles, in order and
	// unfiltered by whether each title exists as a goal file.
	declaredGoals []string
}

// taskCandidate is one indexed task: its entry plus every session it was
// indexed under, so a refresh can recompute the winner for every session it
// touches without re-reading the vault.
//
// ⚠️ A page is indexed under more than one session because the vault records
// more than one: the `claude_session_id` stamp plus a `metrics_sessions` entry
// for every work-on that ran against it.
type taskCandidate struct {
	sessionIDs []string
	// stampID is the task's `claude_session_id`, or "" when the page records
	// only metrics_sessions entries. It ranks a candidate above one that merely
	// lists the session in metrics_sessions — the stamp is the explicit
	// ownership record, the metrics entry is a weaker one.
	stampID string
	entry   taskEntry
}

// install swaps a freshly built index's maps in as the serving index and stamps
// it at the current clock reading. It takes the write lock, so a reader sees
// either the whole previous index or the whole new one, never a half-built one.
func (t *taskIndex) install(fresh *taskIndex) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bySession = fresh.bySession
	t.byPath = fresh.byPath
	t.bySessionPaths = fresh.bySessionPaths
	t.goals = fresh.goals
	t.goalTopics = fresh.goalTopics
	t.topics = fresh.topics
	t.builtAt = t.currentDateTimeGetter.Now()
}

// Lookup returns the task recorded for sessionID.
//
// An unknown session is an ordinary miss, and an empty sessionID is a miss too:
// no task is ever indexed under "".
//
// ⚠️ The common path is a map hit and calls nothing. The vault-api read happens
// only when the serving index is older than the refresh window — see
// refreshFromAPI.
func (t *taskIndex) Lookup(sessionID string) (Task, bool) {
	if t == nil {
		return Task{}, false
	}
	if t.refreshDue() {
		t.refreshFromAPI(t.ctx)
	}
	t.mu.RLock()
	entry, ok := t.bySession[sessionID]
	t.mu.RUnlock()
	if !ok {
		return Task{}, false
	}
	return entry.task, true
}

// addCandidate records one candidate under every session the task records and
// re-derives each of those sessions' winner.
//
// ⚠️ A path already indexed is FORGOTTEN first, so a refresh that moves a task
// from one session to another drops the old anchor rather than leaving it
// pointing at the rewritten page. Without that, a page whose session id changed
// stayed resolvable under its previous session forever.
func (t *taskIndex) addCandidate(path, stampID string, sessionIDs []string, entry taskEntry) {
	if previous, ok := t.byPath[path]; ok {
		t.forgetSessions(path, previous.sessionIDs)
	}
	t.byPath[path] = taskCandidate{sessionIDs: sessionIDs, stampID: stampID, entry: entry}
	for _, sessionID := range sessionIDs {
		paths, ok := t.bySessionPaths[sessionID]
		if !ok {
			paths = map[string]struct{}{}
			t.bySessionPaths[sessionID] = paths
		}
		paths[path] = struct{}{}
		t.recomputeSession(sessionID)
	}
}

// forgetSessions removes path from every one of the named sessions' candidate
// sets and re-derives those sessions' winners.
func (t *taskIndex) forgetSessions(path string, sessionIDs []string) {
	for _, sessionID := range sessionIDs {
		paths := t.bySessionPaths[sessionID]
		delete(paths, path)
		if len(paths) == 0 {
			delete(t.bySessionPaths, sessionID)
		}
		t.recomputeSession(sessionID)
	}
}

// recomputeSession re-derives the winning entry for one session from that
// session's own candidates.
//
// ⚠️ Several tasks may carry the same claude_session_id — measured in the live
// vault, 33 session ids map to between 2 and 6 task files. A session can also be
// listed in another page's `metrics_sessions`, which widens its candidate set
// further. The tie-break, in order: prefer the task whose `status` is neither
// `completed` nor `aborted`, because that is the task the session is still
// anchored to; then prefer the task that names the session as its
// `claude_session_id` over one that only lists it in `metrics_sessions`, because
// the stamp is the explicit ownership record; then the lexicographically last
// path wins.
//
// ⚠️ Candidates are visited in ascending path order, so two refreshes over the
// same set agree on the winner for every session. Iterating the map directly
// would make the winner depend on Go's map order and flip between two equally
// valid answers from one render to the next.
func (t *taskIndex) recomputeSession(sessionID string) {
	paths := t.bySessionPaths[sessionID]
	if len(paths) == 0 {
		delete(t.bySession, sessionID)
		return
	}
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	winner := ordered[0]
	for _, path := range ordered[1:] {
		if beatsForSession(t.byPath[path], t.byPath[winner], sessionID) {
			winner = path
		}
	}
	t.bySession[sessionID] = t.byPath[winner].entry
}

// beatsForSession reports whether candidate a outranks b for sessionID.
//
// The ranking, in order: a task the session is still anchored to (not terminal)
// beats a terminal one; then the task naming the session as its
// `claude_session_id` stamp beats one that only lists it in `metrics_sessions`;
// then the caller's ascending path order decides, so the later path wins — which
// is why an otherwise equal pair returns true.
func beatsForSession(a, b taskCandidate, sessionID string) bool {
	if a.entry.terminal != b.entry.terminal {
		return !a.entry.terminal
	}
	if (a.stampID == sessionID) != (b.stampID == sessionID) {
		return a.stampID == sessionID
	}
	return true
}

// isTerminalTaskStatus reports whether a task's `status` means it is no longer
// in flight. Only the two statuses the tie-break names are terminal; anything
// else — including an absent or unrecognised status — reads as in flight, so a
// vault that spells its statuses differently degrades to the path tie-break
// rather than to no answer at all.
func isTerminalTaskStatus(status string) bool {
	switch status {
	case "completed", "aborted":
		return true
	default:
		return false
	}
}

// resolveGoal returns the first declared goal title that exists as a goal file,
// with its vault-relative path, or two empty strings when none does.
func resolveGoal(declared []string, goals map[string]struct{}) (string, string) {
	for _, title := range declared {
		if _, exists := goals[title]; !exists {
			continue
		}
		return title, filepath.Join(goalDirName, title+".md")
	}
	return "", ""
}

// existingGoals returns the declared goal titles that exist as goal files, in
// declaration order. The existence guard is resolveGoal's: a frontmatter title
// is never trusted as a path.
func existingGoals(declared []string, goals map[string]struct{}) []string {
	var out []string
	for _, title := range declared {
		if _, ok := goals[title]; ok {
			out = append(out, title)
		}
	}
	return out
}

// wikilinkTitle returns the title one `goals:` list item names.
//
// It strips the list marker, the surrounding quotes, the `[[ ]]` brackets and
// any `|alias`, then trims. ok is false when the entry carries no `[[ ]]` at
// all — a bare title is **not** a valid entry — and false when the title is
// empty after trimming. A quote is only stripped when both ends carry the same
// one, so a title that legitimately ends in an apostrophe is left alone.
func wikilinkTitle(raw string) (string, bool) {
	entry := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "-"))
	if len(entry) >= 2 {
		first, last := entry[0], entry[len(entry)-1]
		if (first == '"' || first == '\'') && first == last {
			entry = strings.TrimSpace(entry[1 : len(entry)-1])
			if first == '\'' {
				// YAML escapes a literal single quote inside a single-quoted
				// scalar by doubling it: `'[[Foo''s Bar]]'` is `[[Foo's Bar]]`.
				// Without this the title keeps the doubled quote, matches no
				// goal file, and existingGoals returns an empty slice — which
				// GoalScope.Foreign reads as "this task declares no goal" and
				// fail-opens on, waking every manager.
				entry = strings.ReplaceAll(entry, "''", "'")
			}
		}
	}
	open := strings.Index(entry, "[[")
	if open < 0 {
		return "", false
	}
	rest := entry[open+2:]
	end := strings.Index(rest, "]]")
	if end < 0 {
		return "", false
	}
	inner := rest[:end]
	if alias := strings.Index(inner, "|"); alias >= 0 {
		inner = inner[:alias]
	}
	title := strings.TrimSpace(inner)
	if title == "" {
		return "", false
	}
	return title, true
}

// normalizeSessionID trims a session value to the bare id: the surrounding
// quotes the vault writes in either form (`claude_session_id: abc` and
// `claude_session_id: "abc"`), a trailing YAML comment, and the null forms.
//
// ⚠️ One normaliser for every reader: the stamp and a metrics entry must compare
// equal to the same session id, or the stamp rank in beatsForSession silently
// never applies to a quoted stamp.
func normalizeSessionID(raw string) string {
	value := strings.TrimSpace(raw)
	if i := strings.Index(value, " #"); i >= 0 {
		value = value[:i]
	}
	value = strings.Trim(strings.TrimSpace(value), `"'`)
	if value == "null" || value == "~" {
		return ""
	}
	return value
}

// goalTopic is the topic page a goal is listed by: its title and its path
// relative to the vault root, e.g. `23 Topics/Attention Board Polish.md`.
type goalTopic struct {
	name string
	path string
}

// SubjectTitles returns every goal title and every topic title the serving
// index holds, goals first. The order carries no meaning; callers build a set.
func (t *taskIndex) SubjectTitles() []string {
	if t == nil {
		return nil
	}
	if t.refreshDue() {
		t.refreshFromAPI(t.ctx)
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	titles := make([]string, 0, len(t.goals)+len(t.topics))
	for title := range t.goals {
		titles = append(titles, title)
	}
	for title := range t.topics {
		titles = append(titles, title)
	}
	return titles
}

// rotateFrom returns names rotated to begin immediately AFTER the one named, so
// an ordered scan of a corpus resumes where the previous pass stopped instead of
// rescanning the same prefix forever. An unknown or empty name returns names
// unchanged.
//
// ⚠️ Shared with the event-log prune: both scan a corpus in bounded slices and
// both need the same guaranteed tail reach.
func rotateFrom(names []string, after string) []string {
	if after == "" || len(names) == 0 {
		return names
	}
	idx := sort.SearchStrings(names, after)
	if idx < len(names) && names[idx] == after {
		idx++
	}
	if idx >= len(names) {
		return names
	}
	rotated := make([]string, 0, len(names))
	rotated = append(rotated, names[idx:]...)
	rotated = append(rotated, names[:idx]...)
	return rotated
}

// sliceSize returns how many entries one bounded pass covers: total/divisor
// rounded up, floored at minimum.
func sliceSize(total, divisor, minimum int) int {
	if divisor < 1 {
		divisor = 1
	}
	size := (total + divisor - 1) / divisor
	if size < minimum {
		return minimum
	}
	return size
}

// minSliceSize is the floor under one pass's slice, shared by the event-log
// prune and any bounded scan. It is what keeps a small corpus converging in one
// pass: at the measured per-entry costs (prune ~18 ms) 128 entries is ~2.3 s, an
// order of magnitude inside its budget, so the floor costs nothing on a large
// corpus (the share is already far above it) and removes a twelve-pass sweep on
// a small one.
const minSliceSize = 128
