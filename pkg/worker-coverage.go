// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	libtime "github.com/bborbe/time"
	"golang.org/x/text/unicode/norm"
)

// Worker coverage answers whether a session's attention card has a live
// manager that could relay it.
//
// The board's default view shows manager-kind cards only, on the assumption
// that a worker's manager handles or relays the worker's question. That
// assumption had no check behind it: where no live manager covers the worker,
// the question is neither relayed nor shown, and the operator cannot answer what
// they cannot see. Measured 2026-11-05 — 9 live sessions parked on a waiting
// verb and 0 cards in the default view.
//
// ⚠️ THE RULE IS claude-supervisor's, NOT OURS. `fleet-board.py`'s
// `build_grouping` parents every session, and this file answers one question
// about that tree: is the session parented to a manager other than the root?
// It is re-derived here from sources this process already holds — the task
// index, the session registry and the liveness checker — rather than by
// running the Python, because a cross-repo runtime dependency would let a
// refactor elsewhere change this service silently. A rule with two homes
// drifts, so the parity spec runs both over the live fleet and asserts
// identical verdicts; see worker-coverage-parity_test.go.
//
// Mirrored, step for step:
//   - A manager is a session whose registry name resolves to a goal or topic
//     page (`manager_subject` sources 2 and 3): the name, or the name less a
//     trailing ` Manager`, exactly and case-insensitively; else a unique
//     normalized prefix of at least workerCoverageTruncationMinPrefix runes
//     across goals and topics together.
//   - A worker is covered when a live manager's subject is one of its task's
//     declared goals (`manager_on_chain`). The goal's TOPIC is deliberately not
//     a rung — a topic manager never parents a worker.
//   - A live **Fleet Manager** — `fleet-board.py`'s `ROOT_NAME`, the root of
//     the grouping — covers any session with no live ancestor, per
//     `docs/fleet-surface.md` § Which manager owns a subject, tier 4. The
//     supervisor's gate relay already routes an unowned gate there
//     (`gate-owner-filter.py` `route_unowned()`), so a card it can relay must
//     not be labelled "no live manager can relay it". With the Fleet Manager
//     live, every card is covered except a manager's own card and the Fleet
//     Manager's own card.
//     ⚠️ "Manager" here means a session whose NAME resolves to a goal or topic.
//     A manager `fleet-board.py` detects only by TAB COLOUR is indistinguishable
//     from a worker to a name-reading rule, so its card is covered too — the
//     known gap the parity spec counts rather than hides.
//   - A manager's own card, and the Fleet Manager's own card, have no relaying
//     parent above them, so both are uncovered.
//
// Known gaps, each counted by the parity spec rather than assumed harmless:
// a task's hand-authored `managed_by`, a task listed directly in a topic's
// `## Goals`, a manager detected only by tab colour or by its loop record
// (`manager_subject` source 1), and sessions anchored in another vault.

//counterfeiter:generate -o ../mocks/worker-coverage.go --fake-name WorkerCoverage . WorkerCoverage

// WorkerCoverage decides, for a page of sessions, which have no live manager
// that could relay their attention card.
//
// It takes the registry as `session id -> name` from the caller rather than
// reading it, because the provenance resolver already holds a cached snapshot
// of the registry for the same page: a second read would let the coverage
// verdict and the rendered session name come from two different instants.
type WorkerCoverage interface {
	// Uncovered returns the members of sessionIDs that no live manager covers.
	// A session absent from the result is covered, or its coverage could not
	// be read — both render hidden, never on the board by default.
	Uncovered(ctx context.Context, registry map[string]string, sessionIDs []string) map[string]bool
}

// workerCoverageWindow is how long one derived coverage snapshot — the subject
// index, the live manager set, the Fleet Manager id and the per-session
// verdicts — is reused before it is rebuilt from the registry and the liveness
// checker.
//
// ⚠️ Every board render called `Uncovered`, and every call rebuilt the subject
// index (two maps over every goal and topic title, NFKC-normalised), walked
// the whole registry calling the liveness checker, and resolved every page
// session's name again — several times a second, because a store write wakes
// every stream. Measured 2026-12-24 on v0.180.7 (400 s profile, pid 87100):
// `workerCoverage.Uncovered` 2.03 s = 0.51% of one core — `SubjectTitles`
// 0.34 s, `newSubjectIndex` 0.27 s, `liveManagerSubjects` 0.65 s,
// `workerUncovered` 0.64 s, `liveFleetManagerSessionID` 0.10 s.
//
// ⚠️ 2 s matches `provenanceCacheWindow` and the liveness checker's own
// `sessionRegistryCacheWindow`: the registry snapshot the resolver passes in is
// itself at most 2 s old, so this window adds no staleness class the path does
// not already accept, and a session whose manager exits still reads uncovered
// within one window.
const workerCoverageWindow = libtime.Duration(2 * time.Second)

