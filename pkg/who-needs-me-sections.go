// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"
)

// The section predicates below are a port of `scripts/who-needs-me.py`'s
// `rendered_panels` / `stuck` / `reapable` / `idle` / `board_missing` /
// `last-closers` logic, expressed as DATA. The Python script stays the reference
// implementation; this file serves the same six sections from the event logs,
// the session registry and the transcript tails the process already holds, so a
// caller need not spawn an interpreter per tick.
//
// ⚠️ Every section row is a typed record; no field carries a pre-rendered table
// row (the store charter).

const (
	// stuckDefaultMinutes is the script's `--stuck-min` default: a tool call
	// open longer than this is `Probably stuck`.
	stuckDefaultMinutes = 20
	// stallTranscriptSeconds is the script's STALL_TRANSCRIPT_SECONDS: a
	// transcript quiet for at least this long classifies `quiet`.
	stallTranscriptSeconds = 30 * 60
	// postedCloserTTL bounds a `posted.json` record's authority, matching the
	// script's default (24 h).
	postedCloserTTL = 24 * time.Hour
	// closerTurnWindowBytes is the tail the supersession read scans, matching
	// the script's 200 KB seek.
	closerTurnWindowBytes = 200 * 1024
	// liveWindow is the script's LIVE_WINDOW: a session whose transcript was
	// last written more than this long ago is `quiet` (when also absent from the
	// session registry and not store-vouched).
	liveWindow = 5 * time.Minute
)

// parkedVerb is the prefix that marks a clock-bound park, not an open gate.
const parkedVerb = "later (on "

// closeGatePrefix is the sanctioned `approve:` close-gate form.
const closeGatePrefix = "approve: /vault-cli:session-close"

// closeGateTarget is the substring a `pick` close gate must name first.
const closeGateTarget = "/vault-cli:session-close"

var (
	// pickFirstRE matches the first option of a `pick — 1. … · 2. …` menu.
	pickFirstRE = regexp.MustCompile(`^pick\s*[—–-]\s*1\.\s*(.*?)(?:\s*·\s*2\.|$)`)
	// paneRefRE matches a `pane <id>` reference inside a closer.
	paneRefRE = regexp.MustCompile(`(?i)\bpane\s*#?\s*(\d+)\b`)
	// taskLinkRE matches a closer's `📌 Task:` obsidian link.
	taskLinkRE = regexp.MustCompile(
		`📌 Task: \[[^\]]*\]\(obsidian://open\?vault=[^&]+&file=([^)]+)\)`,
	)
	// entityRE matches the HTML entities a closer pads itself with.
	entityRE = regexp.MustCompile(`(?i)&(?:nbsp|#160|#xa0);`)
	// destructiveRE lists the verbs a `nothing …` closer must not name.
	destructiveRE = regexp.MustCompile(
		`(?i)\b(push|merge|deploy|release|tag|apply|buca|kubectl|delete|trade|session-close|prod)`,
	)
)

// whoNeedsMeEvent is one folded attention record — an event-log `open` item, a
// legacy `.needs.json` snapshot, or a `.tool.json` marker.
type whoNeedsMeEvent struct {
	ItemID    string
	SessionID string
	Kind      string
	Detail    string
	TS        *float64
	Event     string
	Pane      string
	State     string
	// StoreVouched reports whether this record came from a healthy store read
	// (the script's `store_vouched`). The store resolves producer liveness
	// server-side, so a vouched record is exempt from the quiet-session drop
	// and, when its pane is empty, from the pane drop.
	StoreVouched bool
	// LegacySnapshot reports whether this record came from a `*.needs.json`
	// snapshot. The script's load("needs") appends those snapshots to the needs
	// population after needs_source, so a legacy snapshot stays a needs row even
	// when it is neither store-backed nor idle.
	LegacySnapshot bool
}

// whoNeedsMeEventLine is the on-disk line shape of every record type above.
type whoNeedsMeEventLine struct {
	Type      string   `json:"type"`
	ItemID    string   `json:"item_id"`
	SessionID string   `json:"session_id"`
	Kind      string   `json:"kind"`
	Detail    string   `json:"detail"`
	TS        *float64 `json:"ts"`
	Event     string   `json:"event"`
	Pane      string   `json:"pane"`
	State     string   `json:"state"`
	Tool      string   `json:"tool"`
	ToolName  string   `json:"tool_name"`
}

// whoNeedsMeSections is the six rendered sections, each a typed list.
type whoNeedsMeSections struct {
	RenderedPanels []WhoNeedsMeSectionRow
	Stuck          []WhoNeedsMeSectionRow
	Reapable       []WhoNeedsMeSectionRow
	IdleTurnEnded  []WhoNeedsMeSectionRow
	LastClosers    []WhoNeedsMeSectionRow
	BoardMissing   []WhoNeedsMeSectionRow
}

