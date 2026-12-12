// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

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
// half. The vault holds over 8,000 task files and each candidate must be read
// to see which session it records, so the whole vault is read once and every
// page load is a map hit.
//
// ⚠️ Two writers keep it current, and they are not interchangeable. **ApplyPaths**
// is the ordinary path: the watcher hands it the paths a vault change named and
// it re-reads exactly those files — one open and one file's bytes for one write,
// against the 6,057 opens and 61 MB a wholesale rebuild spent to learn the same
// fact. **Reconcile** is the safety net under it: a directory listing compared
// against the stamps of the files already held, so a change the watcher never
// delivered is still caught, at one ReadDir and one stat per entry rather than a
// read of every file.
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
	// ApplyPaths re-reads exactly the named task files and updates the serving
	// index in place. A path that is not a `.md` file directly under
	// `25 Tasks/` is skipped; a path whose file is gone removes its entry. An
	// empty path list is a no-op.
	ApplyPaths(ctx context.Context, paths []string)
	// Reconcile re-derives the index from a directory listing plus the stamps of
	// the files already held, reading only what changed, and re-reads the goal
	// and topic rungs. It installs the result only when it actually read
	// `25 Tasks/`, so an unreadable directory leaves the previous index serving.
	Reconcile(ctx context.Context)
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
	// ProductionTouching reports whether this task's own file declares a
	// production-touching step — the operator's authored
	// `- [ ] ⚠️ production-touching — <command>` marker on one of the task's
	// subtask lines. It rides the same read that produces Name and Path; no
	// second file is opened for it.
	ProductionTouching bool
}

// taskIndexBackstopWindow is the safety net under the task-directory watcher.
// The watcher is what keeps the index current: it rebuilds on every change to
// `25 Tasks/`, so a task file written while the process runs resolves on a later
// lookup without a restart. This window picks up a change a watcher event did
// not deliver — a dropped inotify event, or a write that landed before the watch
// was established — so the index converges rather than staying stale. It is
// deliberately slow, because the common path is a map hit and a rebuild here is
// the exception rather than the mechanism.
const taskIndexBackstopWindow = libtime.Duration(5 * time.Minute)

// taskIndexReconcileBudget bounds one reconcile pass — the Go counterpart of the
// Python watcher's PHASE_BUDGET_S, which bounded exactly the two phases that are
// not delivery arms: this vault-index walk and the event-prune pass.
//
// ⚠️ The value is pinned by derivation, not chosen freely. The walk interval is
// taskIndexBackstopWindow (5 min), and the budget must be at most 10 % of it, so
// at most 30 s.
//
// ⚠️ It is NOT sized above a whole walk, and that is deliberate rather than a
// gap. Measured on the live vault 2026-11-17: `25 Tasks/` holds 12,191 `.md`
// files and one whole walk costs 25.7 s first / 27.2 s warm. A budget that sits
// 5x above a whole walk would have to be ~135 s, i.e. 45 % of the 5-minute
// window — so the two rules ("at most 10 % of the interval" and "5x above the
// ordinary cost") cannot both hold once the corpus is this size. The pass
// therefore covers ONE SLICE and rotates (taskIndexReconcileSliceDivisor), which
// keeps the 10 % ceiling AND gives the ordered scan a guaranteed tail reach — the
// property the Python `rotate_from` helper existed to provide. Sizing the budget
// to a whole walk would be a permanent partial scan that looks bounded.
const taskIndexReconcileBudget = 30 * time.Second

// taskIndexReconcileSliceDivisor is how many passes one full sweep of
// `25 Tasks/` takes: each pass re-stamps at most 1/divisor of the corpus and
// carries the rest forward from the serving index.
//
// ⚠️ A divisor rather than a count, because the corpus grows. At the measured
// whole-walk cost of 25.7 s, one pass over a twelfth is ~2.1 s against a 30 s
// budget — an order of magnitude inside it, so an ordinary pass never cuts, and
// full coverage arrives every 12 backstop windows (60 min) while the watcher
// keeps the index current between sweeps.
const taskIndexReconcileSliceDivisor = 12

// NewTaskIndex builds the session -> task index from vaultDir's task files.
//
// It fails soft in every direction: an empty vaultDir, a vault that does not
// exist, an unreadable `25 Tasks/`, an unreadable `24 Goals/`, an unreadable
// `23 Topics/` and an unreadable file each yield no entry for the affected
// tasks and never an error. An empty vaultDir is the ordinary case for a host
// with no vault configured, not a fault.
//
// The index is not frozen at construction: a watcher on the task directory calls
// ApplyPaths on every change, and Lookup falls back to a Reconcile once the
// serving index is older than taskIndexBackstopWindow. Either way a task file
// written after this call resolves without a restart. The clock is injected so
// the backstop is testable.
//
// The goal rung is built before the task walk, because each indexed task
// carries the goal it names and the topic that lists it: both maps must exist
// before the first task file is read.
func NewTaskIndex(
	ctx context.Context,
	vaultDir string,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) TaskIndex {
	index := &taskIndex{
		ctx:                   ctx,
		vaultDir:              vaultDir,
		currentDateTimeGetter: currentDateTimeGetter,
		reconcileBudget:       taskIndexReconcileBudget,
	}
	// The boot build is installed unconditionally, even when ctx is already
	// cancelled or the task walk read nothing: there is no previous index to
	// preserve, and the fail-soft contract is that a cancelled or empty boot
	// holds what it read and no more rather than failing. Every later reconcile is
	// installed only when it completed AND actually read `25 Tasks/` — see
	// reconcileAndInstall.
	fresh, _ := index.build(ctx)
	index.install(fresh)
	return index
}