// NewWorkerCoverage returns a WorkerCoverage over the vault's task index, the
// store's liveness checker, and the clock its snapshot window is measured
// against. The clock is injected like every other window in this package.
func NewWorkerCoverage(
	tasks TaskIndex,
	liveness SessionLivenessChecker,
	now libtime.CurrentDateTimeGetter,
) WorkerCoverage {
	return &workerCoverage{tasks: tasks, liveness: liveness, now: now}
}

type workerCoverage struct {
	tasks    TaskIndex
	liveness SessionLivenessChecker
	now      libtime.CurrentDateTimeGetter

	// mu guards the snapshot and verdicts below. It is never held across the
	// snapshot BUILD: SubjectTitles can trigger a vault-api refresh and the
	// liveness checker reads the registry, so holding the lock there would
	// block every other render's cachedVerdict and storeVerdict behind it.
	mu sync.Mutex
	// gen identifies the current snapshot; a verdict computed from an older
	// snapshot is not stored into a newer snapshot's verdicts map.
	gen uint64
	// cachedAt is the clock reading at which the snapshot was built.
	cachedAt libtime.DateTime
	// index is the subject index built from the task index's titles.
	index subjectIndex
	// managers is the lowered subject title of every live manager, keyed by
	// session id.
	managers map[string]string
	// fleetID is the live Fleet Manager's session id, or "".
	fleetID string
	// verdicts is each session's uncovered verdict computed against the current
	// snapshot. Cleared on every rebuild, so it stays bounded by the sessions
	// seen in one window.
	verdicts map[string]bool
}

// coverageSnapshot is the snapshot a caller computes its verdicts against.
type coverageSnapshot struct {
	// gen identifies the cached snapshot this call is reading. cacheable is
	// false for a snapshot built under a cancelled context: it is served to
	// this caller only and must neither be stored nor have verdicts recorded
	// against it.
	gen       uint64
	cacheable bool
	index     subjectIndex
	managers  map[string]string
	fleetID   string
}

// cachedSnapshotLocked returns the cached snapshot when one is held and its age
// is inside [0, workerCoverageWindow). A negative age (the clock moved
// backwards) is treated as lapsed, so a clock step cannot pin a snapshot.
func (c *workerCoverage) cachedSnapshotLocked() (coverageSnapshot, bool) {
	if c.cachedAt.IsZero() {
		return coverageSnapshot{}, false
	}
	age := c.now.Now().Sub(c.cachedAt)
	if age < 0 || age >= workerCoverageWindow {
		return coverageSnapshot{}, false
	}
	return coverageSnapshot{
		gen:       c.gen,
		cacheable: true,
		index:     c.index,
		managers:  c.managers,
		fleetID:   c.fleetID,
	}, true
}

// snapshot returns the coverage snapshot for this call, rebuilding it when the
// window has lapsed. The build runs OUTSIDE the lock — SubjectTitles can
// trigger a vault-api refresh and the liveness checker reads the registry — and
// a build whose context was cancelled is returned to this caller only, never
// cached: the liveness walks stop at ctx.Done and return a partial manager set
// that would otherwise mark covered workers uncovered for a whole window.
func (c *workerCoverage) snapshot(
	ctx context.Context,
	registry map[string]string,
) coverageSnapshot {
	c.mu.Lock()
	if cached, ok := c.cachedSnapshotLocked(); ok {
		c.mu.Unlock()
		return cached
	}
	c.mu.Unlock()

	index := newSubjectIndex(c.tasks.SubjectTitles())
	managers := liveManagerSubjects(ctx, registry, index, c.liveness.IsLive)
	fleetID := liveFleetManagerSessionID(ctx, registry, c.liveness.IsLive)

	c.mu.Lock()
	defer c.mu.Unlock()
	// Another caller may have rebuilt while this one built; keep the cached one.
	if cached, ok := c.cachedSnapshotLocked(); ok {
		return cached
	}
	if ctx.Err() != nil {
		return coverageSnapshot{
			index:    index,
			managers: managers,
			fleetID:  fleetID,
		}
	}
	c.gen++
	c.index = index
	c.managers = managers
	c.fleetID = fleetID
	c.verdicts = map[string]bool{}
	c.cachedAt = c.now.Now()
	return coverageSnapshot{
		gen:       c.gen,
		cacheable: true,
		index:     c.index,
		managers:  c.managers,
		fleetID:   c.fleetID,
	}
}