// buildSections computes the six sections from the host's event logs, registry
// and transcripts. storeNeeds is the STORE's own open items (store-vouched),
// folded into the population exactly as the script's `needs_source` does: a gate
// present only in the store has no event-log line, and dropping it would omit
// exactly the gates the store exists to hold. carded is the set of session ids
// the store returned this read. storeOK is false on the event-log fallback, where
// `board_missing` is not claimed (the script returns [] unless a store read
// succeeded). panesByID is the live pane listing; nil means the listing could not
// be read (the script's `pmap is None`) and drops nothing on the pane clause.
// sessionPanes maps a registered session id to its resolved pane, filling an
// empty recorded pane before the liveness filter (the script's
// `resolve_missing_panes`).
func (r *whoNeedsMeReader) buildSections(
	ctx context.Context,
	now time.Time,
	storeNeeds []whoNeedsMeEvent,
	carded map[string]struct{},
	storeOK bool,
	liveSessions map[string]struct{},
	livenessKnown bool,
	panesByID map[int]Pane,
	sessionPanes map[string]string,
) whoNeedsMeSections {
	// The window narrows the EVENT-LOG population only: the store's own open
	// items are live cards, not history, so a store-only gate is never aged out.
	raw := r.loadNeeds(ctx, now, liveSessions, livenessKnown)
	windowed := r.recentNeeds(raw, now, liveSessions, livenessKnown)
	storeNeeds = r.resolveStoreLogFields(storeNeeds, windowed, now)
	needs := mergeNeeds(windowed, storeNeeds)
	if storeOK {
		needs = selectStoreSourceNeeds(needs)
	}
	// The script's liveness filter: resolve a missing pane first, then drop a
	// row whose pane is not in the live pane map (unless empty and store-vouched)
	// or whose session is quiet. The quiet set is computed from the needs
	// population before any row is dropped.
	needs = resolveMissingPanes(needs, sessionPanes)
	vouched := vouchedSessionIDs(needs)
	quiet := r.quietSessionIDs(needs, liveSessions, livenessKnown, vouched, now)
	needs = filterLiveEvents(needs, panesByID, quiet)
	enriched := r.enrichAll(ctx, needs, now)
	openPanes := openPaneSet(enriched)
	// Board-missing rows come from the event log, not the needs population: an
	// event-only gate the store did not card is a missing board card, never a
	// last-closers or needs row (the script's board_missing_gates reads
	// STORE_EVENTS, not needs).
	var boardMissingRows []WhoNeedsMeSectionRow
	if storeOK {
		bmPopulation := filterLiveEvents(
			resolveMissingPanes(windowed, sessionPanes), panesByID, quiet,
		)
		boardMissingRows = collectBoardMissing(
			r.enrichAll(ctx, bmPopulation, now), openPanes, carded, storeOK, now,
		)
	} else {
		boardMissingRows = collectBoardMissing(nil, openPanes, carded, storeOK, now)
	}
	rawTools := r.loadTools(ctx, now)
	toolQuiet := r.quietToolSessions(
		rawTools, quiet, liveSessions, livenessKnown, vouched, now,
	)
	tools := filterLiveEvents(rawTools, panesByID, toolQuiet)
	sections := whoNeedsMeSections{
		IdleTurnEnded:  collectIdle(enriched, now),
		Reapable:       collectReapable(enriched, now),
		RenderedPanels: collectRenderedPanels(enriched, openPanes, now),
		BoardMissing:   boardMissingRows,
		LastClosers: append(
			collectLastClosers(enriched, now),
			r.paneFreeCloserRows(liveSessions, enriched, sessionPanes, now)...,
		),
		Stuck: collectStuck(tools, now),
	}
	sortSections(&sections)
	logSectionCounts(sections)
	return sections
}

// selectStoreSourceNeeds mirrors the script's needs_source with a healthy store:
// the section population holds the operator-targeted store items plus the idle
// event-log records the store never carries. Event-only permission/question
// records are not needs rows — the script reports them only in board_missing.
func selectStoreSourceNeeds(needs []whoNeedsMeEvent) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0, len(needs))
	for _, ev := range needs {
		if ev.StoreVouched || ev.Kind == "idle" || ev.LegacySnapshot {
			out = append(out, ev)
		}
	}
	return out
}

// resolveStoreLogFields fills a store item's event-time fields from its session's
// event log when the log record fell outside the recent window: the window
// narrows the section population, not the fields a store-backed row inherits
// from the open record (the script's normalize_store_item joins the event
// regardless of file age). A record already in the windowed population is left
// to mergeNeeds, which merges the same fields.
func (r *whoNeedsMeReader) resolveStoreLogFields(
	storeNeeds []whoNeedsMeEvent,
	windowed []whoNeedsMeEvent,
	now time.Time,
) []whoNeedsMeEvent {
	if len(storeNeeds) == 0 {
		return storeNeeds
	}
	covered := make(map[string]struct{}, len(windowed))
	for _, ev := range windowed {
		covered[ev.ItemID] = struct{}{}
	}
	for i := range storeNeeds {
		if _, ok := covered[storeNeeds[i].ItemID]; ok {
			continue
		}
		sid := storeNeeds[i].SessionID
		if sid == "" || r.stateDir == "" {
			continue
		}
		path := filepath.Join(r.stateDir, sid+".events.jsonl")
		for _, ev := range r.caches.cachedFileEvents(path, now, foldEventLogFile) {
			if ev.ItemID == storeNeeds[i].ItemID {
				storeNeeds[i].Event = ev.Event
				storeNeeds[i].Pane = ev.Pane
				break
			}
		}
	}
	return storeNeeds
}

// resolveMissingPanes fills an empty recorded pane from the session registry's
// resolved pane, mirroring the script's `resolve_missing_panes`: a recorded pane
// always wins, and only a session registered with a live pane title gets one.
func resolveMissingPanes(
	records []whoNeedsMeEvent,
	sessionPanes map[string]string,
) []whoNeedsMeEvent {
	if len(sessionPanes) == 0 {
		return records
	}
	for i := range records {
		if records[i].Pane != "" {
			continue
		}
		if pane := sessionPanes[records[i].SessionID]; pane != "" {
			records[i].Pane = pane
		}
	}
	return records
}

// quietSessionIDs mirrors the script's `quiet_session_ids(records, live_ids)`: a
// session is quiet when it is not in the registry, not store-vouched, and its
// transcript was last written more than `liveWindow` ago (or is absent). An
// unreadable registry (`livenessKnown` false, the script's `live_ids is None`)
// proves nothing dead, so no session is quiet.
func (r *whoNeedsMeReader) quietSessionIDs(
	needs []whoNeedsMeEvent,
	liveSessions map[string]struct{},
	livenessKnown bool,
	vouched map[string]struct{},
	now time.Time,
) map[string]struct{} {
	quiet := map[string]struct{}{}
	if !livenessKnown {
		return quiet
	}
	paths := r.transcripts.Paths()
	stale := map[string]bool{}
	for _, ev := range needs {
		sid := ev.SessionID
		if sid == "" {
			continue
		}
		if _, live := liveSessions[sid]; live {
			continue
		}
		if _, ok := vouched[sid]; ok {
			continue
		}
		verdict, seen := stale[sid]
		if !seen {
			verdict = transcriptStale(paths[sid], now)
			stale[sid] = verdict
		}
		if verdict {
			quiet[sid] = struct{}{}
		}
	}
	return quiet
}

