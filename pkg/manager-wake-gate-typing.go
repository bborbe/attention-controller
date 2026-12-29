// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "github.com/golang/glog"

// deferredGate is a gate transition that has not been typed yet. It keeps its
// delivery across passes: the carrier's record of a line it already typed lives
// there, and a fresh delivery could type the line a second time.
type deferredGate struct {
	record   ManagerGateRecord
	delivery *PaneDelivery
}

// typeGateRecords types one line per transition and records one emission per
// typed line. A transition whose line was not confirmed is kept for the next
// pass, whatever the verdict: the tracker reports each transition only once.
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
			p.deferGates(manager, verdict, gates[i:]...)
			return
		}
		if verdict != DeliveryOK {
			p.deferGates(manager, verdict, gate)
			continue
		}
		p.recordGateEmission(state, item)
	}
}

// deferGates keeps transitions that were not typed for the next pass.
func (p *wakePass) deferGates(manager string, verdict DeliveryVerdict, gates ...deferredGate) {
	if p.job.deferredGates == nil {
		p.job.deferredGates = map[string][]deferredGate{}
	}
	p.job.deferredGates[manager] = append(p.job.deferredGates[manager], gates...)
	glog.V(2).Infof(
		"job=manager-wake action=gate_deferred manager=%s gates=%d verdict=%s",
		manager, len(gates), verdict,
	)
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
