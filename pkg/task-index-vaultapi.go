// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// vaultAPIIndexRefreshWindow is how often a Lookup may trigger an incremental
// refresh from `ListTasks?updated_since=`.
//
// ⚠️ It bounds staleness, not cost: the delta read is one HTTP call, so a shorter
// window is cheap. 30 s is chosen against the board, which polls every few
// seconds — a longer window would show a task's new status late on every row.
const vaultAPIIndexRefreshWindow = libtime.Duration(30 * 1e9)

// vaultAPIIndexResyncWindow is how often the index is rebuilt from a COMPLETE
// `ListTasks` rather than a delta.
//
// ⚠️ **The delta read cannot see a delete, a rename, or a task that moved out of
// the status filter** — it returns only rows that still exist and still match. The
// resync is what makes those correct; without it a removed task would stay
// resolvable forever. 5 minutes matches the backstop the file-backed index used,
// so a task written while the process runs still resolves on a later lookup.
const vaultAPIIndexResyncWindow = libtime.Duration(5 * 60 * 1e9)

// taskIndexBuildTimeout bounds one index build, at its top.
//
// ⚠️ It is a path bound, not a read bound: both callers are on paths that cannot
// wait (the constructor's startup, and `Lookup`'s refresh behind a board row), so
// the build must give up rather than inherit the long page-list bound its goal and
// topic reads carry.
const taskIndexBuildTimeout = 5 * time.Second

// taskIndexMarkerTimeout bounds the per-task body reads that carry the
// production-touching marker, as its own phase.
//
// ⚠️ It is separate from `taskIndexBuildTimeout` because sharing one budget let
// `ListTasks` consume the whole window before the first `GetTask` ran, silently
// stripping the marker from every task — the wrong direction for the operator
// gate. A read that still times out leaves the field unset, as a failed read
// always did.
const taskIndexMarkerTimeout = 15 * time.Second

// TaskIndexOption configures optional task index behaviour.
type TaskIndexOption func(*taskIndexOptions)

// taskIndexOptions collects the optional dependencies a TaskIndexOption sets.
type taskIndexOptions struct {
	// markerCacheDir is the DATADIR the production-touching verdict cache
	// persists to. Empty keeps the cache in memory only.
	markerCacheDir string
}

// WithMarkerCacheDir persists the production-touching verdict cache under dir
// (DATADIR), so a restart warms from disk instead of re-reading every anchored
// task page through GetTask.
func WithMarkerCacheDir(dir string) TaskIndexOption {
	return func(options *taskIndexOptions) {
		options.markerCacheDir = dir
	}
}

// NewVaultAPITaskIndex builds the vault-api-backed task index.
//
// ⚠️ It is the ONLY index: the file-backed reader it replaced was deleted once
// this one passed its fidelity and parity specs, because two parsers of the same
// frontmatter are two definitions of a task and they drift.
func NewVaultAPITaskIndex(
	ctx context.Context,
	client vaultapi.Client,
	vaultName string,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	options ...TaskIndexOption,
) TaskIndex {
	indexOptions := taskIndexOptions{}
	for _, option := range options {
		if option != nil {
			option(&indexOptions)
		}
	}
	index := &taskIndex{
		ctx:                   ctx,
		client:                client,
		vaultName:             vaultName,
		currentDateTimeGetter: currentDateTimeGetter,
		markers:               newProductionTouchingCache(indexOptions.markerCacheDir),
	}
	// ⚠️ The build is BOUNDED at its own top, not at the constructor. It reads the
	// task list and then the goal and topic lists, and those carry the long
	// page-list bound because a background refresh can afford it — but this build
	// runs on two paths that cannot: the constructor (the process's startup delay)
	// and `refreshFromAPI`, which `Lookup` calls and which the board reaches once
	// per row. An unbounded build on either leaves the binary stuck at
	// `init step=build-task-index` past every readiness probe (measured
	// 2026-12-13: the e2e BeforeSuite failed with `binary did not become ready`
	// after 36 s) or stalls the board for the full read. Giving up early leaves an
	// empty index that the next `Lookup` refreshes, which is the state a failed
	// read already produced.
	//
	// ⚠️ A FAILED boot build is NOT installed and NOT marked resynced. Installing it
	// stamped `builtAt` and `resyncedAt`, so the next 5 minutes of refreshes were
	// delta reads (`updated_since` = boot time) over an empty base — the index
	// stayed empty for tasks that had not changed since boot, and every card from
	// them routed past its goal (measured 2026-12-15: a boot while vault-api was
	// restarting left a goal-less/empty index serving). Leaving both clocks zero
	// makes the first `Lookup` retry a complete build.
	fresh, ok := index.buildFromAPI(ctx, true)
	if !ok {
		index.markStale()
		return index
	}
	index.install(fresh)
	index.markResynced()
	return index
}