// transcriptStale reports whether a session's transcript is older than the
// script's LIVE_WINDOW. An absent path or a failed stat reads stale — the
// script's `inf`: nothing has been written for a session with no transcript.
func transcriptStale(path string, now time.Time) bool {
	if path == "" {
		return true
	}
	info, err := os.Stat(path)
	if err != nil {
		return true
	}
	return now.Sub(info.ModTime()) > liveWindow
}

// quietToolSessions extends the quiet set for tool markers. The script computes
// quiet from the needs records, which hold a session's idle event-log records
// (the store's own rows are vouched and never quiet). A tool session whose
// event-log file fell outside the recent window is still absent from the
// registry and stale, and its idle record still puts it in quiet — so check the
// session's own idle record before deciding the marker is live. A store-vouched
// session is never quiet (the script's vouched exemption), so it is skipped.
func (r *whoNeedsMeReader) quietToolSessions(
	tools []whoNeedsMeEvent,
	quiet map[string]struct{},
	liveSessions map[string]struct{},
	livenessKnown bool,
	vouched map[string]struct{},
	now time.Time,
) map[string]struct{} {
	if !livenessKnown {
		return quiet
	}
	paths := r.transcripts.Paths()
	for _, tool := range tools {
		sid := tool.SessionID
		if sid == "" {
			continue
		}
		if _, ok := quiet[sid]; ok {
			continue
		}
		if _, live := liveSessions[sid]; live {
			continue
		}
		if _, isVouched := vouched[sid]; isVouched {
			continue
		}
		if !transcriptStale(paths[sid], now) {
			continue
		}
		if r.sessionHasIdleRecord(sid, now) {
			quiet[sid] = struct{}{}
		}
	}
	return quiet
}

// vouchedSessionIDs is the session-id set of store-backed records — the
// script's `vouched` set, whose sessions the quiet check never drops.
func vouchedSessionIDs(needs []whoNeedsMeEvent) map[string]struct{} {
	vouched := map[string]struct{}{}
	for _, ev := range needs {
		if ev.StoreVouched && ev.SessionID != "" {
			vouched[ev.SessionID] = struct{}{}
		}
	}
	return vouched
}

// sessionHasIdleRecord reports whether the session's event log holds an idle
// record — the population the script's quiet set is computed over for a
// non-store session.
func (r *whoNeedsMeReader) sessionHasIdleRecord(sessionID string, now time.Time) bool {
	if r.stateDir == "" {
		return false
	}
	path := filepath.Join(r.stateDir, sessionID+".events.jsonl")
	for _, ev := range r.caches.cachedFileEvents(path, now, foldEventLogFile) {
		if ev.Kind == "idle" {
			return true
		}
	}
	return false
}

// isLive mirrors the script's `is_live(rec, pmap, quiet)`. It returns true when
// the row is KEPT: its pane is in the live pane map, or its pane is empty and
// the row is store-vouched; and its session is not quiet. A nil pane map is an
// unreadable listing (the script's `pmap is None`) and drops nothing.
func isLive(ev whoNeedsMeEvent, panesByID map[int]Pane, quiet map[string]struct{}) bool {
	if panesByID != nil && !paneIsLive(ev.Pane, panesByID) {
		if ev.Pane != "" || !ev.StoreVouched {
			return false
		}
	}
	if ev.SessionID != "" {
		if _, ok := quiet[ev.SessionID]; ok {
			return false
		}
	}
	return true
}

// paneIsLive reports whether a recorded pane id is present in the live listing.
func paneIsLive(pane string, panesByID map[int]Pane) bool {
	if pane == "" {
		return false
	}
	paneID, err := strconv.Atoi(pane)
	if err != nil {
		return false
	}
	_, ok := panesByID[paneID]
	return ok
}

// filterLiveEvents keeps only the rows `isLive` accepts. Polarity: the predicate
// returns true for a row that is KEPT, so the returned slice is the live subset.
func filterLiveEvents(
	events []whoNeedsMeEvent,
	panesByID map[int]Pane,
	quiet map[string]struct{},
) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0, len(events))
	for _, ev := range events {
		if isLive(ev, panesByID, quiet) {
			out = append(out, ev)
		}
	}
	return out
}

// enrichAll joins every record to its transcript tail and registry status. One
// tail read per SESSION, not per record: several records share a session, and
// GateEvidence is the process's largest allocator.
func (r *whoNeedsMeReader) enrichAll(
	ctx context.Context,
	needs []whoNeedsMeEvent,
	now time.Time,
) []enrichedNeed {
	statuses, _ := readSessionStatuses(ctx, r.sessionsDir)
	paths := r.transcripts.Paths()
	evidence := map[string]TranscriptGateEvidence{}
	evFor := func(sessionID string) TranscriptGateEvidence {
		if cached, ok := evidence[sessionID]; ok {
			return cached
		}
		var ev TranscriptGateEvidence
		if path := paths[sessionID]; path != "" && ctx.Err() == nil {
			ev = r.transcripts.GateEvidence(path)
			// ⚠️ The feed reads only the derived text fields; keeping the 256 KiB
			// tail bytes in this per-session map held one transcript window per
			// session for the whole build (measured 2026-12-23: ~58 MB per build,
			// ~340 MB across the builds in flight). Clear it so the slice is
			// garbage as soon as GateEvidence returns.
			ev.CloserTail = nil
		}
		evidence[sessionID] = ev
		return ev
	}
	enriched := make([]enrichedNeed, 0, len(needs))
	for _, ev := range needs {
		if ctx.Err() != nil {
			// A build that hit its timeout stops instead of reading the remaining
			// transcripts past the bound.
			return enriched
		}
		enriched = append(
			enriched,
			r.enrichNeed(ctx, ev, evFor(ev.SessionID), statuses, paths, now),
		)
	}
	return enriched
}