// cachedVerdict returns the cached verdict for sessionID against snapshot gen.
// ok is false when the snapshot is not cacheable, has been rebuilt since, or
// the session is new.
func (c *workerCoverage) cachedVerdict(
	sessionID string,
	snapshot coverageSnapshot,
) (bool, bool) {
	if !snapshot.cacheable {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != snapshot.gen {
		return false, false
	}
	verdict, ok := c.verdicts[sessionID]
	return verdict, ok
}

// storeVerdict records a verdict against snapshot gen, unless the snapshot is
// not cacheable or has been rebuilt in the meantime.
func (c *workerCoverage) storeVerdict(
	sessionID string,
	snapshot coverageSnapshot,
	verdict bool,
) {
	if !snapshot.cacheable {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != snapshot.gen {
		return
	}
	c.verdicts[sessionID] = verdict
}

// Uncovered returns the members of sessionIDs that no live manager covers.
func (c *workerCoverage) Uncovered(
	ctx context.Context,
	registry map[string]string,
	sessionIDs []string,
) map[string]bool {
	uncovered := map[string]bool{}
	if c == nil || c.tasks == nil || c.liveness == nil || len(sessionIDs) == 0 {
		return uncovered
	}
	snapshot := c.snapshot(ctx, registry)
	for _, sessionID := range sessionIDs {
		verdict, ok := c.cachedVerdict(sessionID, snapshot)
		if !ok {
			task, hasTask := c.tasks.Lookup(sessionID)
			verdict = workerUncovered(
				sessionID,
				task,
				hasTask,
				registry,
				snapshot.index,
				snapshot.managers,
				snapshot.fleetID,
			)
			c.storeVerdict(sessionID, snapshot, verdict)
		}
		if verdict {
			uncovered[sessionID] = true
		}
	}
	return uncovered
}

// fleetManagerName mirrors `ROOT_NAME` in `fleet-board.py`: the registry name of
// the session that is the fleet's root manager — the fallback owner of any
// subject with no live ancestor (`docs/fleet-surface.md` § Which manager owns a
// subject, tier 4).
const fleetManagerName = "Fleet Manager"

// liveFleetManagerSessionID returns the session id of the live Fleet Manager,
// or "" when the registry holds none.
//
// ⚠️ A name match alone is not enough. The registry map is a snapshot the caller
// passes in, so the entry is re-checked through the liveness checker — reading a
// stale entry as a live fallback would cover a card nothing can relay.
func liveFleetManagerSessionID(
	ctx context.Context,
	registry map[string]string,
	isLive func(ctx context.Context, sessionID string) bool,
) string {
	for sessionID, name := range registry {
		// ⚠️ Checked per entry, like liveManagerSubjects: isLive may stat the
		// registry, and this runs once per page across every registered session.
		select {
		case <-ctx.Done():
			return ""
		default:
		}
		if strings.TrimSpace(name) != fleetManagerName {
			continue
		}
		if isLive(ctx, sessionID) {
			return sessionID
		}
	}
	return ""
}

// workerCoverageTruncationMinPrefix is the length below which a registry name
// is not accepted as a truncation of a title.
//
// ⚠️ It mirrors `_TRUNCATION_MIN_PREFIX` in `fleet-board.py`, and the two must
// agree.
const workerCoverageTruncationMinPrefix = 20

// managerSuffix mirrors `_MANAGER_SUFFIX`: a manager session is named after its
// subject with ` Manager` appended, and the subject is what has to match.
var managerSuffix = regexp.MustCompile(`(?i)\s+manager$`)

// subjectIndex resolves a session name to the goal or topic it names.
type subjectIndex struct {
	// exact maps a lowered, trimmed title to itself.
	exact map[string]string
	// normalized maps normalizeSessionName(title) to the title.
	normalized map[string]string
}

// newSubjectIndex builds the index over every goal and topic title.
func newSubjectIndex(titles []string) subjectIndex {
	index := subjectIndex{
		exact:      make(map[string]string, len(titles)),
		normalized: make(map[string]string, len(titles)),
	}
	for _, title := range titles {
		index.exact[strings.ToLower(strings.TrimSpace(title))] = title
		index.normalized[normalizeSessionName(title)] = title
	}
	return index
}

// subject returns the title a session name names, or "" when it names none.
func (s subjectIndex) subject(name string) string {
	stripped := managerSuffix.ReplaceAllString(name, "")
	for _, candidate := range []string{name, stripped} {
		if title, ok := s.exact[strings.ToLower(strings.TrimSpace(candidate))]; ok {
			return title
		}
	}
	// ⚠️ Exactly ONE hit across both keys and both tables, so an ambiguous
	// prefix stays unresolved rather than becoming a confident guess.
	hits := map[string]struct{}{}
	for _, key := range []string{normalizeSessionName(name), normalizeSessionName(stripped)} {
		if title := s.prefixTitle(key); title != "" {
			hits[title] = struct{}{}
		}
	}
	if len(hits) != 1 {
		return ""
	}
	for title := range hits {
		return title
	}
	return ""
}

// prefixTitle mirrors `_prefix_title`: the single title key unambiguously
// prefixes, or "".
func (s subjectIndex) prefixTitle(key string) string {
	if len([]rune(key)) < workerCoverageTruncationMinPrefix {
		return ""
	}
	found := ""
	for normalized, title := range s.normalized {
		if !strings.HasPrefix(normalized, key) {
			continue
		}
		if found != "" {
			return ""
		}
		found = title
	}
	return found
}

// liveManagerSubjects returns the lowered subject title of every live session
// whose name resolves to a goal or topic, keyed by session id.
func liveManagerSubjects(
	ctx context.Context,
	registry map[string]string,
	index subjectIndex,
	isLive func(ctx context.Context, sessionID string) bool,
) map[string]string {
	subjects := map[string]string{}
	for sessionID, name := range registry {
		// ⚠️ Checked per entry: isLive may stat the registry, and this loop
		// runs once per page across every registered session.
		select {
		case <-ctx.Done():
			return subjects
		default:
		}
		title := index.subject(name)
		if title == "" || !isLive(ctx, sessionID) {
			continue
		}
		subjects[sessionID] = strings.ToLower(title)
	}
	return subjects
}

// workerUncovered reports whether sessionID's card has no live manager that
// could relay it.
//
// ⚠️ An empty registry answers false — covered — because the failure
// directions are not symmetric. Reading "I could not look" as "nobody covers
// anyone" would put every worker card on the board the moment the registry was
// unreadable, the same false alarm the liveness checker already refuses.
func workerUncovered(
	sessionID string,
	task Task,
	hasTask bool,
	registry map[string]string,
	index subjectIndex,
	managers map[string]string,
	fleetSessionID string,
) bool {
	if sessionID == "" || len(registry) == 0 {
		return false
	}
	if name, ok := registry[sessionID]; ok && index.subject(name) != "" {
		// A manager is parented to the root, never to a peer manager.
		return true
	}
	if name, ok := registry[sessionID]; ok && strings.TrimSpace(name) == fleetManagerName {
		// The Fleet Manager is the root; nothing sits above it to relay its own
		// card, so it stays uncovered. ⚠️ Checked by NAME, not by comparing to
		// the resolved fleet id: more than one live session can carry this name
		// (measured 2026-11-19 — two), and each is the root of its own tree.
		return true
	}
	if fleetSessionID != "" {
		// Tier 4: a live Fleet Manager is the fallback manager for any session
		// with no live ancestor, so it can relay this card — goal-less,
		// unbound, or with a task whose goals have no live manager.
		return false
	}
	if !hasTask || len(task.Goals) == 0 {
		return true
	}
	for candidate, subject := range managers {
		if candidate == sessionID {
			continue
		}
		for _, goal := range task.Goals {
			if strings.ToLower(goal) == subject {
				return false
			}
		}
	}
	return true
}

// normalizeSessionName mirrors `_norm_session_name`, step for step: NFKC,
// trim, drop the leading decoration (`⚙ ` is a registry marker no title
// carries), collapse whitespace, casefold.
//
// ⚠️ The one deviation is case folding: Go's ToLower differs from Python's
// casefold only outside ASCII, and the parity spec is what catches it.
func normalizeSessionName(text string) string {
	text = norm.NFKC.String(text)
	text = strings.TrimSpace(text)
	text = strings.TrimLeftFunc(text, isLeadingDecoration)
	text = strings.Join(strings.Fields(text), " ")
	return strings.ToLower(text)
}

// isLeadingDecoration mirrors Python's `[^\w(]`: it keeps letters, digits,
// `_` and `(`, so a name opening with `(` is stripped on neither side.
func isLeadingDecoration(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '('
}
