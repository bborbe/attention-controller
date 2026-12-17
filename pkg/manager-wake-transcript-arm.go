// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"sort"
	"strings"

	"github.com/golang/glog"
)

// This file is the transcript-and-registry arm of the wake job: the reads it
// shares across a pass, the projection of those reads onto one manager, and the
// store views the tracker consumes. It sits beside `manager-wake-job.go` because
// that file is at the repository's 2000-line ceiling and this arm is a coherent
// unit — everything here is reached only through `wake()` → `wakeTranscript`.

// prepareTranscriptArm takes the transcript arm's shared reads once for the pass:
// the one GateStates call, the open view and the park-answer read
// (prepareAnsweredUnion, one AnsweredByProducersJSON walk over the union).
//
// ⚠️ It runs BEFORE the manager loop, and that placement is the fix. Every input
// here except the session list is pass-level, and the session list is the union
// of the managers' tracked sets — so calling GateStates per manager re-read the
// registry and re-globbed the transcript tree N times for one answer.
//
// ⚠️ Fail-open is unchanged: a source or tracker that is absent, or a read that
// fails, leaves transcriptArmReady false and every manager skips the arm. The
// old per-manager error path emitted nothing either; only the log line count
// differs (one per pass instead of one per manager).
func (p *wakePass) prepareTranscriptArm() {
	if p.job.transcriptSource == nil || p.job.gateTracker == nil {
		return
	}
	p.transcriptOpen = managerOpenView(p.items)
	sessions := p.trackedSessions()
	if len(sessions) == 0 {
		p.transcriptArmReady = true
		return
	}
	gateReadsStartedAt := p.job.currentDateTimeGetter.Now()
	states, err := p.job.transcriptSource.GateStates(
		p.ctx,
		sessions,
		managerOpenSessionSet(p.items),
		managerAnsweredSessionSet(p.items),
	)
	p.stats.gateReadsS += p.job.currentDateTimeGetter.Now().
		Sub(gateReadsStartedAt).
		Duration().
		Seconds()
	if err != nil {
		glog.Warningf("job=manager-wake action=transcript_error error=%v", err)
		return
	}
	bySession := make(map[string]ManagerGateState, len(states))
	for _, state := range states {
		bySession[state.SessionID] = state
	}
	p.transcriptStates = bySession
	p.transcriptArmReady = true
	p.prepareAnsweredUnion()
}

// prepareAnsweredUnion takes the pass's ONE answered-history read: the union of
// every unparked manager's parked producer set. managerStoreViews then filters
// this view per manager, so one AnsweredByProducersJSON walk covers every manager where the
// per-set read walked the whole history index once per distinct producer set.
//
// ⚠️ It is taken only when some manager has a parked session: an idle arm must
// not depend on the store being up.
func (p *wakePass) prepareAnsweredUnion() {
	union := make(map[ProducerID]struct{})
	for _, manager := range p.managers {
		if _, parked := p.job.parks[manager]; parked {
			continue
		}
		states := p.statesFor(manager)
		parked := managerParkedSessions(states)
		if len(parked) == 0 {
			continue
		}
		for _, id := range managerParkedProducers(states, parked) {
			union[id] = struct{}{}
		}
	}
	if len(union) == 0 {
		return
	}
	unionIDs := make([]ProducerID, 0, len(union))
	for id := range union {
		unionIDs = append(unionIDs, id)
	}
	sort.Slice(unionIDs, func(i, j int) bool { return unionIDs[i] < unionIDs[j] })
	// ⚠️ AnsweredByProducersJSON, not HistoryJSON with a producer filter: the
	// filter path walked the whole history index (~10k rows, `bytes.Contains`
	// over every value) to find one or two producers — 0.94 s of the 1.13 s
	// HistoryJSON in the after3 profile (2026-12-16 13:23 UTC). The producer-keyed
	// answered index visits only the requested producers' answered rows.
	startedAt := p.job.currentDateTimeGetter.Now()
	body, err := p.job.store.AnsweredByProducersJSON(p.ctx, unionIDs)
	if err != nil {
		p.stats.storeViewsS += p.job.currentDateTimeGetter.Now().
			Sub(startedAt).
			Duration().
			Seconds()
		glog.Warningf("job=manager-wake action=answered_read_error error=%v", err)
		return
	}
	answered, err := managerAnswerView(p.ctx, body)
	p.stats.storeViewsS += p.job.currentDateTimeGetter.Now().
		Sub(startedAt).
		Duration().
		Seconds()
	if err != nil {
		glog.Warningf("job=manager-wake action=answered_decode_error error=%v", err)
		return
	}
	p.transcriptAnsweredUnion = answered
}