type taskIndex struct {
	// ctx is the build context a backstop reconcile runs under. Lookup carries no
	// context of its own, so when it finds the serving index past
	// taskIndexBackstopWindow it passes this construction context to Reconcile —
	// the same context the boot build ran under, which is what lets a cancelled
	// backstop reconcile stop at the same points the boot build does. The
	// watcher's own reconcile passes the watcher's run context instead.
	ctx context.Context
	// vaultDir is the vault the index reads. It is fixed for the process's life;
	// a rebuild re-reads the same directory rather than being re-pointed.
	vaultDir string
	// client reads the vault through vault-api. Nil on the file-backed index,
	// which ignores it; set on the vault-api-backed one.
	client vaultapi.Client
	// vaultName is the vault-api name tasks are filtered on.
	vaultName string
	// apiBacked marks an index whose rungs come from vault-api rather than the
	// filesystem, so a caller can tell the two apart.
	apiBacked bool
	// stale records that the last vault-api refresh failed. It is read by the
	// board row so a degraded picture is visible rather than silently old.
	stale bool
	// reconcileBudget bounds one reconcile walk. It defaults to
	// taskIndexReconcileBudget and exists as a field so a spec can drive a cut
	// deterministically instead of waiting out the real thirty seconds. A zero
	// value falls back to the constant, so an index built by any path that does
	// not set it is still bounded.
	reconcileBudget time.Duration
	// currentDateTimeGetter stamps each published index and measures the refresh
	// window. Injected, never time.Now(), so the bound is testable.
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	// mu guards the fields below. It is an RWMutex because Lookup is a map hit on
	// the common path and many renders read it concurrently, while only a
	// rebuild's swap takes the write side.
	mu sync.RWMutex
	// refreshing is the token of the rebuild currently in flight, or nil when none
	// is, so a burst of concurrent lookups that all observe a lapsed window does
	// not multiply one full-vault read by the number of renders.
	//
	// ⚠️ A token rather than a bool, mirroring provenanceResolver.refreshing, for
	// the same reason: only the goroutine that set the token clears it, so a
	// rebuild that finishes cannot reopen the single-flight window while another
	// rebuild — started after the first claimed the token — is still reading the
	// vault. The token is claimed in the SAME critical section that observes the
	// window lapsed, so a caller descheduled between a separate stale check and
	// the claim cannot start a second rebuild.
	refreshing chan struct{}
	// rebuilds counts the rebuilds that actually started, so a test can assert
	// the single-flight property directly. Guarded by mu.
	refreshes int
	// builtAt is the clock reading at which the serving index was published.
	builtAt   libtime.DateTime
	bySession map[string]taskEntry
	// byPath holds every indexed task file keyed by its vault-relative path,
	// carrying the session it was indexed under. It is the source of truth the
	// incremental update and the reconcile both work from; bySession is derived
	// from it by the tie-break in recomputeSession.
	byPath map[string]taskCandidate
	// bySessionPaths maps a session id to the paths indexed under it, so an
	// incremental update recomputes a winner from that session's own candidates
	// — measured at most 6 in the live vault — rather than scanning every
	// indexed file.
	bySessionPaths map[string]map[string]struct{}
	// fileStamps records the size and modification time of every `.md` file
	// seen under `25 Tasks/`, indexed or not. It is what the reconcile compares
	// against: a file whose stamp is unchanged is reused rather than re-read,
	// which is what keeps the safety net off the full-vault read path.
	fileStamps map[string]fileStamp
	// appliedSeq counts the incremental updates applied to the serving index. A
	// reconcile snapshots it and refuses to install when it has moved, so an
	// update landing mid-walk is never overwritten by the older listing that
	// walk was building. Guarded by mu.
	appliedSeq int64
	// baseSeq is the appliedSeq the snapshot a fresh index was reconciled from
	// was taken at. It is meaningful only on an index returned by reconcile;
	// install compares it against the serving appliedSeq. Guarded by mu.
	baseSeq int64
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
	// rotateFrom is the file name the next reconcile resumes AFTER, so a pass
	// that covers one slice of the corpus continues where the last one stopped
	// instead of rescanning the same prefix forever. Guarded by rotateMu.
	rotateFrom string
	// rotateMu guards rotateFrom: a reconcile is driven by the watcher's
	// goroutine and by a Lookup-triggered backstop, and the two can overlap.
	rotateMu sync.Mutex
	// sliceOverride forces the number of entries one pass covers. It is zero in
	// production and exists so a spec can observe rotation on a small corpus
	// without writing 1,536 task files to get past minSliceSize.
	sliceOverride int
}

// taskEntry is one indexed task file: the task itself plus the only other
// frontmatter field read, kept solely to break a tie between files sharing a
// session id.
type taskEntry struct {
	task     Task
	terminal bool
	// declaredGoals is the task's `goals:` list as wikilink titles, in order and
	// unfiltered by whether each title exists as a goal file. A reconcile that
	// reuses an entry re-resolves its goal and topic against a refreshed rung
	// set from this list rather than re-reading the file — the goal and topic
	// fields are the only ones that depend on anything outside the task file.
	declaredGoals []string
}

// taskCandidate is one indexed task file: its entry plus every session it was
// indexed under, so an incremental update can recompute the winner for every
// session it touches without re-reading the vault.
//
// ⚠️ A page is indexed under more than one session because the vault records
// more than one: the `claude_session_id` stamp plus a `metrics_sessions` entry
// for every work-on that ran against it. See taskSessionIDs.
type taskCandidate struct {
	sessionIDs []string
	// stampID is the file's `claude_session_id`, or "" when the file records
	// only metrics_sessions entries. It ranks a candidate above one that merely
	// lists the session in metrics_sessions — the stamp is the explicit
	// ownership record, the metrics entry is a weaker one.
	stampID string
	entry   taskEntry
}

// fileStamp is the identity a reconcile compares a task file against. Size and
// modification time are read from the directory entry's own stat, so the
// comparison costs no file open — which is the whole point: a vault of 5,800
// task files is re-stamped on every reconcile without a byte of their content
// being read.
//
// ⚠️ The modification time is held as Unix nanoseconds rather than a time
// value: it is only ever compared for equality against another stamp, never
// arithmetic, so the domain's time types would add a conversion without adding
// a meaning.
//
// ⚠️ Size plus modification time is a heuristic, and the case it misses is named
// rather than implied: a same-size edit landing inside one filesystem timestamp
// tick reuses the stale entry. The tick is coarse enough for that to be possible
// and fine enough that the window is tiny, and the failure self-corrects at the
// next edit or reconcile — but it is why this pair is a hint that a file is
// unchanged, never a proof that its content is current.
type fileStamp struct {
	size        int64
	modTimeNano int64
}

// build reads the vault into a fresh index and reports whether the task walk
// actually read `25 Tasks/`. Nothing on the receiver is mutated: the fresh index
// carries its own maps, so a build that is discarded — because it was cancelled
// or because the task walk could not read its directory — leaves the serving
// index untouched.
//
// ⚠️ The boolean is the task-walk half alone, and deliberately not a conjunct
// over the goal and topic rungs. Those two degrade to "no goal" and "no topic"
// by design — a vault with no `24 Goals/` is a legal state that must still
// resolve its tasks — so refusing an install on their failure would refuse a
// perfectly good task walk. Only an unreadable `25 Tasks/` means the rebuild
// learned nothing about the population the index exists to serve.
//
// ⚠️ An empty vaultDir reports true: there is no directory to read and no
// previous index holding entries it could lose, so a rebuild over it is a
// no-op rather than a failed read.
func (t *taskIndex) build(ctx context.Context) (*taskIndex, bool) {
	fresh := &taskIndex{
		bySession:      map[string]taskEntry{},
		byPath:         map[string]taskCandidate{},
		bySessionPaths: map[string]map[string]struct{}{},
		fileStamps:     map[string]fileStamp{},
		goals:          map[string]struct{}{},
		goalTopics:     map[string]goalTopic{},
		topics:         map[string]struct{}{},
	}
	if t.vaultDir == "" {
		return fresh, true
	}
	fresh.readGoalTitles(t.vaultDir)
	fresh.readGoalTopics(ctx, t.vaultDir)
	return fresh, fresh.readTasks(ctx, t.vaultDir)
}

// install swaps a freshly built index's maps in as the serving index and stamps
// it at the current clock reading. It takes the write lock, so a reader sees
// either the whole previous index or the whole new one, never a half-built one.
//
// ⚠️ It reports false, and changes nothing, when an incremental update has been
// applied since the snapshot this index was reconciled from. A reconcile
// snapshots the index, walks the directory, and installs the result; an apply
// landing during that walk would otherwise be discarded by the install, leaving
// the task mis-resolved until the next backstop window — the staleness window
// the index's own criteria forbid. The check and the swap share one critical
// section, so an apply cannot slip between them either.
//
// ⚠️ A boot build installs unconditionally in practice: its fresh index carries
// baseSeq 0 and nothing has been applied yet, so the sequences agree.
func (t *taskIndex) install(fresh *taskIndex) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if fresh.baseSeq != t.appliedSeq {
		return false
	}
	t.bySession = fresh.bySession
	t.byPath = fresh.byPath
	t.bySessionPaths = fresh.bySessionPaths
	t.fileStamps = fresh.fileStamps
	t.goals = fresh.goals
	t.goalTopics = fresh.goalTopics
	t.topics = fresh.topics
	t.builtAt = t.currentDateTimeGetter.Now()
	return true
}