// buildFromAPI derives a fresh index from the vault-api lists.
//
// full selects a complete read; otherwise only rows changed since the serving
// index's last build are fetched. ⚠️ The delta path is only ever a top-up — a
// caller that must be correct about deletions passes full=true.
func (t *taskIndex) buildFromAPI(ctx context.Context, full bool) (*taskIndex, bool) {
	fresh := &taskIndex{
		bySession:             map[string]taskEntry{},
		byPath:                map[string]taskCandidate{},
		bySessionPaths:        map[string]map[string]struct{}{},
		goals:                 map[string]struct{}{},
		goalTopics:            map[string]goalTopic{},
		topics:                map[string]struct{}{},
		client:                t.client,
		vaultName:             t.vaultName,
		ctx:                   t.ctx,
		currentDateTimeGetter: t.currentDateTimeGetter,
		markers:               t.markers,
	}
	// ⚠️ An empty vault name is the documented "no vault-api read" state: `-vault-dir`
	// and `-vault-name` are both optional, and main.go's VaultName doc says an empty
	// value "disables every vault-api read". Without this guard the index read the API
	// anyway and pulled in whatever vaults the service serves — which is not hermetic.
	// The e2e suite starts the binary with no vault and depends on an empty index, so on
	// a machine where vault-api runs the suite saw the LIVE vault, resolved targets to
	// managers, and the board rendered zero operator rows (measured 2026-12-14: a
	// pristine origin/master control failed 51 specs with `0 to equal 1`). CI passed only
	// because nothing listens on 9091 there.
	if t.vaultName == "" {
		return fresh, true
	}
	// ⚠️ EACH read gets its own budget. One shared budget let the two slow
	// goal/topic reads (3–22 s live) consume it before `ListTasks` started, so the
	// task list — the index's whole purpose — was starved and the index never
	// populated exactly when vault-api was slow. Per-read budgets also keep one
	// hung endpoint from denying the other two.
	// ⚠️ A FAILED goal or topic list FAILS the build; it must never install an index
	// with an empty rung. `readGoalTitlesFromItems(nil)` clears `goals`, and
	// `resolveGoal` then returns "" for EVERY task — so a build whose goal read timed
	// out (5 s) while the task read succeeded installed an index in which every
	// task-anchored session had no goal, `Subject` returned ok=false, and cards
	// routed to the spawner's topic instead of their goal (measured 2026-12-15:
	// 39 `list goals failed` builds on 2026-12-14, each followed by topic-routed
	// cards from goal-declaring producers). Returning false keeps the previous index
	// serving and marks it stale, exactly as a failed task list already does.
	goalCtx, cancelGoal := context.WithTimeout(ctx, taskIndexBuildTimeout)
	goals, goalsOK := t.listGoals(goalCtx)
	cancelGoal()
	if !goalsOK {
		return fresh, false
	}
	fresh.readGoalTitlesFromItems(goals)

	topicCtx, cancelTopic := context.WithTimeout(ctx, taskIndexBuildTimeout)
	topics, topicsOK := t.listTopics(topicCtx)
	cancelTopic()
	if !topicsOK {
		return fresh, false
	}
	fresh.readGoalTopicsFromItems(topicCtx, topics)
	// ⚠️ The delta window is measured from the SERVING index's build, so it must
	// be carried onto fresh before readTasksFromAPI asks for it: fresh has no
	// build time of its own yet, and a zero one would silently ask for the
	// complete list on every refresh.
	fresh.builtAt = t.lastBuildTime()
	if !full {
		// ⚠️ A delta read returns ONLY the rows that changed, so the unchanged
		// ones must be carried forward or the refresh would wipe the index and a
		// task that did not change would stop resolving. The goal and topic rungs
		// are re-resolved against the fresh lists, because those are read whole
		// on every refresh.
		t.carryForwardInto(fresh)
	}
	// ⚠️ The task phase manages its OWN two budgets — the list read and the
	// per-task marker reads — because one budget over both starved the marker
	// reads: `ListTasks` alone can consume the whole window, and the `GetTask`
	// call per anchored task is what carries the production-touching marker the
	// operator gate reads.
	return fresh, fresh.readTasksFromAPI(ctx, full)
}