// trackedSessions is the union of every unparked manager's tracked set — the one
// population the pass's single GateStates call has to cover.
func (p *wakePass) trackedSessions() []string {
	seen := make(map[string]struct{}, len(p.managers))
	sessions := make([]string, 0, len(p.managers))
	for _, manager := range p.managers {
		if _, parked := p.job.parks[manager]; parked {
			continue
		}
		for _, sessionID := range p.trackedFor(manager) {
			if _, ok := seen[sessionID]; ok {
				continue
			}
			seen[sessionID] = struct{}{}
			sessions = append(sessions, sessionID)
		}
	}
	sort.Strings(sessions)
	return sessions
}

// statesFor projects the pass's shared reading onto one manager's tracked set,
// in the order GateStates would have returned it.
func (p *wakePass) statesFor(manager string) ManagerGateStates {
	if cached, ok := p.statesCache[manager]; ok {
		return cached
	}
	tracked := p.trackedFor(manager)
	states := make(ManagerGateStates, 0, len(tracked))
	for _, sessionID := range tracked {
		if state, ok := p.transcriptStates[sessionID]; ok {
			states = append(states, state)
		}
	}
	if p.statesCache == nil {
		p.statesCache = map[string]ManagerGateStates{}
	}
	p.statesCache[manager] = states
	return states
}

// wakeTranscript runs the transcript-and-registry arm: the second source feeds
// the same pane carrier and the same job.
//
// ⚠️ The arm's reads are taken once per pass by prepareTranscriptArm; this
// function only projects them onto the manager and runs the per-manager tracker
// work, which genuinely is per manager.
func (p *wakePass) wakeTranscript(manager string) {
	tracker := p.job.gateTracker
	if !p.transcriptArmReady || tracker == nil {
		return
	}
	if _, parked := p.job.parks[manager]; parked {
		return
	}
	states := p.statesFor(manager)
	p.stats.gateStates += len(states)
	storeViewsStartedAt := p.job.currentDateTimeGetter.Now()
	open, answered := p.managerStoreViews(states)
	observeStartedAt := p.job.currentDateTimeGetter.Now()
	p.stats.storeViewsS += observeStartedAt.Sub(storeViewsStartedAt).Duration().Seconds()
	outcome, err := tracker.Observe(p.ctx, ManagerGateObserveInput{
		Manager:  manager,
		States:   states,
		Open:     open,
		Answered: answered,
	})
	typingStartedAt := p.job.currentDateTimeGetter.Now()
	p.stats.observeS += typingStartedAt.Sub(observeStartedAt).Duration().Seconds()
	if err != nil {
		glog.Warningf(
			"job=manager-wake action=gate_observe_error manager=%s error=%v", manager, err,
		)
		return
	}
	p.typeGateRecords(manager, states, outcome.Records)
	typingEndedAt := p.job.currentDateTimeGetter.Now()
	p.stats.typingS += typingEndedAt.Sub(typingStartedAt).Duration().Seconds()
	for _, request := range outcome.Reposts {
		p.postRepost(manager, request)
	}
	for _, retract := range outcome.Retracts {
		p.retractPark(manager, retract)
	}
}