// ApplyPaths re-reads exactly the named task files and updates the serving
// index in place. It is the ordinary path the watcher drives on a vault change.
//
// ⚠️ It is where the cost moved to. One task-file write costs one file open and
// that file's own bytes; the wholesale rebuild this replaces spent 6,057 opens
// and 61 MB to learn the same fact.
//
// ⚠️ Every read happens BEFORE the lock is taken, and only the map update takes
// it. A burst can name hundreds of task files, and holding the write lock across
// their reads would block every render on the board for the duration — the same
// rule the boot build follows.
//
// ⚠️ It mutates the serving maps rather than swapping in fresh ones, which is
// what makes a single change cheap. The cost is that a concurrent reader must
// never hold a reference to those maps across the lock: `reconcile` takes a real
// copy of them, not the map header, for exactly this reason. Mutating a map that
// another goroutine is reading is a fatal runtime error, not a stale read.
//
// ⚠️ A path that is not a `.md` file directly under `25 Tasks/` is skipped, and
// a path whose file is gone removes its entry — a delete or a rename arrives as
// an event naming a file that no longer opens.
func (t *taskIndex) ApplyPaths(ctx context.Context, paths []string) {
	if t == nil || len(paths) == 0 {
		return
	}
	if t.vaultDir == "" {
		return
	}
	tasksDir := filepath.Join(t.vaultDir, taskDirName)
	root, err := os.OpenRoot(tasksDir)
	if err != nil {
		// Unreadable, so nothing can be applied. The watcher's own reconcile
		// keeps the index converging; failing loud here would take down a
		// watcher that is fail-soft everywhere else.
		glog.V(2).Infof("open vault tasks dir %s failed: %v", tasksDir, err)
		return
	}
	defer root.Close()

	// ⚠️ Every read happens BEFORE the lock is taken. A burst — an obsidian-git
	// autocommit, a `git checkout` — can name hundreds of task files, and holding
	// the write lock across their reads would block every render on the board for
	// the duration. It is the same rule the rebuild follows: do the expensive
	// work outside the lock, and take the lock only to swap what it produced.
	type pendingApply struct {
		path    string
		name    string
		content []byte
		stamp   fileStamp
		stamped bool
		removed bool
	}
	pending := make([]pendingApply, 0, len(paths))
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		name, ok := taskFileName(path)
		if !ok {
			continue
		}
		rel := filepath.Join(taskDirName, name)
		// ⚠️ The stamp is taken BEFORE the content is read, and the order is
		// load-bearing. Read-then-stat can store one version's bytes under
		// another version's stamp — a write landing between the two — and a later
		// reconcile then finds the stamp unchanged and REUSES the stale entry,
		// permanently, because nothing makes that pair disagree again. Stat-then-
		// read can only store older bytes under an older stamp, which the next
		// reconcile re-reads.
		stamp, stamped := rootStat(root, name)
		content, readErr := taskFileReader(root, name)
		if readErr != nil {
			// The file was removed between the event and this read, which is the
			// ordinary shape of a delete or a rename. The removal is applied
			// under the lock with everything else.
			glog.V(3).Infof("applying removal of vault task %s: %v", rel, readErr)
			pending = append(pending, pendingApply{path: rel, name: name, removed: true})
			continue
		}
		pending = append(pending, pendingApply{
			path:    rel,
			name:    name,
			content: content,
			stamp:   stamp,
			stamped: stamped,
		})
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	for _, entry := range pending {
		t.forgetPath(entry.path)
		if entry.removed {
			continue
		}
		if entry.stamped {
			t.fileStamps[entry.path] = entry.stamp
		}
		t.indexContent(entry.path, entry.name, entry.content)
	}
	// ⚠️ The sequence is what stops a reconcile from installing an older listing
	// over this update. A reconcile snapshots the index, walks the directory, and
	// installs the result; an apply landing in between would be silently
	// discarded, leaving the task mis-resolved until the next window. The apply
	// bumps this, and the install refuses when it moved — see reconcileAndInstall.
	t.appliedSeq++
	// ⚠️ builtAt advances here, on the same reasoning install uses: the serving
	// index now reflects the vault, so the Lookup backstop should not fire on the
	// next render. A dropped event is the watcher's own reconcile to catch, not
	// the render path's — a listing walk on the render path would put a stat of
	// every task file in front of a page load.
	//
	// ⚠️ It advances even when nothing was indexed — a burst naming only
	// non-task paths, or removals of files that were never indexed. That
	// postpones the backstop by one window for no gain, which is the accepted
	// direction: the alternative is a per-path notion of "did anything change",
	// and the cost of being wrong that way is a stale index rather than a late
	// reconcile. The watcher's own ticker is unaffected either way.
	t.builtAt = t.currentDateTimeGetter.Now()
}

// claimRefresh claims the single-flight token, reporting false when a refresh is
// already in flight or — when onlyIfLapsed is set — when the serving index is
// still inside taskIndexBackstopWindow.
//
// ⚠️ The window check and the claim are in the SAME critical section, and that
// atomicity is load-bearing for the backstop. A caller that observed a lapsed
// window, was descheduled, and reached the claim only after the winner had
// installed and cleared the token would otherwise start a second walk over the
// vault — exactly the amplification the token exists to prevent. Checking the
// window inside the claim is what stops it: the winner's install advances
// builtAt, so the straggler's (already read) clock reading no longer exceeds the
// window and it declines. This is why the backstop cannot simply check the clock
// and then call Reconcile, which has no window check of its own.
func (t *taskIndex) claimRefresh(onlyIfLapsed bool) (chan struct{}, bool) {
	now := t.currentDateTimeGetter.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if onlyIfLapsed && now.Sub(t.builtAt) < taskIndexBackstopWindow {
		return nil, false
	}
	if t.refreshing != nil {
		// A rebuild is already in flight. Serve the index currently installed
		// instead of starting a second full-vault read alongside it.
		return nil, false
	}
	token := make(chan struct{})
	t.refreshing = token
	t.refreshes++
	return token, true
}

// Reconcile re-derives the index from a directory listing plus the stamps of the
// files already held, reading only what changed. It is the safety net under the
// watcher: a change the watcher never delivered — a dropped inotify event, or a
// write that landed before the watch was established — is caught here, because
// the listing sees the file even when no event named it.
//
// ⚠️ Why a listing rather than the wholesale rebuild it replaces. The rebuild
// answered the same question at 6,057 file opens and 61 MB; a listing answers it
// at one ReadDir, one stat per entry, and a read of only the files whose stamp
// moved. That is also what lets the goal's *"no per-request or timer-driven full
// vault rescan"* hold while a safety net stays — the net no longer has to be
// absent for the criterion to be met.
//
// ⚠️ The goal and topic rungs ARE re-read here, because this is the only path
// that can pick up a goal file or topic page added while the process runs. They
// are small: 268 goal filenames by listing, and 13 topic pages at 2.1 MB,
// against the 66 MB task directory.
func (t *taskIndex) Reconcile(ctx context.Context) {
	if t == nil || t.vaultDir == "" {
		return
	}
	if token, ok := t.claimRefresh(false); ok {
		t.reconcileAndInstall(ctx, token)
	}
}