// taskIndexCarryForwardReresolveHook is a test seam called once per candidate
// the carryForwardInto re-resolution path re-resolves, so a spec can prove an
// unchanged rung skips the re-resolution entirely. Nil in production.
var taskIndexCarryForwardReresolveHook func()

// carryForwardInto seeds fresh with the serving index's tasks, re-resolving each
// one's goal and topic against fresh's rungs.
//
// ⚠️ When the goal and topic rungs are unchanged from the serving index, every
// carried candidate's goal and topic resolution is still correct, so the maps
// are cloned instead of re-resolving every candidate (and recomputing every
// session's winner) on each 30 s delta refresh — measured 0.05 s of a 180 s
// profile on v0.180.9, repeated on every delta build even when the delta
// returned no changed task. A changed rung falls back to the re-resolution path,
// so a goal page that appears still resolves on the next refresh.
func (t *taskIndex) carryForwardInto(fresh *taskIndex) {
	if t.sameRungs(fresh) {
		t.cloneServingInto(fresh)
		return
	}
	t.mu.RLock()
	carried := make([]taskCandidate, 0, len(t.byPath))
	paths := make([]string, 0, len(t.byPath))
	for path, candidate := range t.byPath {
		paths = append(paths, path)
		carried = append(carried, candidate)
	}
	t.mu.RUnlock()
	for i, path := range paths {
		if taskIndexCarryForwardReresolveHook != nil {
			taskIndexCarryForwardReresolveHook()
		}
		entry := carried[i].entry
		goalName, goalPath := resolveGoal(entry.declaredGoals, fresh.goals)
		entry.task.GoalName = goalName
		entry.task.GoalPath = goalPath
		entry.task.Goals = existingGoals(entry.declaredGoals, fresh.goals)
		entry.task.TopicName = ""
		entry.task.TopicPath = ""
		if goalName != "" {
			if topic, ok := fresh.goalTopics[goalName]; ok {
				entry.task.TopicName = topic.name
				entry.task.TopicPath = topic.path
			}
		}
		fresh.addCandidate(path, carried[i].stampID, carried[i].sessionIDs, entry)
	}
}

// sameRungs reports whether fresh's goal, topic and goal-topic rungs hold
// exactly what the serving index holds, so a carried candidate needs no
// re-resolution.
func (t *taskIndex) sameRungs(fresh *taskIndex) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.goals) != len(fresh.goals) || len(t.topics) != len(fresh.topics) ||
		len(t.goalTopics) != len(fresh.goalTopics) {
		return false
	}
	for title := range fresh.goals {
		if _, ok := t.goals[title]; !ok {
			return false
		}
	}
	for title := range fresh.topics {
		if _, ok := t.topics[title]; !ok {
			return false
		}
	}
	for title, topic := range fresh.goalTopics {
		if t.goalTopics[title] != topic {
			return false
		}
	}
	return true
}

// cloneServingInto copies the serving index's maps into fresh. The candidate
// entries are immutable once indexed, so only the maps (and the per-session
// path sets a later addCandidate mutates) need copying; the serving index keeps
// its own maps untouched.
func (t *taskIndex) cloneServingInto(fresh *taskIndex) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	fresh.byPath = make(map[string]taskCandidate, len(t.byPath))
	for path, candidate := range t.byPath {
		fresh.byPath[path] = candidate
	}
	fresh.bySession = make(map[string]taskEntry, len(t.bySession))
	for sessionID, entry := range t.bySession {
		fresh.bySession[sessionID] = entry
	}
	fresh.bySessionPaths = make(map[string]map[string]struct{}, len(t.bySessionPaths))
	for sessionID, paths := range t.bySessionPaths {
		cloned := make(map[string]struct{}, len(paths))
		for path := range paths {
			cloned[path] = struct{}{}
		}
		fresh.bySessionPaths[sessionID] = cloned
	}
}

