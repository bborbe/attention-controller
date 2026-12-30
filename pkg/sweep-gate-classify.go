// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sweepGateClassifyActionableCode is the classifier's "the operator must see this"
// exit code, unchanged from the script.
const sweepGateClassifyActionableCode = 10

// sweepGateClassifierErrorMarker is the once-per-distinct-line marker for the
// crash path. It lives in the pass's own state dir, exactly as the script's did.
const sweepGateClassifierErrorMarker = "classifier-error.txt"

// sweepGateSnapshotTask is one row as the snapshot records it.
//
// ⚠️ The diff reads only the fields sweepGateRowEvents compares (status, phase,
// liveness, stuck, deferred); the rest are carried across ticks for other
// readers. The snapshot is compared across ticks, so adding a field the diff
// reads changes what a later tick can detect — a field the script did not
// record cannot start producing events.
type sweepGateSnapshotTask struct {
	Status       string `json:"status"`
	Phase        string `json:"phase"`
	Session      string `json:"session"`
	Liveness     string `json:"liveness"`
	Stuck        bool   `json:"stuck"`
	ProgressHash string `json:"progress_hash"`
	Met          string `json:"met"`
	// Deferred is sweepGateIsDeferred(now, defer_date) at the tick's instant. A
	// row crossing from deferred to due is the `defer due` actionable transition.
	Deferred bool `json:"deferred"`
	// ProgressChangedAt is when the task's log file was last observed to change
	// (RFC3339). It is carried across ticks so the idle-stuck rule can measure
	// the log file's age instead of the page's. Empty for a task with no log
	// file — the page's own change instant is the signal there.
	ProgressChangedAt string `json:"progress_changed_at,omitempty"`
	// Bucket is the sweep reader's per-task bucket KEY (`progressing`,
	// `orphaned`, `waiting`, …), copied verbatim from the prior snapshot so a
	// gate rewrite does not erase the manager's last recorded bucket.
	//
	// ⚠️ Never recomputed here: the manager's `--save` is what advances the
	// baseline, and a gate tick that recomputed the bucket would swallow a
	// bucket move before the next `--bucket-delta` could report it. Empty when
	// the prior snapshot carried none (first run, or a snapshot written before
	// this field existed) — the delta then reads uncomputable, never a false
	// `no change`.
	Bucket string `json:"bucket,omitempty"`
}

// sweepGateSnapshot is the per-tick record the next tick diffs against.
type sweepGateSnapshot struct {
	RecordedAt string                           `json:"recorded_at"`
	FailOpen   *string                          `json:"fail_open"`
	Events     []string                         `json:"events"`
	Tasks      map[string]sweepGateSnapshotTask `json:"tasks"`
}

// SweepGateZeroRowsReason is the named fail-open reason a subject that resolves
// zero tracked rows reports.
//
// ⚠️ It is a fail-open, never an empty diff: a subject that resolved no rows has
// proved nothing about its manager, and reporting it as "nothing changed" is
// the false clean the goal's SC1 falsifier names ("a gate that reports
// 'unchanged' without having read any rows"). The reason is a constant so the
// once-per-distinct-reason suppression keeps a persistently empty subject to
// one notification rather than one per tick.
const SweepGateZeroRowsReason = "zero rows: subject resolved 0 tasks"

// SweepGateFailOpenReason returns the reason a gate verdict carries after the
// `fail-open` marker, or the empty string when the verdict is not a fail-open.
//
// ⚠️ The strip set is ` :)` — the same characters the script trimmed. Widening it
// would change the reason text and therefore the once-per-distinct-reason
// suppression key.
func SweepGateFailOpenReason(verdict string) string {
	if !strings.Contains(verdict, "fail-open") {
		return ""
	}
	_, after, found := strings.Cut(verdict, "fail-open")
	if !found {
		return ""
	}
	return strings.Trim(after, " :)")
}