// reconcileAndInstall runs one reconcile under a token already claimed, and
// installs the result on exactly the terms the rebuild used.
func (t *taskIndex) reconcileAndInstall(ctx context.Context, token chan struct{}) {
	// Deferred rather than inlined after the walk: a panic anywhere in it must
	// still clear the token, or the index stays pinned to a snapshot that will
	// never be replaced.
	defer t.finishRefresh(token)

	// ⚠️ The budget is issued HERE, at the walk's own call site, and it is the
	// only thing that bounds a reconcile: the caller's context is routinely a
	// long-lived process context with no deadline. A walk cut by the budget must
	// keep the previous index — a partial walk that installed itself would drop
	// every task file it had not yet reached.
	walkCtx, cancel := context.WithTimeout(ctx, t.walkBudget())
	fresh, tasksRead := t.reconcile(walkCtx)
	parentCancelled := ctx.Err() != nil
	budgetExhausted := walkCtx.Err() != nil && !parentCancelled
	cancel()
	if parentCancelled {
		glog.V(3).Infof("task index reconcile cancelled, keeping previous index")
		return
	}
	if budgetExhausted {
		// ⚠️ A budget-exhausted pass STILL installs. It is not a partial walk:
		// reconcile re-stamps one slice and carries every file it did not reach
		// forward from the serving index, so what it returns is complete. Refusing
		// to install here is what made the backstop permanently dead at this
		// corpus size — every pass cut, nothing installed, the safety net never
		// converged.
		glog.V(2).Infof(
			"task index reconcile budget %s exhausted, installing the refreshed slice",
			t.walkBudget(),
		)
	}
	if !tasksRead {
		glog.V(2).Infof(
			"task index reconcile could not read %s, keeping previous index",
			filepath.Join(t.vaultDir, taskDirName),
		)
		return
	}
	if !t.install(fresh) {
		glog.V(3).Infof(
			"task index reconcile superseded by an incremental update, keeping previous index",
		)
	}
}

// walkBudget returns the reconcile walk budget, defaulting to the constant when
// the field is unset so every construction path is bounded.
func (t *taskIndex) walkBudget() time.Duration {
	if t.reconcileBudget > 0 {
		return t.reconcileBudget
	}
	return taskIndexReconcileBudget
}

// cursor returns the name the next pass resumes after, empty meaning the top of
// the list.
func (t *taskIndex) cursor() string {
	t.rotateMu.Lock()
	defer t.rotateMu.Unlock()
	return t.rotateFrom
}

// setCursor records where the next pass resumes from.
func (t *taskIndex) setCursor(name string) {
	t.rotateMu.Lock()
	defer t.rotateMu.Unlock()
	t.rotateFrom = name
}

// rotateFrom orders names to begin immediately AFTER after, wrapping once, so
// consecutive passes cover disjoint slices instead of rescanning the same
// prefix. It assumes names is sorted, which os.ReadDir guarantees.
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

// sliceSize is how many entries one pass covers: an equal share of the list, but
// never fewer than minimum, so a small corpus is fully swept by one pass instead
// of crawling through twelve of them.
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

// minSliceSize is the floor under one pass's slice, shared by the walk and the
// prune. It is what keeps a small corpus converging in one pass: at the measured
// per-entry costs (walk ~2 ms, prune ~18 ms) 128 entries is ~0.26 s and ~2.3 s,
// an order of magnitude inside both budgets, so the floor costs nothing on a
// large corpus (the share is already far above it) and removes a twelve-pass
// sweep on a small one.
const minSliceSize = 128

// reconcile builds a fresh index from the task directory's listing, reusing the
// serving entry for every file whose size and modification time are unchanged.
//
// ⚠️ It reports whether the task listing was actually read, on the same contract
// the build used: a reconcile that could not read `25 Tasks/` must not replace a
// populated index with an empty one, because an empty result is what a genuinely
// empty vault produces AND what an unreadable directory produces.
func (t *taskIndex) reconcile(ctx context.Context) (*taskIndex, bool) {
	fresh := &taskIndex{
		bySession:      map[string]taskEntry{},
		byPath:         map[string]taskCandidate{},
		bySessionPaths: map[string]map[string]struct{}{},
		fileStamps:     map[string]fileStamp{},
		goals:          map[string]struct{}{},
		goalTopics:     map[string]goalTopic{},
		topics:         map[string]struct{}{},
	}
	fresh.readGoalTitles(t.vaultDir)
	fresh.readGoalTopics(ctx, t.vaultDir)

	tasksDir := filepath.Join(t.vaultDir, taskDirName)
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		glog.V(2).Infof("read vault tasks dir %s failed: %v", tasksDir, err)
		return fresh, false
	}
	root, err := os.OpenRoot(tasksDir)
	if err != nil {
		glog.V(2).Infof("open vault tasks dir %s failed: %v", tasksDir, err)
		return fresh, false
	}
	defer root.Close()

	// ⚠️ This is a real COPY of the two maps, not a reference to them, and the
	// distinction is fatal rather than cosmetic. ApplyPaths mutates these maps in
	// place under the write lock; keeping the map header past the unlock and then
	// reading it is a concurrent map read and map write — a Go runtime fatal
	// error, not a stale value. The copy costs one pass over ~5,800 entries, once
	// per backstop window, which is nothing against the 61 MB the rebuild this
	// replaced would have spent.
	//
	// The sequence is read in the same critical section as the copy, so the pair
	// describes one instant: install refuses when the serving sequence has moved
	// past it.
	t.mu.RLock()
	previous := make(map[string]taskCandidate, len(t.byPath))
	for path, candidate := range t.byPath {
		previous[path] = candidate
	}
	previousStamps := make(map[string]fileStamp, len(t.fileStamps))
	for path, stamp := range t.fileStamps {
		previousStamps[path] = stamp
	}
	fresh.baseSeq = t.appliedSeq
	t.mu.RUnlock()

	// ⚠️ This pass re-stamps ONE SLICE of the corpus, starting where the last
	// pass stopped, and carries the rest forward from the serving index. A pass
	// that walked everything would be cut by the budget at this corpus size (see
	// taskIndexReconcileBudget), and a cut that installed nothing would leave the
	// backstop permanently dead; a cut that installed a partial walk would drop
	// every file it had not reached. The slice makes both impossible: every pass
	// completes, and the cursor guarantees the tail is reached.
	names, byName := markdownTaskNames(entries)
	ordered := rotateFrom(names, t.cursor())
	slice := t.sliceSize(len(names))

	reached, last := t.refreshSlice(
		ctx,
		fresh,
		root,
		ordered,
		slice,
		byName,
		previous,
		previousStamps,
	)
	t.carryForward(fresh, previous, previousStamps, reached, names)
	t.advanceCursor(names, last)
	return fresh, true
}

// markdownTaskNames splits the listing into the `.md` file names, in listing
// order, plus a name to entry map for the slice to look up.
func markdownTaskNames(entries []os.DirEntry) ([]string, map[string]os.DirEntry) {
	names := make([]string, 0, len(entries))
	byName := make(map[string]os.DirEntry, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		names = append(names, entry.Name())
		byName[entry.Name()] = entry
	}
	return names, byName
}