// readTasksFromAPI populates the index from `ListTasks`.
func (t *taskIndex) readTasksFromAPI(ctx context.Context, full bool) bool {
	if t.client == nil {
		return false
	}
	filter := vaultapi.TaskFilter{Vault: t.vaultName}
	if !full {
		if since := t.lastBuildTime(); !since.IsZero() {
			filter.UpdatedSince = since.Time()
		}
	}
	listCtx, cancelList := context.WithTimeout(ctx, taskIndexBuildTimeout)
	items, err := t.client.ListTasks(listCtx, filter)
	cancelList()
	if err != nil {
		glog.V(2).Infof("task index: list tasks failed: %v", err)
		return false
	}
	// ⚠️ The marker reads get their own budget. Sharing the list's left the
	// `GetTask` per anchored task with whatever `ListTasks` did not consume — and
	// that call is the only carrier of the production-touching marker, so a slow
	// list silently stripped it from every task, which is the wrong direction for
	// an operator gate. A marker read that still times out leaves the field unset,
	// exactly as a failed read already did.
	markerCtx, cancelMarker := context.WithTimeout(ctx, taskIndexMarkerTimeout)
	defer cancelMarker()
	// ⚠️ A COMPLETE read is the only place the cache can be pruned: it has seen
	// every task, so an entry it does not mention belongs to a task that no
	// longer exists. A delta read sees only the changed rows and must never
	// prune the rest.
	var seen map[string]struct{}
	if full {
		seen = make(map[string]struct{}, len(items))
	}
	for _, item := range items {
		if full && item.ID != "" {
			seen[item.ID] = struct{}{}
		}
		t.indexItem(markerCtx, item)
	}
	if full {
		t.markers.retain(seen)
	}
	// ⚠️ Persist AFTER the read: the cache is keyed on the page's updated_at,
	// so a warm restart answers from disk with zero GetTask reads, and a
	// changed page misses on its new stamp. A full read's prune of deleted
	// tasks is written here too.
	t.markers.persist(markerCtx)
	return true
}

// indexItem indexes one vault-api task item.
//
// ⚠️ It is the single place a task's fields are interpreted, so the boot build and
// every refresh derive identical entries from identical items.
func (t *taskIndex) indexItem(ctx context.Context, item vaultapi.TaskItem) {
	sessionIDs := itemSessionIDs(item)
	if len(sessionIDs) == 0 {
		return
	}
	task := Task{Name: item.Title, Path: item.Path}
	// The production-touching marker is the one fact the list projection does not
	// carry: it lives in the page body. Fetched only for tasks that anchor a
	// session, which are the only ones the index serves.
	task.ProductionTouching = t.productionTouching(ctx, item)
	declared := declaredGoalTitlesFromLinks(item.Goals)
	goalName, goalPath := resolveGoal(declared, t.goals)
	task.GoalName = goalName
	task.GoalPath = goalPath
	task.Goals = existingGoals(declared, t.goals)
	if goalName != "" {
		if topic, ok := t.goalTopics[goalName]; ok {
			task.TopicName = topic.name
			task.TopicPath = topic.path
		}
	}
	// ⚠️ The stamp is the page's OWN `claude_session_id`, never `sessionIDs[0]`. A page
	// whose stamp is empty and whose id appears only in `metrics_sessions` has that id
	// first in the deduplicated list, so passing the list head recorded a metrics-only
	// page as if it STAMPED the session — and it then won the stamp rank in
	// beatsForSession over a page that genuinely stamps it. Measured 2026-12-13 on a
	// frozen 15 805-page snapshot: the old file-backed index resolved session
	// 93f59f13… to `Dev Agents Spawn Nothing…` (the correct last-path answer) while
	// this index resolved it to `Correct the Stale Prod Executor…` (aborted, metrics
	// only) — one divergence in 8 614 sessions, and a real mis-anchoring.
	t.addCandidate(item.Path, normalizeSessionID(item.ClaudeSessionID), sessionIDs, taskEntry{
		task:          task,
		terminal:      isTerminalTaskStatus(item.Status),
		declaredGoals: declared,
	})
}

// productionTouching reports whether the task's page body carries the
// production-touching marker.
//
// ⚠️ The verdict is cached by task id and the page's `updated_at`: the marker
// lives in the page body, which only `GetTask` serves, so without the cache a
// complete rebuild re-fetched and re-scanned every anchored task page (8,823
// on the live vault, 2026-12-24) every five minutes from the board render
// path. A page whose `updated_at` is unchanged answers from the cache with no
// `GetTask` and no regexp; a changed page is re-read and its new verdict
// stored. A FAILED read is not cached — the gate is fail-open and the read is
// retried on the next build.
func (t *taskIndex) productionTouching(ctx context.Context, item vaultapi.TaskItem) bool {
	if t.client == nil || item.ID == "" {
		return false
	}
	if touching, ok := t.markers.lookup(item.ID, item.UpdatedAt); ok {
		return touching
	}
	document, err := t.client.GetTask(ctx, item.ID)
	if err != nil {
		glog.V(2).Infof("task index: read task %s failed: %v", item.ID, err)
		return false
	}
	touching := hasProductionTouchingMarker([]byte(document.Body))
	t.markers.store(item.ID, item.UpdatedAt, touching)
	return touching
}

