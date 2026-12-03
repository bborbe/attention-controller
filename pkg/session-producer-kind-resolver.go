// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// NewSessionProducerKindResolver derives a producer's kind from its identity:
// the session-ledger row, and — for a Fleet Manager started in a plain tab,
// which writes no ledger row — the Fleet Manager registry.
//
// ⚠️ **The ledger `role` is the authoritative evidence, and the lookup is
// exact.** `Get` answers one session id, so a different session on the same
// goal — or an id sharing a prefix — resolves on its own row and never inherits
// a manager's kind.
//
// ⚠️ **This answers IDENTITY, not liveness.** The ledger's own contract says so
// (`pkg/session-ledger.go:37`): a row can outlive the supervisor that wrote it.
// The kind is still the right one, because the card exists only because that
// session asked — a dead session pushes nothing. The explicit end and stop
// markers are honoured; heartbeat freshness deliberately is not, because a live
// manager mid-turn can sit past the 60 s window and would be demoted to
// `session`, reintroducing the misroute this resolver exists to end.
//
// ⚠️ **Missing data under-claims.** An absent row, an unreadable ledger, a
// non-`manager` role, or a row that has ended or been stopped all resolve to
// `SessionProducerKind` unless the registry names the session as Fleet Manager.
// A card mis-filed as a worker's still reaches a manager tier and escalates; a
// card mis-filed as a manager's is taken from the operator, which is the
// failure this resolver exists to end.
func NewSessionProducerKindResolver(
	ledger SessionLedgerStore,
	fleet FleetManagerRegistry,
) EventIngestProducerKindResolver {
	return func(ctx context.Context, sessionID string) ProducerKind {
		return resolveSessionProducerKind(ctx, ledger, fleet, sessionID)
	}
}

// resolveSessionProducerKind is the resolver's body, split out so the ledger
// read, the registry read and the staleness test are readable on their own.
func resolveSessionProducerKind(
	ctx context.Context,
	ledger SessionLedgerStore,
	fleet FleetManagerRegistry,
	sessionID string,
) ProducerKind {
	if sessionID == "" {
		return SessionProducerKind
	}
	if ledger != nil {
		entry, found, err := ledger.Get(ctx, sessionID)
		if err == nil && found &&
			entry.Role == managerLedgerRole &&
			entry.EndedAt == nil &&
			entry.StoppedAt == nil {
			return ManagerProducerKind
		}
	}
	if isRegisteredFleetManager(ctx, fleet, sessionID) {
		return ManagerProducerKind
	}
	return SessionProducerKind
}

// isRegisteredFleetManager reports whether the registry names this session as
// the Fleet Manager.
//
// ⚠️ It is a fallback, not a liveness check: a plain-tab Fleet Manager writes
// no ledger row (`pkg/manager-wake-job.go:397-406`), and a registration that
// outlives its session promotes nothing, because that session cannot push.
func isRegisteredFleetManager(
	ctx context.Context,
	fleet FleetManagerRegistry,
	sessionID string,
) bool {
	if fleet == nil || sessionID == "" {
		return false
	}
	for _, registration := range fleet.Registrations(ctx) {
		if registration.SessionID == sessionID {
			return true
		}
	}
	return false
}