// sliceSize is how many entries this pass covers.
//
// ⚠️ The share is sized from the WHOLE corpus, never from what is left after the
// cursor: sizing it from the remainder shrinks the last passes to a single file
// each, so a sweep takes far more passes than the divisor and never completes on
// schedule.
func (t *taskIndex) sliceSize(total int) int {
	if t.sliceOverride > 0 {
		return t.sliceOverride
	}
	return sliceSize(total, taskIndexReconcileSliceDivisor, minSliceSize)
}

// refreshSlice re-stamps this pass's slice and reports the paths it reached plus
// the last name it handled.
func (t *taskIndex) refreshSlice(
	ctx context.Context,
	fresh *taskIndex,
	root *os.Root,
	ordered []string,
	slice int,
	byName map[string]os.DirEntry,
	previous map[string]taskCandidate,
	previousStamps map[string]fileStamp,
) (map[string]struct{}, string) {
	reached := make(map[string]struct{}, slice)
	last := t.cursor()
	for i, name := range ordered {
		if i >= slice || ctx.Err() != nil {
			break
		}
		entry := byName[name]
		path := filepath.Join(taskDirName, name)
		reached[path] = struct{}{}
		last = name
		stamp, ok := stampOf(entry)
		if !ok {
			// Unstampable, so it cannot be proven unchanged: re-read it rather
			// than reuse an entry that may be stale.
			fresh.addFile(root, entry)
			continue
		}
		fresh.fileStamps[path] = stamp
		held, seen := previous[path]
		if !seen || previousStamps[path] != stamp {
			fresh.addFile(root, entry)
			continue
		}
		// Unchanged by size and modification time, so the file is not re-read.
		// ⚠️ Its goal and topic are still re-derived: those two fields depend on
		// the rungs, which were just re-read, not on the task file's bytes.
		fresh.addCandidate(path, held.stampID, held.sessionIDs, fresh.reresolve(held.entry))
	}
	return reached, last
}

// carryForward installs every file this pass did not reach.
//
// ⚠️ Without it a slice-based pass would install an index holding only the slice
// — the partial index the whole-walk rule existed to prevent, one slice at a
// time.
//
// ⚠️ Only files still ON DISK are carried. A deleted task file never appears in
// any slice (the slice is built from the listing), so carrying it blindly would
// keep it in the index forever — a stale entry no pass could ever remove. The
// listing is what proves it is gone.
func (t *taskIndex) carryForward(
	fresh *taskIndex,
	previous map[string]taskCandidate,
	previousStamps map[string]fileStamp,
	reached map[string]struct{},
	names []string,
) {
	onDisk := make(map[string]struct{}, len(names))
	for _, name := range names {
		onDisk[filepath.Join(taskDirName, name)] = struct{}{}
	}
	for path, held := range previous {
		if _, done := reached[path]; done {
			continue
		}
		if _, exists := onDisk[path]; !exists {
			continue
		}
		fresh.fileStamps[path] = previousStamps[path]
		fresh.addCandidate(path, held.stampID, held.sessionIDs, fresh.reresolve(held.entry))
	}
}

// advanceCursor records where the next pass resumes.
//
// ⚠️ A pass whose slice reached the LAST name has finished the sweep, so the next
// one starts from the top. The test is the last name, not "the list was
// exhausted": rotateFrom wraps, so `ordered` is always the whole corpus and never
// runs out — the wrap point is what marks the end of a sweep.
func (t *taskIndex) advanceCursor(names []string, last string) {
	if len(names) == 0 || last == names[len(names)-1] {
		t.setCursor("")
		return
	}
	t.setCursor(last)
}

// reresolve returns entry with its goal and topic re-derived from the index's
// current rungs.
//
// ⚠️ It is what a reconcile applies to a reused entry, whose file bytes it
// deliberately did not re-read. The task file is unchanged, so the only thing
// that can have moved is whether the goal it declares exists yet, and which
// topic page lists that goal — which is exactly why the declared title list is
// carried on the entry rather than only the title that resolved.
func (t *taskIndex) reresolve(entry taskEntry) taskEntry {
	goalName, goalPath := resolveGoal(entry.declaredGoals, t.goals)
	entry.task.GoalName = goalName
	entry.task.GoalPath = goalPath
	entry.task.Goals = existingGoals(entry.declaredGoals, t.goals)
	entry.task.TopicName = ""
	entry.task.TopicPath = ""
	if goalName != "" {
		if topic, ok := t.goalTopics[goalName]; ok {
			entry.task.TopicName = topic.name
			entry.task.TopicPath = topic.path
		}
	}
	return entry
}

// taskFileName reduces an event path to the task file it names under
// `25 Tasks/`. It reports false for anything else, so a nested path, a
// directory event or a non-markdown write is skipped rather than misread as a
// task.
//
// ⚠️ The path is compared against the vault-relative task directory rather than
// resolved against it: the watcher reports paths relative to the vault it
// watches, and resolving an absolute path here would make the confinement
// depend on the caller rather than on this check.
func taskFileName(path string) (string, bool) {
	if filepath.Dir(path) != taskDirName {
		return "", false
	}
	name := filepath.Base(path)
	if !strings.HasSuffix(name, ".md") {
		return "", false
	}
	return name, true
}

// finishRefresh clears the in-flight token, but only if it is still the one this
// rebuild set. A rebuild that started afterwards overwrote it, and clearing it
// here would reopen the single-flight window while that later rebuild is still
// reading the vault — the amplification the token exists to prevent.
func (t *taskIndex) finishRefresh(token chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refreshing == token {
		t.refreshing = nil
	}
}

// RefreshCount returns how many rebuilds have actually started. It is the
// observable the single-flight property is asserted against: a burst of
// concurrent lookups past the window must leave this at exactly one.
func (t *taskIndex) RefreshCount() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.refreshes
}

// readTasks walks `<vault>/25 Tasks/` and indexes every task file that records
// a session. It reports whether that directory was actually read: false when
// either the listing or the os.Root handle could not be opened, which is the
// signal a reconcile uses to refuse installing itself — see reconcileAndInstall.
//
// A directory that reads but holds no task file reports true: an empty vault is
// a legal state, and an index that read it holds the honest answer rather than
// a failed one.
//
// os.ReadDir returns entries sorted by filename, and the tie-break in
// recomputeSession depends on it: candidates are visited in ascending path
// order, so the later candidate is the lexicographically greater path.
func (t *taskIndex) readTasks(ctx context.Context, vaultDir string) bool {
	tasksDir := filepath.Join(vaultDir, taskDirName)
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		glog.V(2).Infof("read vault tasks dir %s failed: %v", tasksDir, err)
		return false
	}
	// Opened as an os.Root so every read is confined beneath the tasks
	// directory: the file names come from the directory listing, and scoping the
	// handle makes that confinement structural rather than an assumption about
	// the names. Same pattern as the event-log read in readEvents.
	root, err := os.OpenRoot(tasksDir)
	if err != nil {
		glog.V(2).Infof("open vault tasks dir %s failed: %v", tasksDir, err)
		return false
	}
	defer root.Close()
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			glog.V(3).Infof("task index build cancelled")
			return true
		default:
		}
		t.addFile(root, entry)
	}
	return true
}

