// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// NewSessionProducerKindResolver derives a producer's kind from its
// session-ledger row.
//
// ⚠️ **The ledger `role` is the authoritative evidence, and the lookup is
// exact.** `Get` answers one session id, so a different session on the same
// goal — or an id sharing a prefix — resolves on its own row and never inherits
// a manager's kind.
//
// ⚠️ **Missing or stale data under-claims.** An absent row, an unreadable
// ledger, a non-`manager` role, or a row that has ended or been stopped all
// resolve to `SessionProducerKind`. A card mis-filed as a worker's still
// reaches a manager tier and escalates; a card mis-filed as a manager's is
// taken from the operator, which is the failure this resolver exists to end.
// The direction is therefore deliberate: `manager` only on positive, current
// evidence.
func NewSessionProducerKindResolver(
	ledger SessionLedgerStore,
) EventIngestProducerKindResolver {
	return func(ctx context.Context, sessionID string) ProducerKind {
		return resolveSessionProducerKind(ctx, ledger, sessionID)
	}
}

// resolveSessionProducerKind is the resolver's body, split out so the ledger
// read and the staleness test are readable on their own.
func resolveSessionProducerKind(
	ctx context.Context,
	ledger SessionLedgerStore,
	sessionID string,
) ProducerKind {
	if ledger == nil || sessionID == "" {
		return SessionProducerKind
	}
	entry, found, err := ledger.Get(ctx, sessionID)
	if err != nil || !found {
		return SessionProducerKind
	}
	if entry.Role != managerLedgerRole {
		return SessionProducerKind
	}
	if entry.EndedAt != nil || entry.StoppedAt != nil {
		return SessionProducerKind
	}
	return ManagerProducerKind
}