// recentNeeds narrows the folded event-log population to the open/recent
// window: a record is kept when its session is a member of the session
// registry (live, whatever its pane resolution) or its timestamp is within
// whoNeedsMeRecentWindow of now. A record with no timestamp is kept — an absent
// clock is not proof the record is old.
//
// ⚠️ When the session-registry read failed (livenessKnown false) the window is
// NOT applied: a failed read makes no claim about which sessions are live, and
// dropping an old record whose session is live would hide a real gate.
func (r *whoNeedsMeReader) recentNeeds(
	needs []whoNeedsMeEvent,
	now time.Time,
	liveSessions map[string]struct{},
	livenessKnown bool,
) []whoNeedsMeEvent {
	if !livenessKnown {
		return needs
	}
	out := make([]whoNeedsMeEvent, 0, len(needs))
	for _, ev := range needs {
		if ev.SessionID != "" {
			if _, live := liveSessions[ev.SessionID]; live {
				out = append(out, ev)
				continue
			}
		}
		if ev.TS == nil || now.Sub(time.Unix(int64(*ev.TS), 0)) <= whoNeedsMeRecentWindow {
			out = append(out, ev)
		}
	}
	return out
}

// eventLogInWindow reports whether an event-log file can hold a record inside
// the open/recent window: its session is live (when liveness is known) or the
// file was modified within whoNeedsMeRecentWindow of now. Records are appended
// when they happen, so a file untouched since the window cannot hold a newer
// record. modTime is the cached directory scan's mtime (at most
// whoNeedsMeDirCacheTTL stale for an in-place modification), which avoids one
// os.Stat per event log per request. When liveness is unknown (registry read
// failed) every file is folded — the window is not applied on that path.
func eventLogInWindow(
	path string,
	modTime time.Time,
	now time.Time,
	liveSessions map[string]struct{},
	livenessKnown bool,
) bool {
	if !livenessKnown {
		return true
	}
	base := strings.TrimSuffix(filepath.Base(path), ".events.jsonl")
	if base != "" {
		if _, live := liveSessions[base]; live {
			return true
		}
	}
	return now.Sub(modTime) <= whoNeedsMeRecentWindow
}

// openPaneSet is the pane set that carries a real gate, computed WITHOUT the
// peer-dedup so a restating pane is dropped only when the pane it names is itself
// a gate. This mirrors the script's own two-pass ordering: pass one evaluates
// every record against an EMPTY peer set, never against the set built so far, so
// the answer cannot depend on the order the records happen to arrive in.
func openPaneSet(enriched []enrichedNeed) map[string]struct{} {
	openPanes := map[string]struct{}{}
	// A peer set that stays empty for the whole pass: the script's pass one calls
	// is_open_gate with its default frozenset(), so no record is suppressed by a
	// peer while the pane set is being built.
	noPeers := map[string]struct{}{}
	for _, e := range enriched {
		if e.isOpenGate(noPeers, false) {
			openPanes[e.ev.Pane] = struct{}{}
		}
	}
	return openPanes
}

// collectIdle is the `Idle, turn ended` section.
func collectIdle(enriched []enrichedNeed, now time.Time) []WhoNeedsMeSectionRow {
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, e := range enriched {
		if e.ev.Kind == "idle" && !e.answered() {
			out = append(out, e.row(now, ""))
		}
	}
	return out
}

// collectReapable is the `Reapable` section: close gates on finished tasks.
func collectReapable(enriched []enrichedNeed, now time.Time) []WhoNeedsMeSectionRow {
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, e := range enriched {
		if !e.answered() && e.isReapable() {
			out = append(out, e.row(now, ""))
		}
	}
	return out
}

// collectRenderedPanels is the `Rendered panels` section.
func collectRenderedPanels(
	enriched []enrichedNeed,
	openPanes map[string]struct{},
	now time.Time,
) []WhoNeedsMeSectionRow {
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, e := range enriched {
		if e.isRenderedPanel() && !e.answered() && !e.superseded && e.isOpenGate(openPanes, true) {
			out = append(out, e.row(now, ""))
		}
	}
	return out
}

// collectBoardMissing is the `Board card missing` section. It is empty unless the
// store read succeeded (the script's `board_missing_gates` returns [] otherwise).
func collectBoardMissing(
	enriched []enrichedNeed,
	openPanes map[string]struct{},
	carded map[string]struct{},
	storeOK bool,
	now time.Time,
) []WhoNeedsMeSectionRow {
	if !storeOK {
		// An empty slice, never nil: the feed field must serialize as `[]` on the
		// store-down fallback, not as JSON null. The script's board_missing_gates
		// returns [] here for the same reason, and a null field is not "present
		// but empty" to a consumer.
		return make([]WhoNeedsMeSectionRow, 0)
	}
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, e := range enriched {
		if !e.answered() && !e.superseded && e.isOpenGate(openPanes, false) &&
			!e.cardedIn(carded) {
			out = append(out, e.row(now, ""))
		}
	}
	return out
}

// collectLastClosers is the `Last closers` section: one row per session, newest
// wins — the digest's CLOSERS source.
func collectLastClosers(
	enriched []enrichedNeed,
	now time.Time,
) []WhoNeedsMeSectionRow {
	bySession := map[string]enrichedNeed{}
	for _, e := range enriched {
		if e.answered() || e.ev.SessionID == "" {
			continue
		}
		if prior, ok := bySession[e.ev.SessionID]; !ok || e.tsSeconds() > prior.tsSeconds() {
			bySession[e.ev.SessionID] = e
		}
	}
	out := make([]WhoNeedsMeSectionRow, 0, len(bySession))
	for _, e := range bySession {
		out = append(out, e.row(now, e.closerClass()))
	}
	return out
}