// reconcileIfBackstopLapsed reconciles the index when the serving one is older
// than taskIndexBackstopWindow, so a task file written after construction
// resolves on a later lookup even when no watcher event delivered it.
//
// ⚠️ This is the no-watcher path. A service whose watcher could not be
// established still serves, and this is what keeps its index converging. When
// the watcher IS running it advances builtAt on every apply, so this rarely
// lapses — which is deliberate: a listing walk is cheap but not free, and the
// render path is not where it belongs.
//
// ⚠️ The window check rides the claim rather than preceding it — see
// claimRefresh. Checking the clock here and then reconciling would let a lookup
// that was descheduled between the two start a second walk after the winner had
// already finished, which is the amplification the token exists to prevent.
func (t *taskIndex) reconcileIfBackstopLapsed() {
	if token, ok := t.claimRefresh(true); ok {
		t.reconcileAndInstall(t.ctx, token)
	}
}

// Lookup returns the task recorded for sessionID.
//
// An unknown session is an ordinary miss, and an empty sessionID is a miss
// too: addFile never indexes a file under "", so there is nothing for it to
// match.
//
// ⚠️ The common path is a map hit and opens no file at all. The vault is walked
// only when the serving index is older than taskIndexBackstopWindow — the
// safety net for a service whose watcher could not be established — and even
// then the walk is a listing compared against the stamps already held, so it
// reads only what changed rather than every task file.
func (t *taskIndex) Lookup(sessionID string) (Task, bool) {
	if t == nil {
		return Task{}, false
	}
	if t.apiBacked {
		// ⚠️ The vault-api-backed index refreshes from the API on the render path
		// rather than from a directory walk; the window check is the same shape the
		// file-backed backstop uses, so a lookup inside the window is still a map hit.
		if t.refreshDue() {
			t.refreshFromAPI(t.ctx)
		}
	} else {
		t.reconcileIfBackstopLapsed()
	}
	t.mu.RLock()
	entry, ok := t.bySession[sessionID]
	t.mu.RUnlock()
	if !ok {
		return Task{}, false
	}
	return entry.task, true
}

// addFile reads one directory entry and indexes it when it is a task file that
// records a session.
func (t *taskIndex) addFile(root *os.Root, entry os.DirEntry) {
	if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
		return
	}
	path := filepath.Join(taskDirName, entry.Name())
	if stamp, ok := stampOf(entry); ok {
		t.fileStamps[path] = stamp
	}
	content, err := taskFileReader(root, entry.Name())
	if err != nil {
		glog.V(3).Infof("read vault task %s failed: %v", entry.Name(), err)
		return
	}
	t.indexContent(path, entry.Name(), content)
}

// taskFileReader reads one task file by name from the tasks-directory root.
//
// ⚠️ It is a package variable rather than a direct os.Root.ReadFile so a spec can
// count the opens and bytes one update performs. The index's own criteria pin a
// bound on exactly that count — one changed file must cost one open and its own
// bytes, against the 6,057 opens and 61 MB a wholesale rebuild spent — and a
// count cannot be asserted against a reader the spec cannot see. The alternative
// is asserting the cost by re-deriving it from this source, which is the claim
// under test rather than evidence for it.
//
// ⚠️ Every task-file read in the package goes through here, including the boot
// walk's: a spec that counts must therefore install its counter AFTER
// construction, or it counts the boot build as if it were the change.
var taskFileReader = func(root *os.Root, name string) ([]byte, error) {
	return root.ReadFile(name)
}

// stampOf reads a directory entry's size and modification time without opening
// the file. It reports false when the entry cannot be stamped at all, which the
// reconcile reads as "changed" and re-reads rather than skipping.
func stampOf(entry os.DirEntry) (fileStamp, bool) {
	info, err := entry.Info()
	if err != nil {
		return fileStamp{}, false
	}
	return fileStamp{size: info.Size(), modTimeNano: info.ModTime().UnixNano()}, true
}

// rootStat stamps one task file by name from the tasks-directory root.
//
// ⚠️ It is a stat, not an open: a path that cannot be stamped is reported false
// and the caller records no stamp for it, which makes the next reconcile re-read
// that file rather than trust a stamp nobody wrote. It is deliberately separate
// from the content read so ApplyPaths can stamp BEFORE reading — see there for
// why the order matters.
func rootStat(root *os.Root, name string) (fileStamp, bool) {
	info, err := root.Stat(name)
	if err != nil {
		return fileStamp{}, false
	}
	return fileStamp{size: info.Size(), modTimeNano: info.ModTime().UnixNano()}, true
}

// indexContent indexes one task file's content under its vault-relative path.
//
// ⚠️ It is the single place a task file's frontmatter is interpreted, so the
// boot walk, the incremental update and the reconcile all derive identical
// entries from identical bytes. Three callers, one reading — a second
// interpretation is how the incremental path and the full path come to
// disagree about the same file.
func (t *taskIndex) indexContent(path, name string, content []byte) {
	stamp := normalizeSessionID(frontmatterValue(content, taskSessionKey))
	sessionIDs := taskSessionIDs(content)
	if len(sessionIDs) == 0 {
		// No frontmatter, no session key, or no session recorded at all: the
		// file contributes no entry rather than an entry under "".
		return
	}
	task := Task{
		Name: strings.TrimSuffix(name, ".md"),
		Path: path,
	}
	// The production-touching fact rides the same read: the whole file is already
	// in memory here, so the marker costs no second ReadFile and no directory
	// scan.
	task.ProductionTouching = hasProductionTouchingMarker(content)
	// The goal and the topic ride with the task: both derive from this file's
	// `goals:` list, so they are resolved here, once, rather than at page load.
	declared := declaredGoalTitles(content)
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
	t.addCandidate(path, stamp, sessionIDs, taskEntry{
		task:          task,
		terminal:      isTerminalTaskStatus(frontmatterValue(content, taskStatusKey)),
		declaredGoals: declared,
	})
}