// managerStoreViews reads the store's open and answered views, and ONLY when the
// pass has a parked session: an idle arm must not depend on the store being up.
//
// ⚠️ A failed read is nil, never an empty view — an empty result is a positive
// claim the re-post acts on, so an unreachable store must suppress it.
func (p *wakePass) managerStoreViews(
	states ManagerGateStates,
) (*ManagerOpenView, *ManagerAnswerView) {
	// The open view is free — `p.items` was already read for the pass (a failed
	// read aborts the pass in newPass). The retract leg needs it even when
	// nothing is parked, so it is built unconditionally; the answered view (an
	// extra History read) stays gated on a park, since only the mint path reads it.
	open := p.transcriptOpen
	if open == nil {
		open = managerOpenView(p.items)
	}
	if len(managerParkedSessions(states)) == 0 {
		return open, nil
	}
	// ⚠️ Filtered by PRODUCER, not by `park:` dedup key. A `park:` prefix filter
	// answers only rows the re-post itself wrote, so the operator's answer to the
	// session's QUESTION card (a hashed dedup key) never reaches the view and the
	// suppression it feeds is a no-op — measured 2026-12-12: five of six park
	// cards were re-posted AFTER their question had been answered.
	fullIDs := managerParkedProducers(states, managerParkedSessions(states))
	if len(fullIDs) == 0 {
		return open, nil
	}
	// ⚠️ Memoised per PRODUCER SET, never per pass. A pass-wide cache was computed
	// from the first parked manager and served to the rest, so a manager with a
	// different parked worker re-posted an already-answered park — the exact defect
	// this read removes (bot review on #555, chunk 2). Managers parking the same
	// sessions still share one filtered view. The union read in
	// prepareAnsweredUnion is safe ONLY because every manager receives its own
	// filtered slice (managerAnswerViewFor) — never the union itself.
	key := managerProducerSetKey(fullIDs)
	if p.transcriptAnsweredByKey != nil {
		if cached, ok := p.transcriptAnsweredByKey[key]; ok {
			return open, cached
		}
	}
	answered := p.transcriptAnsweredUnion.managerAnswerViewFor(fullIDs)
	if answered == nil {
		return open, nil
	}
	if p.transcriptAnsweredByKey == nil {
		p.transcriptAnsweredByKey = make(map[string]*ManagerAnswerView, 2)
	}
	p.transcriptAnsweredByKey[key] = answered
	return open, answered
}

// managerProducerSetKey is the cache key for one parked producer set: the ids
// sorted and joined, so two managers parking the same sessions share a read and
// different sets never share an answer.
func managerProducerSetKey(ids []ProducerID) string {
	sorted := make([]string, 0, len(ids))
	for _, id := range ids {
		sorted = append(sorted, string(id))
	}
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

// managerOpenView projects the pass's open items onto the two fields the re-post
// decision reads.
func managerOpenView(items Items) *ManagerOpenView {
	view := &ManagerOpenView{
		Producers: make(map[string]struct{}, len(items)),
		DedupKeys: make(map[string]struct{}, len(items)),
		ParkItems: make(map[string]ItemID),
	}
	for _, item := range items {
		if item.ProducerID != "" {
			view.Producers[string(item.ProducerID)] = struct{}{}
		}
		if item.DedupKey != "" {
			view.DedupKeys[string(item.DedupKey)] = struct{}{}
			if strings.HasPrefix(string(item.DedupKey), "park:") {
				view.ParkItems[string(item.DedupKey)] = item.ItemID
			}
		}
	}
	return view
}

// managerAnswerView lives in manager-answer-view.go: it takes the page BODY and
// decodes it narrowly, which is why prepareAnsweredUnion hands it AnsweredByProducersJSON's
// output rather than a decoded `Items`.

// provenanceFor resolves the provenance of the given items, caching each item
// for the rest of the pass.
//
// ⚠️ Resolved LAZILY, only for the items a wake line is built for. Provenance is
// consumed nowhere except managerWakeBatchLine, so a pass that types nothing
// needs none — while resolving all pass items every pass measured 0.12 s (1.5 %
// of samples) in the after4 profile (2026-12-16), including the per-producer
// event-log reads and the uncovered-session coverage check.
func (p *wakePass) provenanceFor(items Items) Provenances {
	if p.job.provenance == nil {
		return nil
	}
	if p.provenance == nil {
		p.provenance = make(Provenances)
	}
	if p.provenanceAsked == nil {
		p.provenanceAsked = map[ItemID]struct{}{}
	}
	missing := make(Items, 0, len(items))
	for _, item := range items {
		if _, asked := p.provenanceAsked[item.ItemID]; asked {
			continue
		}
		p.provenanceAsked[item.ItemID] = struct{}{}
		missing = append(missing, item)
	}
	if len(missing) == 0 {
		return p.provenance
	}
	for id, provenance := range p.job.provenance.Resolve(p.ctx, missing) {
		p.provenance[id] = provenance
	}
	return p.provenance
}

// childrenBySpawner indexes the ledger's non-manager children by their spawner
// session id once per pass. A manager-role child is excluded here for the same
// reason trackedFor skips it: it tracks its own session, so listing it under
// its spawner would make two managers observe the same park card.
func childrenBySpawner(owners map[string]SessionLedgerEntry) map[string][]string {
	children := make(map[string][]string, len(owners))
	for sessionID, entry := range owners {
		if entry.SpawnerSessionID == "" {
			continue
		}
		if entry.Role == managerLedgerRole {
			continue
		}
		children[entry.SpawnerSessionID] = append(children[entry.SpawnerSessionID], sessionID)
	}
	return children
}