// SweepGateClassifyDiff produces the actionable events between two snapshots.
//
// A row absent from prev is progress-only: a new member's later transitions count,
// but its arrival does not.
func SweepGateClassifyDiff(
	prev map[string]sweepGateSnapshotTask,
	cur map[string]sweepGateSnapshotTask,
) []string {
	names := make([]string, 0, len(cur))
	for name := range cur {
		names = append(names, name)
	}
	sort.Strings(names)

	events := make([]string, 0, 4)
	for _, name := range names {
		previous, known := prev[name]
		if !known {
			// A new member is progress-only; its later transitions count.
			continue
		}
		events = append(events, sweepGateRowEvents(name, previous, cur[name])...)
	}
	return events
}

// sweepGateRowEvents is the per-row half of the diff: the five transitions the
// classifier calls actionable, in the order it tests them.
func sweepGateRowEvents(name string, p, c sweepGateSnapshotTask) []string {
	events := make([]string, 0, 2)
	if c.Status != p.Status && (c.Status == "completed" || c.Status == "aborted") {
		events = append(events, c.Status+": "+name)
	}
	if c.Phase != p.Phase && c.Phase == "human_review" {
		events = append(events, "human_review: "+name)
	}
	if c.Liveness != p.Liveness && c.Liveness == string(SweepGateLivenessParked) {
		events = append(events, "gate raised: "+name)
	}
	if c.Stuck && !p.Stuck {
		events = append(events, "stuck: "+name)
	}
	if sweepGateWorkerGone(p, c) {
		events = append(events, "worker gone: "+name)
	}
	// The sixth transition: a row whose defer_date came due. Without it the
	// deferred bit moves the digest and the tick lands progress-only, so a
	// gate-only manager never wakes for a due defer_date.
	if p.Deferred && !c.Deferred {
		events = append(events, "defer due: "+name)
	}
	return events
}

// sweepGateIsDeferred reports whether a raw `defer_date` value is still ahead of
// now — the same rule as claude-supervisor's sweepgate.IsDeferred: a bare date
// or a UTC-midnight datetime is a calendar date compared to today's LOCAL date;
// any other RFC 3339 instant (or offset-less wall-clock datetime) is an instant
// compared to now. Empty or unparseable is not deferred.
func sweepGateIsDeferred(now time.Time, raw string) bool {
	trimmed := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `'"`))
	if trimmed == "" {
		return false
	}
	if instant, ok := sweepGateParseDeferInstant(trimmed); ok {
		return instant.After(now)
	}
	year, month, date, ok := sweepGateParseDeferDate(trimmed)
	if !ok {
		return false
	}
	todayYear, todayMonth, todayDate := now.Local().Date()
	if year != todayYear {
		return year > todayYear
	}
	if month != todayMonth {
		return month > todayMonth
	}
	return date > todayDate
}

