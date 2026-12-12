// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// managerParkedProducers maps the parked session prefixes onto the full producer
// ids the store's history filter takes.
//
// ⚠️ This is what makes the answered read see the QUESTION card's answer. A read
// filtered by the `park:` dedup prefix answers only rows the re-post itself
// wrote; the operator's answer to the session's question carries a hashed dedup
// key, so a `park:` filter never returns it and the suppression built on it is a
// no-op — measured 2026-12-12: five of six park cards were re-posted AFTER their
// question had been answered.
//
// ⚠️ A prefix with no tracked state is dropped, never carried as an empty id: an
// empty ProducerID matches every item that declared none, which is the opposite
// of a narrow read.
func managerParkedProducers(states ManagerGateStates, parked []string) []ProducerID {
	byPrefix := make(map[string]ProducerID, len(states))
	for _, state := range states {
		byPrefix[managerSessionPrefix(state.SessionID)] = ProducerID(state.SessionID)
	}
	ids := make([]ProducerID, 0, len(parked))
	for _, prefix := range parked {
		if id, ok := byPrefix[prefix]; ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
