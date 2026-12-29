// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "github.com/golang/glog"

// typeGateRecords types one line per transition and records one emission per
// typed line.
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
	records = mergeGateRecords(p.job.deferredGates[manager], records)
	delete(p.job.deferredGates, manager)
	for _, record := range records {
		if record.Kind == ManagerGateRecordHeld && record.Detail == managerUntrackedDetail {
			continue
		}
		item := openItemBySession[record.Session]
		line, ok := managerGateRecordLine(manager, record, item)
		if !ok {
			continue
		}
		state := bySession[record.Session]
		verdict, reason := p.job.carrier.TypeIntoPane(
			p.ctx,
			&PaneDelivery{SessionID: manager},
			line,
			true,
		)
		if verdict == DeliveryNoPane || verdict == DeliveryRefuse {
			p.job.parks[manager] = string(verdict) + ": " + reason
			glog.V(2).Infof(
				"job=manager-wake action=transcript_park manager=%s reason=%q",
				manager,
				reason,
			)
			return
		}
		if verdict == DeliveryBusy {
			p.deferGateRecord(manager, record)
			continue
		}
		if verdict != DeliveryOK {
			continue
		}
		p.recordGateEmission(state, item)
	}
}

// deferGateRecord keeps a transition whose session was busy for the next pass.
func (p *wakePass) deferGateRecord(manager string, record ManagerGateRecord) {
	if p.job.deferredGates == nil {
		p.job.deferredGates = map[string][]ManagerGateRecord{}
	}
	p.job.deferredGates[manager] = append(p.job.deferredGates[manager], record)
	glog.V(2).Infof(
		"job=manager-wake action=gate_deferred manager=%s session=%s verdict=%s",
		manager, record.Session, DeliveryBusy,
	)
}

// mergeGateRecords puts the deferred transitions before the new ones. A session
// with a new transition drops its deferred one, which is no longer its state.
func mergeGateRecords(deferred, records []ManagerGateRecord) []ManagerGateRecord {
	if len(deferred) == 0 {
		return records
	}
	superseded := make(map[string]struct{}, len(records))
	for _, record := range records {
		superseded[record.Session] = struct{}{}
	}
	merged := make([]ManagerGateRecord, 0, len(deferred)+len(records))
	for _, record := range deferred {
		if _, ok := superseded[record.Session]; !ok {
			merged = append(merged, record)
		}
	}
	return append(merged, records...)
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