// paneFreeCloserRows adds a Last-closers row for every live registry session the
// needs population does not cover — the script's
// pane_free_closer_rows(liveness_rows(), _by_session, ...): a live session that
// never raised a gate has no store record and no event-log row, so its closer is
// read from the transcript tail and the row needs no pane.
func (r *whoNeedsMeReader) paneFreeCloserRows(
	liveSessions map[string]struct{},
	enriched []enrichedNeed,
	sessionPanes map[string]string,
	now time.Time,
) []WhoNeedsMeSectionRow {
	covered := make([]string, 0, len(enriched))
	for _, e := range enriched {
		if e.answered() || e.ev.SessionID == "" {
			continue
		}
		covered = append(covered, e.ev.SessionID)
	}
	paths := r.transcripts.Paths()
	sessionIDs := make([]string, 0, len(liveSessions))
	for sid := range liveSessions {
		sessionIDs = append(sessionIDs, sid)
	}
	sort.Strings(sessionIDs)
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, sid := range sessionIDs {
		if sessionCovered(sid, covered) {
			continue
		}
		path := paths[sid]
		if path == "" {
			continue
		}
		evidence := r.transcripts.GateEvidence(path)
		created := now
		if evidence.ModifiedAtKnown {
			created = evidence.ModifiedAt
		}
		ts := float64(created.Unix())
		ev := whoNeedsMeEvent{
			SessionID: sid,
			Kind:      "idle",
			TS:        &ts,
			Event:     "LastCloser",
			Pane:      sessionPanes[sid],
			State:     "open",
		}
		closer := closerFromAssistantText(evidence.LastAssistantText)
		e := enrichedNeed{ev: ev, closer: closer, liveCloser: closer}
		out = append(out, e.row(now, e.closerClass()))
	}
	return out
}

// sessionCovered reports whether the session is already in the last-closers
// population, matching both directions so an 8-char prefix and the full id do
// not render one session twice.
func sessionCovered(sid string, covered []string) bool {
	for _, c := range covered {
		if sid == c || strings.HasPrefix(sid, c) || strings.HasPrefix(c, sid) {
			return true
		}
	}
	return false
}

// collectStuck is the `Probably stuck > Nm` section: tool calls open past the
// threshold.
func collectStuck(tools []whoNeedsMeEvent, now time.Time) []WhoNeedsMeSectionRow {
	stuckAfter := time.Duration(stuckDefaultMinutes) * time.Minute
	out := make([]WhoNeedsMeSectionRow, 0)
	for _, tool := range tools {
		if now.Sub(tool.createdAt(now)) > stuckAfter {
			out = append(out, tool.toRow(now, "", ""))
		}
	}
	return out
}

// sortSections orders every section oldest-first, the script's ordering.
func sortSections(sections *whoNeedsMeSections) {
	sortSectionRows(sections.RenderedPanels)
	sortSectionRows(sections.Reapable)
	sortSectionRows(sections.IdleTurnEnded)
	sortSectionRows(sections.LastClosers)
	sortSectionRows(sections.Stuck)
	sortSectionRows(sections.BoardMissing)
}

// mergeNeeds folds the store's own items into the event-log population, the way
// the script's `needs_source` does. The event log wins for a record it carries
// (it has the `event` and `pane` fields the store item lacks); a store item whose
// dedup key no event-log record covers is appended, so a store-only gate still
// reaches `rendered_panels` / `reapable` / `last_closers`. Every record the store
// read backs is marked store-vouched — both the appended store items and the log
// records their dedup key covers — because the script marks the store-backed
// record `store_vouched` and the liveness filter reads that flag.
func mergeNeeds(fromLog []whoNeedsMeEvent, storeNeeds []whoNeedsMeEvent) []whoNeedsMeEvent {
	if len(storeNeeds) == 0 {
		return fromLog
	}
	byID := make(map[string]int, len(fromLog))
	for i := range fromLog {
		byID[fromLog[i].ItemID] = i
	}
	appended := make(map[string]struct{}, len(storeNeeds))
	for _, store := range storeNeeds {
		store.StoreVouched = true
		if i, ok := byID[store.ItemID]; ok {
			// The store's own state/kind/detail win; the event log's open record
			// supplies the event-time fields the store item lacks (event, pane),
			// exactly as the script's normalize_store_item merges them — including
			// when a close line followed the open line (the store item stays open
			// while the log record reads answered).
			merged := store
			merged.Event = fromLog[i].Event
			merged.Pane = fromLog[i].Pane
			fromLog[i] = merged
			continue
		}
		if _, ok := appended[store.ItemID]; ok {
			continue
		}
		appended[store.ItemID] = struct{}{}
		fromLog = append(fromLog, store)
	}
	return fromLog
}

// storeNeeds projects the store's open items into section records, keyed by the
// event log's join id (`DedupKey`) so mergeNeeds dedups them against the log.
// An item targeted at a manager tier (`goal:` / `topic:` / `fleet`) is not the
// operator's row: the script's `operator_targeted` drops it from the section
// population, so the operator board never renders a card addressed elsewhere.
// An empty target reads as operator (the fail-open default).
func storeNeeds(items Items, provenances Provenances) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0, len(items))
	for _, item := range items {
		if target := item.Target; target != "" && target != OperatorTarget {
			continue
		}
		kind, ok := kindFromMechanism(item.AnswerMechanism)
		if !ok {
			continue
		}
		joinID := string(item.DedupKey)
		if joinID == "" {
			joinID = string(item.ItemID)
		}
		ts := float64(item.CreatedAt.Time().Unix())
		pane := ""
		if provenance, ok := provenances[item.ItemID]; ok {
			pane = provenance.Pane
		}
		out = append(out, whoNeedsMeEvent{
			ItemID:       joinID,
			SessionID:    storeItemSessionID(item),
			Kind:         kind,
			Detail:       string(item.Payload),
			TS:           &ts,
			Pane:         pane,
			State:        "open",
			StoreVouched: true,
		})
	}
	return out
}