var (
	sweepGateDeferDateRe = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})`)
	sweepGateDeferDayRe  = regexp.MustCompile(
		`^\d{4}-\d{2}-\d{2}(?:[T ]00:00(?::00(?:\.0+)?)?Z)?$`,
	)
	sweepGateDeferLocalLayouts = []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05"}
)

// sweepGateParseDeferInstant returns the instant a TIMED defer_date names. It is
// false for the two day-granular shapes (bare date, UTC midnight), which are
// calendar dates and never instants.
func sweepGateParseDeferInstant(raw string) (time.Time, bool) {
	if sweepGateDeferDayRe.MatchString(raw) {
		return time.Time{}, false
	}
	if instant, err := time.Parse(time.RFC3339, raw); err == nil {
		return instant, true
	}
	for _, layout := range sweepGateDeferLocalLayouts {
		if instant, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return instant, true
		}
	}
	return time.Time{}, false
}

// sweepGateParseDeferDate parses the date prefix of either stored defer_date
// shape and returns its calendar parts.
func sweepGateParseDeferDate(raw string) (int, time.Month, int, bool) {
	match := sweepGateDeferDateRe.FindStringSubmatch(raw)
	if match == nil {
		return 0, 0, 0, false
	}
	year, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, 0, false
	}
	month, err := strconv.Atoi(match[2])
	if err != nil {
		return 0, 0, 0, false
	}
	date, err := strconv.Atoi(match[3])
	if err != nil {
		return 0, 0, 0, false
	}
	return year, time.Month(month), date, true
}

// sweepGateWorkerGone is the fifth transition: a session that was live or parked
// is gone while the task still reads in_progress — a worker that died mid-task.
func sweepGateWorkerGone(p, c sweepGateSnapshotTask) bool {
	wasOwned := p.Liveness == string(SweepGateLivenessLive) ||
		p.Liveness == string(SweepGateLivenessParked)
	return wasOwned &&
		c.Liveness == string(SweepGateLivenessNone) &&
		c.Status == "in_progress"
}

// SweepGateSnapshotPath is where one subject's snapshot lives.
func SweepGateSnapshotPath(stateDir, subject string) string {
	return filepath.Join(stateDir, sweepGateSlug(subject)+".snapshot.json")
}

// SweepGateLoadSnapshot reads one snapshot, or nil when it is absent or unusable.
//
// ⚠️ A snapshot without a `tasks` key is NOT a baseline: the script refused it, so
// a corrupt file cannot be diffed against and cannot invent events.
func SweepGateLoadSnapshot(path string) *sweepGateSnapshot {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var snapshot sweepGateSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil
	}
	if snapshot.Tasks == nil {
		return nil
	}
	return &snapshot
}

// SweepGateSaveSnapshot writes the snapshot atomically and appends to the history.
func SweepGateSaveSnapshot(
	path string,
	tasks map[string]sweepGateSnapshotTask,
	failOpen string,
	events []string,
	now libtime.DateTime,
) error {
	if tasks == nil {
		tasks = map[string]sweepGateSnapshotTask{}
	}
	snapshot := sweepGateSnapshot{
		RecordedAt: now.String(),
		Events:     events,
		Tasks:      tasks,
	}
	if failOpen != "" {
		reason := failOpen
		snapshot.FailOpen = &reason
	}
	payload, err := json.MarshalIndent(snapshot, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// Append-only history: the replay record the equivalence check reads.
	history, err := os.OpenFile(
		strings.TrimSuffix(path, ".json")+".history.jsonl",
		os.O_APPEND|os.O_CREATE|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		return nil // best effort, as the script's was
	}
	defer history.Close()
	compact, err := json.Marshal(snapshot)
	if err != nil {
		return nil
	}
	_, _ = history.Write(append(compact, '\n'))
	return nil
}

// SweepGateClassifierDeferredPath is the classifier-owned last-seen deferred state
// for one subject.
//
// ⚠️ It is deliberately a separate file from the shared <slug>.snapshot.json:
// claude-wrapper's manager round overwrites that snapshot on every round with
// `deferred` computed at the round's instant, so a row crossing from deferred to
// due between ticks would be erased from the shared snapshot before the hourly
// pass reads it. The classifier's own last-seen bit is what the `defer due`
// transition compares against.
func SweepGateClassifierDeferredPath(stateDir, subject string) string {
	return filepath.Join(stateDir, sweepGateSlug(subject)+".classifier-deferred.json")
}

// sweepGateClassifierDeferred is the classifier-owned per-row deferred state one
// tick writes and the next tick reads.
type sweepGateClassifierDeferred struct {
	RecordedAt string          `json:"recorded_at"`
	Deferred   map[string]bool `json:"deferred"`
}

// SweepGateLoadClassifierDeferred reads the classifier-owned deferred map, or nil
// when the file is absent or unusable.
func SweepGateLoadClassifierDeferred(path string) map[string]bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var state sweepGateClassifierDeferred
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil
	}
	if state.Deferred == nil {
		return nil
	}
	return state.Deferred
}

// SweepGateSaveClassifierDeferred writes the classifier-owned deferred map
// atomically.
func SweepGateSaveClassifierDeferred(
	path string,
	deferred map[string]bool,
	now libtime.DateTime,
) error {
	if deferred == nil {
		deferred = map[string]bool{}
	}
	payload, err := json.MarshalIndent(sweepGateClassifierDeferred{
		RecordedAt: now.String(),
		Deferred:   deferred,
	}, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// sweepGateWithClassifierDeferred returns a copy of the previous rows with each
// row's Deferred taken from the classifier-owned last-seen state when it has one.
//
// ⚠️ A row the classifier state does not know (first tick after the file
// appeared, or a row new to the tracked set) keeps the shared snapshot's bit.
func sweepGateWithClassifierDeferred(
	prev map[string]sweepGateSnapshotTask,
	classifierDeferred map[string]bool,
) map[string]sweepGateSnapshotTask {
	if len(classifierDeferred) == 0 {
		return prev
	}
	out := make(map[string]sweepGateSnapshotTask, len(prev))
	for name, row := range prev {
		if deferred, ok := classifierDeferred[name]; ok {
			row.Deferred = deferred
		}
		out[name] = row
	}
	return out
}

// sweepGateDeferredOf extracts each row's deferred bit for the classifier-owned
// state the next tick reads.
func sweepGateDeferredOf(tasks map[string]sweepGateSnapshotTask) map[string]bool {
	out := make(map[string]bool, len(tasks))
	for name, task := range tasks {
		out[name] = task.Deferred
	}
	return out
}

// SweepGateGoClassifier classifies a change-wake in-process, replacing the script
// spawn.
//
// ⚠️ It is the script's `main()`: read the previous snapshot, decide whether this
// wake is a fail-open, otherwise compute the current state and diff it, persist,
// and print one line per event. The exit code carries the verdict, so the caller
// needs no second signal.
type SweepGateGoClassifier struct {
	client       vaultapi.Client
	store        AttentionStore
	now          libtime.CurrentDateTimeGetter
	registryDir  string
	heartbeatDir string
	// gateFeed overrides the store read when set. It exists so the equivalence
	// harness can drive the same feed the script sees without standing up a store,
	// and so a future caller that already holds the items can pass them in.
	gateFeed SweepGateGateFeed
}

// NewSweepGateGoClassifier builds the in-process classifier.
func NewSweepGateGoClassifier(
	client vaultapi.Client,
	store AttentionStore,
	now libtime.CurrentDateTimeGetter,
) *SweepGateGoClassifier {
	return &SweepGateGoClassifier{
		client:       client,
		store:        store,
		now:          now,
		registryDir:  SweepGateRegistryDir(),
		heartbeatDir: SweepGateHeartbeatDir(),
	}
}

// WithGateFeed replaces the store read with a caller-supplied feed.
func (c *SweepGateGoClassifier) WithGateFeed(feed SweepGateGateFeed) *SweepGateGoClassifier {
	c.gateFeed = feed
	return c
}

// WithDirs overrides the registry and heartbeat directories.
func (c *SweepGateGoClassifier) WithDirs(registryDir, heartbeatDir string) *SweepGateGoClassifier {
	c.registryDir = registryDir
	c.heartbeatDir = heartbeatDir
	return c
}

// Classify implements SweepGateClassifier.
func (c *SweepGateGoClassifier) Classify(
	ctx context.Context,
	subject string,
	vault string,
	gateVerdict string,
	stateDir string,
) (SweepGateClassifyResult, error) {
	result, err := c.classify(ctx, subject, vault, gateVerdict, stateDir)
	if err == nil {
		return result, nil
	}
	// ⚠️ Fail OPEN, matching the script: an unreadable state must never read as
	// "nothing to tell". The line is emitted once per distinct text, so a persistent
	// crash cannot page on every tick.
	line := "fail-open: classifier error: " + err.Error()
	if c.errorAlreadyReported(stateDir, line) {
		return SweepGateClassifyResult{ExitCode: 0}, nil
	}
	return SweepGateClassifyResult{
		ExitCode: sweepGateClassifyActionableCode,
		Output:   line,
	}, nil
}

// classify is the happy path.
func (c *SweepGateGoClassifier) classify(
	ctx context.Context,
	subject string,
	vault string,
	gateVerdict string,
	stateDir string,
) (SweepGateClassifyResult, error) {
	path := SweepGateSnapshotPath(stateDir, subject)
	prev := SweepGateLoadSnapshot(path)
	deferredPath := SweepGateClassifierDeferredPath(stateDir, subject)
	// ⚠️ The shared snapshot is overwritten by claude-wrapper's manager round on
	// every round with `deferred` computed at the round's instant, so prev.Deferred
	// read from it can already be false for a row that came due since the last
	// classifier tick. The classifier's own last-seen bit is the baseline.
	classifierDeferred := SweepGateLoadClassifierDeferred(deferredPath)
	now := c.now.Now().Time()

	if reason := SweepGateFailOpenReason(gateVerdict); reason != "" {
		return c.recordFailOpen(ctx, path, stateDir, prev, reason, libtime.DateTime(now))
	}

	current, err := c.currentState(ctx, subject, vault, stateDir, libtime.DateTime(now), prev)
	if err != nil {
		return SweepGateClassifyResult{}, err
	}
	if len(current) == 0 {
		// ⚠️ Zero rows is a fail-open, never an empty diff: a gate that resolved
		// nothing must not report "nothing changed" (the goal's SC1 falsifier).
		return c.recordFailOpen(
			ctx, path, stateDir, prev, SweepGateZeroRowsReason, libtime.DateTime(now),
		)
	}
	var events []string
	if prev != nil {
		events = SweepGateClassifyDiff(
			sweepGateWithClassifierDeferred(prev.Tasks, classifierDeferred), current,
		)
	}
	if err := SweepGateSaveSnapshot(
		path, current, "", events, libtime.DateTime(now),
	); err != nil {
		return SweepGateClassifyResult{}, errors.Wrap(ctx, err, "save snapshot failed")
	}
	if err := SweepGateSaveClassifierDeferred(
		deferredPath, sweepGateDeferredOf(current), libtime.DateTime(now),
	); err != nil {
		return SweepGateClassifyResult{}, errors.Wrap(
			ctx, err, "save classifier deferred state failed",
		)
	}
	// A clean run clears a recorded crash, so a recurrence notifies again.
	c.clearErrorMarker(stateDir)
	return sweepGateEventsResult(events), nil
}

// recordFailOpen records one fail-open reason and reports it once per distinct
// reason.
//
// ⚠️ The previous task state is kept rather than diffed against a state that
// was never read, so a read failure or a zero-row resolution cannot manufacture
// or erase a row transition.
func (c *SweepGateGoClassifier) recordFailOpen(
	ctx context.Context,
	path string,
	stateDir string,
	prev *sweepGateSnapshot,
	reason string,
	now libtime.DateTime,
) (SweepGateClassifyResult, error) {
	var events []string
	if prev == nil || prev.FailOpen == nil || *prev.FailOpen != reason {
		events = []string{"fail-open: " + reason}
	}
	var tasks map[string]sweepGateSnapshotTask
	if prev != nil {
		tasks = prev.Tasks
	}
	if err := SweepGateSaveSnapshot(path, tasks, reason, events, now); err != nil {
		return SweepGateClassifyResult{}, errors.Wrap(ctx, err, "save snapshot failed")
	}
	c.clearErrorMarker(stateDir)
	return sweepGateEventsResult(events), nil
}

// currentState resolves the subject's tracked rows and applies both enrichment
// rules, mirroring the script's `current_state`.
func (c *SweepGateGoClassifier) currentState(
	ctx context.Context,
	subject string,
	vault string,
	stateDir string,
	now libtime.DateTime,
	prev *sweepGateSnapshot,
) (map[string]sweepGateSnapshotTask, error) {
	_, members, err := SweepGateResolveSubject(ctx, c.client, vault, subject)
	if err != nil {
		return nil, err
	}
	tracked, err := SweepGateResolveTracked(ctx, c.client, vault, members)
	if err != nil {
		return nil, err
	}
	feed := c.gateFeed
	if feed == nil {
		feed, err = SweepGateOpenGates(ctx, c.store)
		if err != nil {
			return nil, err
		}
	}
	registry := SweepGateReadRegistry(c.registryDir)
	instant := now.Time()
	SweepGateEnrichLiveness(tracked, registry, feed, c.heartbeatDir, instant)

	sweepGateApplyLogChangeClock(tracked, prev, instant)

	busy := SweepGateReadBusySince(ctx, stateDir, subject)
	SweepGateApplyStuck(tracked, registry, busy, instant)

	out := make(map[string]sweepGateSnapshotTask, len(tracked))
	for _, task := range tracked {
		if task == nil {
			continue
		}
		// The gate copies the prior snapshot's bucket key verbatim; it never
		// recomputes it. The manager's `--save` advances the bucket baseline, and
		// a gate tick that recomputed the bucket would swallow a bucket move
		// before the next `--bucket-delta` could report it.
		var bucket string
		if prev != nil {
			if previous, ok := prev.Tasks[task.Name]; ok {
				bucket = previous.Bucket
			}
		}
		out[task.Name] = sweepGateSnapshotTask{
			Status:            task.Status,
			Phase:             task.Phase,
			Session:           task.Session,
			Liveness:          string(task.Liveness),
			Stuck:             task.Stuck,
			ProgressHash:      task.ProgressHash,
			Met:               task.Met,
			Deferred:          sweepGateIsDeferred(instant, task.DeferDate),
			ProgressChangedAt: sweepGateProgressChangedAt(task),
			Bucket:            bucket,
		}
	}
	return out, nil
}

// sweepGateApplyLogChangeClock sets each log-file task's change instant: the
// previous snapshot's value while the log's progress hash is unchanged, and
// now when it moved (or on first sight).
//
// ⚠️ The log file's change time is observed across ticks because vault-api
// serves a page's content, not its mtime. A bulk move that leaves the hash
// unchanged (the entries move to the log verbatim) therefore leaves the clock
// where it was — the move counts as neither progress nor stuck.
func sweepGateApplyLogChangeClock(
	tracked []*SweepGateTask,
	prev *sweepGateSnapshot,
	now time.Time,
) {
	for _, task := range tracked {
		if task == nil || !task.HasLog {
			continue
		}
		if prev != nil {
			if previous, ok := prev.Tasks[task.Name]; ok &&
				previous.ProgressHash == task.ProgressHash &&
				previous.ProgressChangedAt != "" {
				if instant, err := time.Parse(time.RFC3339Nano, previous.ProgressChangedAt); err == nil {
					task.LogChangedAt = instant
					continue
				}
			}
		}
		task.LogChangedAt = now
	}
}

// sweepGateProgressChangedAt renders the task's log change clock for the
// snapshot, or the empty string for a task with no log file.
func sweepGateProgressChangedAt(task *SweepGateTask) string {
	if task == nil || !task.HasLog || task.LogChangedAt.IsZero() {
		return ""
	}
	return libtime.DateTime(task.LogChangedAt).String()
}

// SweepGateReadBusySince reads the gate's cross-tick busy map for one subject.
//
// The gate has already persisted `busy_since` for this tick; replaying it yields
// the same stuck flags without writing anything back.
func SweepGateReadBusySince(
	ctx context.Context,
	stateDir string,
	subject string,
) map[string]SweepGateBusy {
	path := filepath.Join(stateDir, sweepGateSlug(subject)+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var state struct {
		BusySince map[string]struct {
			Since    string `json:"since"`
			Progress string `json:"progress"`
		} `json:"busy_since"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil
	}
	out := make(map[string]SweepGateBusy, len(state.BusySince))
	for name, entry := range state.BusySince {
		instant, err := libtime.ParseDateTime(ctx, entry.Since)
		if err != nil {
			continue
		}
		out[name] = SweepGateBusy{Since: instant.Time(), Progress: entry.Progress}
	}
	return out
}

// errorAlreadyReported reports whether this exact crash line was already emitted,
// recording it when it was not.
func (c *SweepGateGoClassifier) errorAlreadyReported(stateDir, line string) bool {
	path := filepath.Join(stateDir, sweepGateClassifierErrorMarker)
	raw, err := os.ReadFile(path)
	if err == nil && strings.TrimSpace(string(raw)) == line {
		return true
	}
	_ = os.MkdirAll(stateDir, 0o750)
	_ = os.WriteFile(path, []byte(line+"\n"), 0o600)
	return false
}

// clearErrorMarker drops the marker after a clean run.
func (c *SweepGateGoClassifier) clearErrorMarker(stateDir string) {
	_ = os.Remove(filepath.Join(stateDir, sweepGateClassifierErrorMarker))
}

// sweepGateEventsResult renders one stdout line per event, as the script did.
func sweepGateEventsResult(events []string) SweepGateClassifyResult {
	if len(events) == 0 {
		return SweepGateClassifyResult{ExitCode: 0}
	}
	return SweepGateClassifyResult{
		ExitCode: sweepGateClassifyActionableCode,
		Output:   strings.Join(events, "\n"),
	}
}