// itemSessionIDs returns every session a task anchors: its `claude_session_id` and
// every `metrics_sessions` entry, deduplicated in declaration order.
//
// ⚠️ Both matter. A worker whose run appears only in `metrics_sessions` still
// resolves to its task, so dropping the metrics anchors would silently unanchor
// those sessions.
func itemSessionIDs(item vaultapi.TaskItem) []string {
	ids := make([]string, 0, 1+len(item.MetricsSessions))
	seen := make(map[string]struct{}, 1+len(item.MetricsSessions))
	add := func(raw string) {
		id := normalizeSessionID(raw)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(item.ClaudeSessionID)
	for _, id := range item.MetricsSessions {
		add(id)
	}
	return ids
}

// declaredGoalTitlesFromLinks returns every wikilink title in a task's `goals:`
// list, in order and unfiltered by whether the title exists as a goal page.
func declaredGoalTitlesFromLinks(links []string) []string {
	titles := make([]string, 0, len(links))
	for _, link := range links {
		if title, ok := wikilinkTitle(link); ok {
			titles = append(titles, title)
		}
	}
	return titles
}

// readGoalTitlesFromItems records the goal-title set from the API list.
func (t *taskIndex) readGoalTitlesFromItems(goals []vaultapi.GoalItem) {
	t.goals = map[string]struct{}{}
	for _, goal := range goals {
		if goal.Title == "" {
			continue
		}
		t.goals[goal.Title] = struct{}{}
	}
}

// readGoalTopicsFromItems records, per goal title, the topic page that lists it.
//
// ⚠️ A `## Goals` section mixes goals and tasks, so a title is kept only when it
// exists as a goal page; the section is never trusted to hold only goals.
func (t *taskIndex) readGoalTopicsFromItems(
	_ context.Context,
	topics []vaultapi.TopicItem,
) {
	t.goalTopics = map[string]goalTopic{}
	t.topics = map[string]struct{}{}
	for _, topic := range topics {
		if topic.Title != "" {
			t.topics[topic.Title] = struct{}{}
		}
	}
	if len(t.goals) == 0 {
		return
	}
	for _, topic := range topics {
		for _, title := range topic.Goals {
			if _, isGoal := t.goals[title]; !isGoal {
				continue
			}
			if _, recorded := t.goalTopics[title]; recorded {
				continue
			}
			t.goalTopics[title] = goalTopic{name: topic.Title, path: topic.Path}
		}
	}
}

// listGoals returns every goal page, and whether vault-api answered. A failed
// read returns nil and ok=false so the build fails instead of installing an
// index with an empty goal rung.
func (t *taskIndex) listGoals(ctx context.Context) ([]vaultapi.GoalItem, bool) {
	if t.client == nil {
		return nil, false
	}
	goals, err := t.client.ListGoals(ctx)
	if err != nil {
		glog.V(2).Infof("task index: list goals failed: %v", err)
		return nil, false
	}
	return goals, true
}

// listTopics returns every topic page, and whether vault-api answered. A failed
// read returns nil and ok=false so the build fails instead of installing an
// index with an empty topic rung.
func (t *taskIndex) listTopics(ctx context.Context) ([]vaultapi.TopicItem, bool) {
	if t.client == nil {
		return nil, false
	}
	topics, err := t.client.ListTopics(ctx)
	if err != nil {
		glog.V(2).Infof("task index: list topics failed: %v", err)
		return nil, false
	}
	return topics, true
}

// lastBuildTime returns when the serving index was built.
func (t *taskIndex) lastBuildTime() libtime.DateTime {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.builtAt
}

// recordAttempt stamps the most recent refresh attempt, successful or not.
//
// It takes mu rather than relying on refreshMu because refreshDue is also called
// from outside refreshMu (task-index.go's background and wake paths), so the
// field is read there without that lock held.
func (t *taskIndex) recordAttempt(now libtime.DateTime) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastAttemptAt = now
}