// declaredGoalTitles returns every wikilink title in a task's `goals:` list, in
// order and unfiltered by whether the title exists as a goal file.
//
// ⚠️ The filtering is resolveGoal's job, and keeping the raw list is what lets a
// reconcile re-resolve a reused entry against a refreshed goal set without
// re-reading the task file. Storing only the *resolved* title would freeze the
// answer a task gave when a goal file did not yet exist.
//
// ⚠️ The encoding, measured live over 1,619 goal-carrying tasks: every entry is
// a **quoted Obsidian wikilink** — `- "[[Goal Title]]"` — with single-quoted
// (`- '[[Goal Title]]'`) and 4-space-indented variants also occurring, and the
// empty form is inline (`goals: []`). Quotes, `[[ ]]` brackets and any
// `|alias` are stripped by wikilinkTitle before the path is built. A bare title
// is not a valid entry and yields nothing rather than being accepted.
//
// ⚠️ A task carrying several goals resolves the **first** one that exists; the
// rest are unrendered, deliberately.
func declaredGoalTitles(content []byte) []string {
	entries := frontmatterList(content, taskGoalsKey)
	titles := make([]string, 0, len(entries))
	for _, entry := range entries {
		if title, ok := wikilinkTitle(entry); ok {
			titles = append(titles, title)
		}
	}
	return titles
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

// addCandidate records one candidate under every session the file records and
// re-derives each of those sessions' winner.
func (t *taskIndex) addCandidate(path, stampID string, sessionIDs []string, entry taskEntry) {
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

// forgetPath removes the file at path from the index and from the stamp map.
//
// ⚠️ A path that is absent from the index is a no-op rather than an error: the
// reconcile sees every `.md` file under `25 Tasks/`, and a file that records no
// session is never indexed, so most paths it names have nothing to forget.
func (t *taskIndex) forgetPath(path string) {
	delete(t.fileStamps, path)
	old, ok := t.byPath[path]
	if !ok {
		return
	}
	delete(t.byPath, path)
	for _, sessionID := range old.sessionIDs {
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
// ⚠️ Several files may carry the same claude_session_id — measured in the live
// vault, 33 session ids map to between 2 and 6 task files. A session can also
// now be listed in another page's `metrics_sessions`, which widens its candidate
// set further. The tie-break, in order: prefer the file whose `status` is
// neither `completed` nor `aborted`, because that is the task the session is
// still anchored to; then prefer the file that names the session as its
// `claude_session_id` over one that only lists it in `metrics_sessions`, because
// the stamp is the explicit ownership record; then the lexicographically last
// path wins.
//
// ⚠️ Candidates are visited in **ascending path order**, which is the order
// os.ReadDir produced them in during the boot walk, so an incremental update
// and a full walk agree on the winner for every session. Iterating the map
// directly would make the winner depend on Go's map order and flip between
// two equally valid answers from one render to the next.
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
// The ranking, in order: a page the session is still anchored to (not terminal)
// beats a terminal one; then the page naming the session as its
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

// frontmatterValue returns the value of the scalar `key` in content's YAML
// frontmatter block, or "" when there is no block, the block is never closed,
// or the key is absent.
//
// ⚠️ Parsed by hand on purpose. The block is a flat list of `key: value` lines
// and this reads exactly one scalar key; go.mod carries a YAML parser only as
// an **indirect** dependency and no Go file imports one, so using it would
// promote a YAML library to a direct dependency to read a single scalar.
func frontmatterValue(content []byte, key string) string {
	for _, line := range frontmatterLines(content) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		// Clone: the value is a substring of the block copy frontmatterLines
		// splits, so returning it uncloned pins that whole block for as long as the
		// caller keeps the value. The block is a few hundred bytes, not the file —
		// frontmatterLines stopped copying the file — so this is no longer the
		// 135 MB of pinned task files measured 2026-11-02. It still earns its place:
		// the index holds these values for the life of the process, and cloning
		// lets the block copy be collected.
		return strings.Clone(strings.TrimSpace(value))
	}
	return ""
}

// frontmatterLines returns the lines between the first two lines that are
// exactly `---`, or nil when there is no such pair.
//
// ⚠️ It splits the frontmatter BLOCK, not the file. The block is a sub-slice of
// content and is found by scanning, so the only allocation here is a copy of the
// block itself — a few hundred bytes — instead of a copy of the whole file.
//
// ⚠️ The copy mattered. This used to convert all of content to a string and run
// a CRLF ReplaceAll over it, so every read copied the whole file twice, and
// indexContent performs three such reads per task file. Measured 2026-11-03 over
// the operator's vault — 10,132 task files, 118.7 MB — the startup index pass
// allocated roughly 730 MB, and the process footprint read 605 MB sixteen
// seconds after start, before a single request was served. That startup peak is
// the floor a later fix cannot get under: macOS keeps the released pages counted
// in `phys_footprint`, so the footprint tracks the peak rather than the ~21 MB
// live heap.
func frontmatterLines(content []byte) []string {
	block := frontmatterBlock(content)
	if block == nil {
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(block), "\r\n", "\n"), "\n")
}

// frontmatterBlock returns the bytes between the first two lines that are
// exactly `---`, or nil when there is no such pair.
//
// ⚠️ It returns a SUB-SLICE of content and never copies it. A task file is
// ~12 KB on average and its frontmatter is a few hundred bytes, so scanning to
// the block and copying only that is what keeps the index pass proportional to
// the frontmatter rather than to the whole corpus.
func frontmatterBlock(content []byte) []byte {
	start := -1
	for pos := 0; pos < len(content); {
		line, next := contentLine(content, pos)
		if isFrontmatterDelimiter(line) {
			if start >= 0 {
				return content[start:pos]
			}
			start = next
		}
		pos = next
	}
	return nil
}

// contentLine returns the line beginning at pos and the offset of the line that
// follows it, with any trailing carriage return trimmed. An unterminated last
// line reports len(content) as its successor, which ends the caller's scan.
func contentLine(content []byte, pos int) ([]byte, int) {
	rest := content[pos:]
	if i := indexNewline(rest); i >= 0 {
		return trimCarriageReturn(rest[:i]), pos + i + 1
	}
	return trimCarriageReturn(rest), len(content)
}

// indexNewline returns the offset of the first '\n' in b, or -1.
func indexNewline(b []byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			return i
		}
	}
	return -1
}

// trimCarriageReturn drops one trailing '\r', the CRLF line ending.
func trimCarriageReturn(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\r' {
		return b[:len(b)-1]
	}
	return b
}

// isFrontmatterDelimiter reports whether line is exactly the `---` fence.
func isFrontmatterDelimiter(line []byte) bool {
	return len(line) == 3 && line[0] == '-' && line[1] == '-' && line[2] == '-'
}

// frontmatterList returns the entries of the list `key` in content's YAML
// frontmatter block, or nil when there is no block, the key is absent, or the
// key line carries the inline empty form `[]`.
//
// The entries are the lines that follow the key line while their trimmed form
// starts with `-`; the first line that does not ends the list, so the next
// frontmatter key terminates it. Parsed by hand for the same reason
// frontmatterValue is: the block is a flat list of lines, and go.mod carries a
// YAML parser only as an indirect dependency.
//
// ⚠️ The block comes from frontmatterLines, which excludes the closing `---`
// delimiter. That matters here and not for frontmatterValue: the delimiter line
// starts with `-`, so a reader that re-split the content itself would collect it
// as an entry.
//
//nolint:unparam // key mirrors frontmatterValue's shape; one key is passed today
func frontmatterList(content []byte, key string) []string {
	var entries []string
	inList := false
	for _, line := range frontmatterLines(content) {
		if !inList {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != key {
				continue
			}
			if strings.TrimSpace(value) == "[]" {
				return nil
			}
			inList = true
			continue
		}
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-") {
			break
		}
		// Clone for the same reason frontmatterValue does: an uncloned entry pins
		// the block copy it was split from, and the index keeps these for the life
		// of the process.
		entries = append(entries, strings.Clone(trimmed))
	}
	return entries
}