// producerSessionID is the session a store item is keyed on in the section
// population, mirroring the script's normalize_store_item: the item's
// ProducerID (the `session:` marker stripped when a producer put it in the
// wrong field), NOT the LivenessRef's target session. The two differ for a
// forwarder item whose producer is a session-less label — the script keys the
// row on the producer, so the section counts group the same way.
func storeItemSessionID(item Item) string {
	return strings.TrimPrefix(string(item.ProducerID), sessionProducerPrefix)
}

// sortSectionRows orders a section oldest-first, the script's ordering.
func sortSectionRows(rows []WhoNeedsMeSectionRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt < rows[j].CreatedAt
		}
		return rows[i].ItemID < rows[j].ItemID
	})
}

// enrichedNeed is one event record joined to its transcript facts.
type enrichedNeed struct {
	ev         whoNeedsMeEvent
	closer     string // live closer from the transcript, "" when absent
	liveCloser string // live closer, falling back to the record's detail
	taskStatus string // anchored task's `status:` or ""
	superseded bool
}

// enrichNeed joins one event record to its transcript tail and registry status.
func (r *whoNeedsMeReader) enrichNeed(
	ctx context.Context,
	ev whoNeedsMeEvent,
	evidence TranscriptGateEvidence,
	statuses map[string]string,
	paths map[string]string,
	now time.Time,
) enrichedNeed {
	e := enrichedNeed{ev: ev}
	e.closer = closerFromAssistantText(evidence.LastAssistantText)
	e.liveCloser = e.closer
	if e.liveCloser == "" {
		e.liveCloser = ev.Detail
	}
	e.taskStatus = r.caches.taskStatusCached(ctx, evidence.LastAssistantText, now)
	e.superseded = statuses[ev.SessionID] == "busy" ||
		r.caches.turnAfterCloserCached(ev.SessionID, paths[ev.SessionID], now)
	// `reclassify_idle`: an idle record whose transcript holds a real ask is a
	// question, unless it merely echoes the closer this session already posted.
	if ev.Kind == "idle" {
		if e.closer != "" && !strings.HasPrefix(e.closer, "nothing") &&
			!isParkedVerb(e.closer) &&
			e.closer != r.caches.postedCloserCached(r.stateDir, ev.SessionID, now) {
			e.ev.Kind = "question"
			e.ev.Detail = e.closer
		}
	}
	return e
}

// answered reports whether the record's answering event already fired.
func (e enrichedNeed) answered() bool { return e.ev.State == "answered" }

// isRenderedPanel reports whether the `Stop` handler wrote this record.
func (e enrichedNeed) isRenderedPanel() bool { return e.ev.Event == "Stop" }

// isReapable reports whether this is a close gate whose anchored task is done.
func (e enrichedNeed) isReapable() bool {
	return isCloseGateCloser(e.liveCloser) && e.taskStatus == "completed"
}

// namesPeerGate reports whether this closer restates another pane's gate.
func (e enrichedNeed) namesPeerGate(openPanes map[string]struct{}) bool {
	if len(openPanes) == 0 {
		return false
	}
	mine := e.ev.Pane
	for _, m := range paneRefRE.FindAllStringSubmatch(e.ev.Detail, -1) {
		if m[1] == mine {
			continue
		}
		if _, ok := openPanes[m[1]]; ok {
			return true
		}
	}
	return false
}

// isOpenGate is the script's `is_open_gate`. includePanels separates a block
// from a soft signal.
func (e enrichedNeed) isOpenGate(openPanes map[string]struct{}, includePanels bool) bool {
	if e.answered() || (e.ev.Kind != "permission" && e.ev.Kind != "question") {
		return false
	}
	if isParkedVerb(e.ev.Detail) {
		return false
	}
	if e.isReapable() {
		return false
	}
	if e.namesPeerGate(openPanes) {
		return false
	}
	if e.isRenderedPanel() && !includePanels {
		return false
	}
	return true
}

// cardedIn reports whether this record's session was carded by the store.
func (e enrichedNeed) cardedIn(carded map[string]struct{}) bool {
	_, ok := carded[e.ev.SessionID]
	return ok
}

// closerClass is the script's `closer_class`: ask | routine | parked-wait | none.
func (e enrichedNeed) closerClass() string {
	if e.closer == "" {
		return "none"
	}
	if isParkedVerb(e.closer) {
		return "parked-wait"
	}
	if strings.HasPrefix(e.closer, "nothing") {
		if destructiveRE.MatchString(e.closer) {
			return "ask"
		}
		return "routine"
	}
	return "ask"
}

// tsSeconds is the record's epoch seconds, or 0 when it carried none.
func (e enrichedNeed) tsSeconds() float64 {
	if e.ev.TS == nil {
		return 0
	}
	return *e.ev.TS
}

// row projects one enriched record into a typed section row.
func (e enrichedNeed) row(now time.Time, class string) WhoNeedsMeSectionRow {
	return e.ev.toRow(now, e.liveCloser, class)
}

// createdAt is the record's wall-clock instant, or now when unparseable.
func (ev whoNeedsMeEvent) createdAt(now time.Time) time.Time {
	if ev.TS == nil {
		return now
	}
	return time.Unix(int64(*ev.TS), 0)
}

// toRow projects one event record into a typed section row.
func (ev whoNeedsMeEvent) toRow(now time.Time, closer string, class string) WhoNeedsMeSectionRow {
	created := ev.createdAt(now)
	age := int64(now.Sub(created).Seconds())
	if age < 0 {
		age = 0
	}
	return WhoNeedsMeSectionRow{
		ItemID:     ev.ItemID,
		SessionID:  ev.SessionID,
		Kind:       ev.Kind,
		Event:      ev.Event,
		Detail:     singleLine(ev.Detail),
		Pane:       ev.Pane,
		AgeSeconds: age,
		CreatedAt:  created.UTC().Format(whoNeedsMeTimeFormat),
		Closer:     singleLine(closer),
		Class:      class,
	}
}

