// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// managerOpenItem is the one store item a gate line names for a session.
type managerOpenItem struct {
	ID ItemID
}

// managerOpenItemBySession maps each session holding at least one open store
// item to ONE of those items — the card a gate line names.
//
// ⚠️ A gate line must name an ITEM id, never the session id: the only follow-up
// a manager has is `GET /api/1.0/attention/<id>`, and the store resolves item
// ids only, so a session id there can only 404. Measured 2026-12-09: of 22 gate
// lines one manager received, 14 named ids the store never held.
//
// When a session holds several open items the LOWEST id wins, so the choice is
// stable across passes. A changing id would churn the `NEW GATE` content key —
// keyed on `reason :: detail` — and re-announce a gate whose content never
// changed. Any one of the session's open items is a correct target.
func managerOpenItemBySession(items Items) map[string]managerOpenItem {
	bySession := make(map[string]managerOpenItem, len(items))
	for _, item := range items {
		session := sessionIDFromItem(item)
		if session == "" || item.ItemID == "" {
			continue
		}
		if held, ok := bySession[session]; ok && string(held.ID) <= string(item.ItemID) {
			continue
		}
		bySession[session] = managerOpenItem{ID: item.ItemID}
	}
	return bySession
}

// managerGateRecordLine renders one transition as the line the pane carries.
//
// It returns ok=false when the record names the manager's OWN session: a manager
// is never woken about its own gate. Without this, a manager whose own session is
// in the tracked set (a goal page carries the manager's `claude_session_id`) types
// `attention gate: <sid8> (...): <N> minutes` into its own pane at every AGED
// threshold — a self-wake loop whose token is a session prefix the consumer
// cannot resolve as an item id. Mirrors the self-produced drop the card path
// applies in keeps().
//
// A `NEW GATE` or `AGED` line is announced only when its session holds an open
// store item: the line's id is what the manager polls, and a session id can
// never resolve there. A `CLEARED` line is exempt — it names no item and still
// carries the session prefix.
func managerGateRecordLine(
	manager string,
	record ManagerGateRecord,
	item managerOpenItem,
) (string, bool) {
	if record.Session == manager {
		return "", false
	}
	sid8 := managerSessionPrefix(record.Session)
	if record.Kind == ManagerGateRecordCleared {
		return managerClearedLinePrefix + " " + sid8, true
	}
	if item.ID == "" {
		return "", false
	}
	return managerWakeLinePrefix + " " + string(
		item.ID,
	) + " (" + record.Label + "): " + record.Detail, true
}