// lastAttempt returns the most recent refresh attempt's clock reading.
func (t *taskIndex) lastAttempt() libtime.DateTime {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.lastAttemptAt
}

// markStale records that the last refresh failed, so a caller can render the
// picture as degraded.
func (t *taskIndex) markStale() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stale = true
}

// clearStale records that the last refresh succeeded.
func (t *taskIndex) clearStale() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stale = false
}

// Stale reports whether the last refresh from vault-api failed. The serving index
// keeps its previous contents, so a stale index is a correct answer that is merely
// older.
func (t *taskIndex) Stale() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.stale
}

// refreshFromAPI re-derives the serving index from vault-api.
//
// ⚠️ full is decided by the resync window, not by the caller: a delta read cannot
// see a delete or a rename, so every fifth minute's refresh must be complete.
func (t *taskIndex) refreshFromAPI(ctx context.Context) {
	// ⚠️ ONE refresh per window, not one per caller. Lookup is reached once per
	// board row, so a burst of renders that all observe the lapsed window would
	// otherwise each start a full `ListTasks` plus one `GetTask` per anchored task.
	// The second waiter re-checks the window under the lock and returns, so the
	// single flight costs one extra clock read rather than a duplicated read of
	// the vault.
	//
	// ⚠️ Only a caller with NOTHING to serve waits. Once an index is published, a
	// caller that finds a refresh running returns and serves that index: it is at
	// most one refresh older. Queueing here instead made every board read wait out
	// someone else's vault read (sampled 2026-12-23: 53 of about 119 board-read
	// samples sat on this lock, in reads of 5 to 24 s).
	if !t.refreshMu.TryLock() {
		if !t.lastBuildTime().Time().IsZero() {
			return
		}
		t.refreshMu.Lock()
	}
	defer t.refreshMu.Unlock()
	if !t.refreshDue() {
		return
	}
	full := t.resyncDue()
	fresh, ok := t.buildFromAPI(ctx, full)
	// Record the attempt whatever its outcome. On success install stamps
	// builtAt, but on failure builtAt must NOT move (it is the delta window), so
	// without this record refreshDue would stay true forever and every board-row
	// Lookup would re-read the whole task list.
	t.recordAttempt(t.currentDateTimeGetter.Now())
	if !ok {
		// A failed read keeps the previous index serving and marks it stale; the
		// board row ORs this bit with Pages.Stale().
		t.markStale()
		return
	}
	t.clearStale()
	t.install(fresh)
	if full {
		t.markResynced()
	}
}

// resyncDue reports whether the next refresh must be a complete read.
func (t *taskIndex) resyncDue() bool {
	// ⚠️ resyncedAt, never builtAt: a delta refresh installs and moves builtAt,
	// so measuring from it reset the 5-minute clock every 30 s and the complete
	// read never fired on a busy daemon.
	t.mu.RLock()
	resynced := t.resyncedAt.Time()
	t.mu.RUnlock()
	if resynced.IsZero() {
		return true
	}
	return t.currentDateTimeGetter.Now().
		Time().
		Sub(resynced) >=
		vaultAPIIndexResyncWindow.Duration()
}

// markResynced records that the serving index was just built from a COMPLETE
// read, which is the only thing that advances the resync window.
func (t *taskIndex) markResynced() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resyncedAt = t.currentDateTimeGetter.Now()
}

// refreshDue reports whether a Lookup should refresh the serving index.
//
// ⚠️ TWO clocks, and the second is load-bearing. builtAt gates the normal path,
// but it does not advance on a FAILED build (deliberately — it is the delta
// window). Without the attempt clock a permanently failing build leaves
// `now - builtAt` above the window forever, so refreshDue stays true and every
// Lookup re-reads the whole task list: on 2026-12-12 a vault-api decode failure
// did exactly that at ~3 ListTasks/s against a designed 1 per 30 s, allocating
// 68 MB/s and driving the daemon to ~130-290 % CPU. The attempt clock bounds a
// failure to one retry per window, exactly as a success is bounded.
func (t *taskIndex) refreshDue() bool {
	now := t.currentDateTimeGetter.Now().Time()
	if built := t.lastBuildTime().Time(); !built.IsZero() &&
		now.Sub(built) < vaultAPIIndexRefreshWindow.Duration() {
		return false
	}
	if attempted := t.lastAttempt().Time(); !attempted.IsZero() &&
		now.Sub(attempted) < vaultAPIIndexRefreshWindow.Duration() {
		return false
	}
	return true
}