// loadNeeds folds every session's event log and merges the legacy `.needs.json`
// snapshots the log does not already cover. The state-dir listing comes from
// the cached bulk directory scan rather than a per-request glob.
func (r *whoNeedsMeReader) loadNeeds(
	ctx context.Context,
	now time.Time,
	liveSessions map[string]struct{},
	livenessKnown bool,
) []whoNeedsMeEvent {
	out := make([]whoNeedsMeEvent, 0)
	covered := map[string]struct{}{}
	if r.stateDir == "" {
		return out
	}
	entries := r.caches.cachedDirEntries(ctx, r.stateDir, now)
	out = r.appendEventLogNeeds(ctx, now, entries, liveSessions, livenessKnown, out, covered)
	return r.appendLegacyNeeds(ctx, entries, covered, out)
}

// appendEventLogNeeds folds the in-window event logs into out and records each
// session they covered.
func (r *whoNeedsMeReader) appendEventLogNeeds(
	ctx context.Context,
	now time.Time,
	entries []dirScanEntry,
	liveSessions map[string]struct{},
	livenessKnown bool,
	out []whoNeedsMeEvent,
	covered map[string]struct{},
) []whoNeedsMeEvent {
	for _, entry := range entries {
		if ctx.Err() != nil {
			return out
		}
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".events.jsonl") {
			continue
		}
		path := filepath.Join(r.stateDir, entry.Name)
		if !eventLogInWindow(path, entry.ModTime, now, liveSessions, livenessKnown) {
			continue
		}
		for _, ev := range r.caches.cachedEventLogFold(path, now) {
			covered[ev.SessionID] = struct{}{}
			out = append(out, ev)
		}
	}
	return out
}

// appendLegacyNeeds adds the `.needs.json` snapshots the event logs did not
// cover.
func (r *whoNeedsMeReader) appendLegacyNeeds(
	ctx context.Context,
	entries []dirScanEntry,
	covered map[string]struct{},
	out []whoNeedsMeEvent,
) []whoNeedsMeEvent {
	for _, entry := range entries {
		if ctx.Err() != nil {
			return out
		}
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".needs.json") {
			continue
		}
		path := filepath.Join(r.stateDir, entry.Name)
		line, ok := readEventLine(path)
		if !ok || line.SessionID == "" {
			continue
		}
		if _, seen := covered[line.SessionID]; seen {
			continue
		}
		ev := eventFromLine(line)
		ev.LegacySnapshot = true
		out = append(out, ev)
	}
	return out
}

// loadTools reads the `<sid>.tool.json` in-flight markers the stuck section
// derives from. Each file is re-read only when its size or mtime changed.
func (r *whoNeedsMeReader) loadTools(ctx context.Context, now time.Time) []whoNeedsMeEvent {
	if r.stateDir == "" {
		return nil
	}
	out := make([]whoNeedsMeEvent, 0)
	for _, entry := range r.caches.cachedDirEntries(ctx, r.stateDir, now) {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".tool.json") {
			continue
		}
		path := filepath.Join(r.stateDir, entry.Name)
		out = append(out, r.caches.cachedFileEvents(path, now, foldToolFile)...)
	}
	return out
}

// foldToolFile reads one `<sid>.tool.json` in-flight marker into its event.
func foldToolFile(path string) []whoNeedsMeEvent {
	line, ok := readEventLine(path)
	if !ok || line.SessionID == "" {
		return nil
	}
	ev := eventFromLine(line)
	ev.Kind = "tool"
	if ev.Detail == "" {
		ev.Detail = line.ToolName
	}
	if ev.Detail == "" {
		ev.Detail = line.Tool
	}
	return []whoNeedsMeEvent{ev}
}

// foldEventLogFile folds one append-only event log keeping every `open` line
// (the script's load_events population). An idle record is answered by any
// close line (the script's load_events); a question/permission gate keeps the
// LAST record's state so an open after a close re-opens it. Keeping the answered
// records is load-bearing — a store item whose log line was closed still takes
// its event-time `event`/`pane` fields from the open record, which is what makes
// a store-backed Stop panel render.
func foldEventLogFile(path string) []whoNeedsMeEvent {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	opened := map[string]whoNeedsMeEventLine{}
	closed := map[string]struct{}{}
	order := make([]string, 0)
	applyEventLogBytes(opened, closed, &order, content)
	return eventsFromEventLogFold(opened, closed, order)
}

// eventFromLine maps one on-disk line onto the section record.
func eventFromLine(line whoNeedsMeEventLine) whoNeedsMeEvent {
	state := line.State
	if state == "" {
		state = "open"
	}
	return whoNeedsMeEvent{
		ItemID:    line.ItemID,
		SessionID: line.SessionID,
		Kind:      line.Kind,
		Detail:    line.Detail,
		TS:        line.TS,
		Event:     line.Event,
		Pane:      line.Pane,
		State:     state,
	}
}

// readEventLine parses a single-object JSON record (a snapshot).
func readEventLine(path string) (whoNeedsMeEventLine, bool) {
	content, err := os.ReadFile(path)
	if err != nil {
		return whoNeedsMeEventLine{}, false
	}
	var line whoNeedsMeEventLine
	if err := json.Unmarshal(content, &line); err != nil {
		return whoNeedsMeEventLine{}, false
	}
	return line, true
}

// normalizeCloser reduces a closer verb to a comparable form.
func normalizeCloserText(text string) string {
	text = entityRE.ReplaceAllString(text, " ")
	return strings.Join(strings.Fields(text), " ")
}

// isParkedVerb reports whether a closer names the event that resumes the work.
func isParkedVerb(detail string) bool {
	return strings.HasPrefix(normalizeCloserText(detail), parkedVerb)
}