// taskSessionIDs returns every session id a task file records: its
// `claude_session_id` stamp first, then each `metrics_sessions` entry's
// session_id, de-duplicated in order.
//
// ⚠️ The stamp alone is not the whole record. A work-on that spawns a session
// against a page already carrying another owner appends a `metrics_sessions`
// entry for the new session and leaves the stamp untouched (vault-cli
// pkg/ops/workon.go — the `if refreshed.ClaudeSessionID() == ""` guard), so the
// page records a session that worked it without stamping it. Reading only the
// stamp left that producer with no task, and its cards resolved to no owner.
func taskSessionIDs(content []byte) []string {
	var ids []string
	seen := make(map[string]struct{})
	add := func(id string) {
		id = normalizeSessionID(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		// Clone for the same reason frontmatterValue does: the id is a substring
		// of the block copy frontmatterLines splits, and the index keeps it for
		// the life of the process.
		ids = append(ids, strings.Clone(id))
	}
	add(frontmatterValue(content, taskSessionKey))
	for _, id := range frontmatterMetricsSessionIDs(content) {
		add(id)
	}
	return ids
}

// frontmatterMetricsSessionIDs returns the session_id of every entry in the
// `metrics_sessions` list, in order.
//
// ⚠️ It is a list of maps, so frontmatterList is not enough: that helper returns
// each whole list item, and the id sits inside an item alongside `started_at`.
// The list ends at the first line that is neither a list item nor an indented
// continuation of one, which is how the next top-level key terminates it.
//
// The supported encoding is block style — `- session_id: <id>`, or a bare `-`
// followed by an indented `session_id:` — which is the form vault-cli writes. A
// flow-style list (`metrics_sessions: [{...}]`) is not parsed; the vault does
// not emit one.
func frontmatterMetricsSessionIDs(content []byte) []string {
	var ids []string
	inList := false
	for _, line := range frontmatterLines(content) {
		if !inList {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != metricsSessionKey {
				continue
			}
			if strings.TrimSpace(value) == "[]" {
				return nil
			}
			inList = true
			continue
		}
		if !lineContinuesList(line) {
			break
		}
		if id, ok := metricsSessionIDFromLine(line); ok {
			ids = append(ids, strings.Clone(id))
		}
	}
	return ids
}

// lineContinuesList reports whether a frontmatter line still belongs to the list
// above it: a blank line, a `-` item, or an indented continuation of one. The
// first line that is none of those is the next top-level key.
func lineContinuesList(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "-") ||
		strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
}

// metricsSessionIDFromLine returns the session id on one `metrics_sessions` list
// line, or ok false for a line that carries another field (`started_at`) or none.
func metricsSessionIDFromLine(line string) (string, bool) {
	name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok {
		return "", false
	}
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "-"))
	if name != metricsSessionIDKey {
		return "", false
	}
	id := normalizeSessionID(value)
	return id, id != ""
}

// normalizeSessionID trims a frontmatter session value to the bare id: the
// surrounding quotes the vault writes in either form (`claude_session_id: abc`
// and `claude_session_id: "abc"`), a trailing YAML comment, and the null forms.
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

// goalTopic is the topic page a goal is listed by: its title and its path
// relative to the vault root, e.g. `23 Topics/Attention Board Polish.md`.
type goalTopic struct {
	name string
	path string
}

// readGoalTitles records on the index the titles the vault holds as goals: one
// per `*.md` entry under `<vault>/24 Goals/`, keyed by the filename without its
// `.md` suffix.
//
// A missing or unreadable directory yields an empty set, logged at V(2) —
// fail-soft, because a vault with no goal directory is a legal state and must
// resolve no goal rather than fail the page. Only os.ReadDir is needed: this
// reads no file by name.
func (t *taskIndex) readGoalTitles(vaultDir string) {
	t.goals = map[string]struct{}{}
	goalsDir := filepath.Join(vaultDir, goalDirName)
	entries, err := os.ReadDir(goalsDir)
	if err != nil {
		glog.V(2).Infof("read vault goals dir %s failed: %v", goalsDir, err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		t.goals[strings.TrimSuffix(entry.Name(), ".md")] = struct{}{}
	}
}

// readGoalTopics records on the index, per goal title, the topic page that lists
// it, built from every `*.md` under `<vault>/23 Topics/`.
//
// ⚠️ The topic encoding, measured over all 12 topic pages in the live vault:
// each uses exactly the heading `## Goals`, with entries as **bare wikilinks**
// (`- [[Title]]`). The section runs from the line after that heading to the
// next line whose trimmed form starts with `#`, or to the end of the file; only
// lines inside it whose trimmed form starts with `-` contribute an entry. A
// page with no `## Goals` heading, or with a `### Goals` subheading instead,
// resolves no topic.
//
// ⚠️ A `## Goals` section **mixes goals and tasks** — `23 Topics/Attention
// Board Polish.md` lists 8 entries, all tasks and zero goals, and four titles
// exist as both a goal file and a task file. A title is therefore kept only
// when it is in `goals`, the set read from `24 Goals/`; the section is never
// trusted to contain only goals.
//
// ⚠️ No tie-break for a goal listed by several topics: the first topic found
// wins, and with os.ReadDir's sorted order that is the lexicographically first
// topic path. A title's topic is recorded only when it has none yet.
//
// It fails soft: an unreadable directory or file yields no topic for the
// affected goals, logged at V(2)/V(3), never an error. Each file is read
// through an os.Root handle opened once, so a name taken from the directory
// listing can never walk out of the directory.
func (t *taskIndex) readGoalTopics(ctx context.Context, vaultDir string) {
	t.goalTopics = map[string]goalTopic{}
	t.topics = map[string]struct{}{}
	topicsDir := filepath.Join(vaultDir, topicDirName)
	entries, err := os.ReadDir(topicsDir)
	if err != nil {
		glog.V(2).Infof("read vault topics dir %s failed: %v", topicsDir, err)
		return
	}
	// Every topic page is a subject a manager can name, whether or not it
	// lists a goal, so the title set is recorded before the goal-gated walk.
	t.recordTopicTitles(entries)
	if len(t.goals) == 0 {
		return
	}
	root, err := os.OpenRoot(topicsDir)
	if err != nil {
		glog.V(2).Infof("open vault topics dir %s failed: %v", topicsDir, err)
		return
	}
	defer root.Close()
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			glog.V(3).Infof("goal topic index build cancelled")
			return
		default:
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		content, err := root.ReadFile(entry.Name())
		if err != nil {
			glog.V(3).Infof("read vault topic %s failed: %v", entry.Name(), err)
			continue
		}
		for _, title := range goalSectionTitles(content) {
			if _, isGoal := t.goals[title]; !isGoal {
				continue
			}
			if _, seen := t.goalTopics[title]; seen {
				continue
			}
			t.goalTopics[title] = goalTopic{
				name: strings.TrimSuffix(entry.Name(), ".md"),
				path: filepath.Join(topicDirName, entry.Name()),
			}
		}
	}
}

// goalSectionTitles returns the titles listed under the `## Goals` heading of a
// topic page, as bare wikilinks (`- [[Title]]`).
//
// The section runs from the line after that heading to the next line whose
// trimmed form starts with `#`, or to the end of the file; only lines inside it
// whose trimmed form starts with `-` contribute an entry. A page with no
// `## Goals` heading, or with a `### Goals` subheading instead, contributes
// nothing — the subheading ends the scan before any entry is read.
func goalSectionTitles(content []byte) []string {
	var titles []string
	inSection := false
	lines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inSection {
			if trimmed == topicGoalsHeading {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			break
		}
		if !strings.HasPrefix(trimmed, "-") {
			continue
		}
		title, ok := wikilinkTitle(trimmed)
		if !ok {
			continue
		}
		titles = append(titles, title)
	}
	return titles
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

// SubjectTitles returns every goal title and every topic title the serving
// index holds, goals first. The order carries no meaning; callers build a set.
func (t *taskIndex) SubjectTitles() []string {
	if t == nil {
		return nil
	}
	t.reconcileIfBackstopLapsed()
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

// recordTopicTitles records every `*.md` entry of the topics directory as a
// topic title. It is a fact of its own — the set a manager's name can name —
// distinct from readGoalTopics' goal-to-topic map, which only goal-listing
// topics contribute to.
func (t *taskIndex) recordTopicTitles(entries []os.DirEntry) {
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		t.topics[strings.TrimSuffix(entry.Name(), ".md")] = struct{}{}
	}
}
