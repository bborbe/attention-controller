// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"strings"
	"time"

	"github.com/golang/glog"
)

// deferredGate is a gate transition that has not been typed yet. It keeps its
// delivery across passes: the carrier's record of a line it already typed lives
// there, and a fresh delivery could type the line a second time.
type deferredGate struct {
	record   ManagerGateRecord
	delivery *PaneDelivery
	// tries counts the attempts that ended in a retry; notBefore is when the next
	// one may run, so a composer that stays taken is not probed on every pass.
	tries     int
	notBefore time.Time
	// unrecorded counts the attempts the store refused to record.
	unrecorded int
}

// maxUnrecordedGateTries is how often a transition is tried while the store does
// not take its record. With the backoff between the tries that is about half an
// hour; after it the transition is dropped with one warning.
const maxUnrecordedGateTries = 10

// typeGateRecords types one line per transition and records one emission per
// typed line. A transition whose line was not confirmed is kept for a later pass,
// whatever the verdict: the tracker reports each transition only once.
//
// ⚠️ A lost-sight HELD record (its detail is managerUntrackedDetail) is
// bookkeeping and is never announced. ⚠️ The emission's ManagerSession is the
// gate's OWN session id — the worker's — never the manager's: that is the field
// the operator probe joins on.
func (p *wakePass) typeGateRecords(
	manager string,
	states ManagerGateStates,
	records []ManagerGateRecord,
) {
	bySession := make(map[string]ManagerGateState, len(states))
	for _, state := range states {
		bySession[state.SessionID] = state
	}
	openItemBySession := managerOpenItemBySession(p.items)
	gates := mergeGateRecords(manager, p.job.deferredGates[manager], records)
	delete(p.job.deferredGates, manager)
	for i, gate := range gates {
		record := gate.record
		if record.Kind == ManagerGateRecordHeld && record.Detail == managerUntrackedDetail {
			continue
		}
		item := openItemBySession[record.Session]
		line, ok := managerGateRecordLine(manager, record, item)
		if !ok {
			continue
		}
		if p.now.Time().Before(gate.notBefore) {
			p.keepGates(manager, gate)
			continue
		}
		state, ok := bySession[record.Session]
		if !ok {
			// A deferred transition can outlive the session's tracked state.
			state.SessionID = record.Session
		}
		verdict, reason := p.job.carrier.TypeIntoPane(p.ctx, gate.delivery, line, true)
		if verdict == DeliveryNoPane || verdict == DeliveryRefuse {
			p.job.parks[manager] = string(verdict) + ": " + reason
			glog.V(2).Infof(
				"job=manager-wake action=transcript_park manager=%s reason=%q",
				manager,
				reason,
			)
			p.keepGates(manager, gates[i:]...)
			return
		}
		if verdict != DeliveryOK {
			p.deferGate(manager, verdict, reason, gate)
			continue
		}
		p.recordGateEmission(state, item)
	}
}

// deferGate keeps a transition whose attempt typed no confirmed line. A session
// that is merely busy is tried on the next pass; any other reason waits longer
// after each try. A transition the store keeps refusing to record is dropped.
func (p *wakePass) deferGate(
	manager string,
	verdict DeliveryVerdict,
	reason string,
	gate deferredGate,
) {
	if verdict == DeliveryBusy {
		p.keepGates(manager, gate)
		return
	}
	gate.tries++
	if strings.Contains(reason, unrecordedLineMarker) {
		gate.unrecorded++
	}
	if gate.unrecorded >= maxUnrecordedGateTries {
		glog.Warningf(
			"job=manager-wake action=gate_dropped manager=%s session=%s tries=%d reason=%q",
			manager, gate.record.Session, gate.tries, reason,
		)
		return
	}
	if gate.tries == 1 {
		glog.V(2).Infof(
			"job=manager-wake action=gate_deferred manager=%s session=%s verdict=%s reason=%q",
			manager, gate.record.Session, verdict, reason,
		)
	}
	now := p.now.Time()
	gate.notBefore = now.Add(pendingBackoff(gate.tries, now))
	p.keepGates(manager, gate)
}

// keepGates holds transitions in memory for a later pass.
func (p *wakePass) keepGates(manager string, gates ...deferredGate) {
	if p.job.deferredGates == nil {
		p.job.deferredGates = map[string][]deferredGate{}
	}
	p.job.deferredGates[manager] = append(p.job.deferredGates[manager], gates...)
}

// mergeGateRecords puts the deferred transitions before the new ones. A session
// with a new transition drops its deferred one, which is no longer its state.
func mergeGateRecords(
	manager string,
	deferred []deferredGate,
	records []ManagerGateRecord,
) []deferredGate {
	superseded := make(map[string]struct{}, len(records))
	for _, record := range records {
		superseded[record.Session] = struct{}{}
	}
	merged := make([]deferredGate, 0, len(deferred)+len(records))
	for _, gate := range deferred {
		if _, ok := superseded[gate.record.Session]; !ok {
			merged = append(merged, gate)
		}
	}
	for _, record := range records {
		merged = append(merged, deferredGate{
			record:   record,
			delivery: &PaneDelivery{SessionID: manager},
		})
	}
	return merged
}

// releaseBusyWake returns the allowances of a batch nothing was typed for.
//
// ⚠️ A release settles the card's replay line. An EARLIER attempt's line may
// still be unproven, so it is recorded again: without it the next attempt could
// type a second copy.
func (p *wakePass) releaseBusyWake(manager string, items []Item, unproven string) {
	p.recordWakeOutcome(manager, items, WakeReleased, "")
	if unproven != "" {
		p.recordWakeOutcome(manager, items, WakeUncertain, unproven)
	}
	glog.V(2).Infof(
		"job=manager-wake action=deferred items=%d manager=%s verdict=%s",
		len(items), manager, DeliveryBusy,
	)
}