// isCloseGateCloser reports whether a closer's decision is closing this session.
func isCloseGateCloser(text string) bool {
	text = normalizeCloserText(text)
	if text == "" || isParkedVerb(text) {
		return false
	}
	if strings.HasPrefix(text, closeGatePrefix) {
		return true
	}
	m := pickFirstRE.FindStringSubmatch(text)
	return len(m) == 2 && strings.Contains(m[1], closeGateTarget)
}

// closerFromAssistantText returns the last `👤 You:` closer line, normalized.
func closerFromAssistantText(text string) string {
	lines := make([]string, 0)
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	var last string
	for _, line := range lines {
		if strings.HasPrefix(line, "👤 You:") {
			if _, after, found := strings.Cut(line, ":"); found {
				last = after
			}
		}
	}
	if last != "" {
		return normalizeCloserText(last)
	}
	if resume := resumeCloser(lines); resume != "" {
		return resume
	}
	return panelCloser(lines)
}

// resumeCloser reads the post-compact resume block's `Open decision:` label —
// the block carries no `👤 You:` line by contract. An empty/none/nothing
// decision is returned in the `nothing …` form closerClass already understands.
func resumeCloser(lines []string) string {
	decision := ""
	found := false
	for _, line := range lines {
		if !strings.HasPrefix(line, "Open decision:") {
			continue
		}
		if _, after, ok := strings.Cut(line, ":"); ok {
			decision = normalizeCloserText(after)
			found = true
		}
	}
	if !found {
		return ""
	}
	switch strings.ToLower(decision) {
	case "", "none", "nothing", "n/a", "-":
		return "nothing — post-compact resume block"
	}
	return decision
}

// panelCloser reads a panel-shaped closer: a standalone `⏰ Ends:` line or a
// condensed `📌` line carrying a state token or `⏰ Ends:`.
func panelCloser(lines []string) string {
	found := ""
	for _, line := range lines {
		if strings.HasPrefix(line, "⏰ Ends:") {
			found = line
			continue
		}
		if strings.HasPrefix(line, "📌") &&
			(strings.Contains(line, "⏰ Ends:") || containsStateToken(line)) {
			found = line
		}
	}
	return normalizeCloserText(found)
}

// containsStateToken reports whether a panel line carries one of the five state
// icons.
func containsStateToken(line string) bool {
	for _, token := range []string{"🟢", "🟡", "🔴", "🔵", "⚪"} {
		if strings.Contains(line, token) {
			return true
		}
	}
	return false
}

// isFinite reports whether f is neither NaN nor an infinity.
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// readCloserTurnTail reads the transcript tail the supersession scan walks. An
// unreadable file reports false — the row is kept, never dropped.
func readCloserTurnTail(path string) ([]string, bool) {
	if path == "" {
		return nil, false
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	size := info.Size()
	start := size - closerTurnWindowBytes
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, 0); err != nil {
		return nil, false
	}
	buf := make([]byte, size-start)
	n, err := file.Read(buf)
	if err != nil && n == 0 {
		return nil, false
	}
	lines := strings.Split(string(buf[:n]), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:] // the first line of a mid-file read is partial
	}
	return lines, true
}

// scanCloserTurn reports whether a closer line was seen (found) and whether a
// user or tool turn landed after it (superseded).
func scanCloserTurn(lines []string) (bool, bool) {
	closerAt := -1
	superseded := false
	for i, raw := range lines {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// ⚠️ Only an assistant or user record can carry a closer or supersede
		// one; a tool_result, system or progress line is skipped before the JSON
		// decode. The window holds every record kind and the decode of the ones
		// that can never match was the bulk of this scan (0.06 s of a 30 s
		// profile on v0.180.5).
		if !strings.Contains(raw, `"assistant"`) && !strings.Contains(raw, `"user"`) {
			continue
		}
		var record transcriptTurnRecord
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			continue
		}
		closerAt, superseded = applyTurnRecord(i, record, closerAt, superseded)
	}
	return closerAt >= 0, superseded
}

// applyTurnRecord folds one transcript record into the (closerAt, superseded)
// state: a closer resets the reading; a later user or tool_use supersedes it.
func applyTurnRecord(
	index int,
	record transcriptTurnRecord,
	closerAt int,
	superseded bool,
) (int, bool) {
	switch record.Type {
	case "assistant":
		if transcriptHasCloserText(record) {
			return index, false
		}
		if closerAt >= 0 && transcriptHasToolUse(record) {
			return closerAt, true
		}
	case "user":
		if closerAt >= 0 {
			return closerAt, true
		}
	}
	return closerAt, superseded
}

// transcriptTurnRecord is the minimal record shape the supersession read needs.
type transcriptTurnRecord struct {
	Type    string `json:"type"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// transcriptHasCloserText reports whether an assistant record carries a text
// block containing `👤 You:`.
func transcriptHasCloserText(record transcriptTurnRecord) bool {
	if record.Message == nil {
		return false
	}
	for _, block := range transcriptContentBlocks(record.Message.Content) {
		if block.Type == "text" && strings.Contains(block.Text, "👤 You:") {
			return true
		}
	}
	return false
}

// transcriptHasToolUse reports whether an assistant record carries a tool_use.
func transcriptHasToolUse(record transcriptTurnRecord) bool {
	if record.Message == nil {
		return false
	}
	for _, block := range transcriptContentBlocks(record.Message.Content) {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// logSectionCounts logs one line per section, so a daemon operator can tell a
// blind read from an empty one.
func logSectionCounts(sections whoNeedsMeSections) {
	glog.V(3).Infof(
		"who-needs-me sections: panels=%d stuck=%d reapable=%d idle=%d lastClosers=%d boardMissing=%d",
		len(sections.RenderedPanels),
		len(sections.Stuck),
		len(sections.Reapable),
		len(sections.IdleTurnEnded),
		len(sections.LastClosers),
		len(sections.BoardMissing),
	)
}
