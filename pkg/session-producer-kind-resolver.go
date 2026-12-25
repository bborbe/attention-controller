// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// NewSessionProducerKindResolver derives a producer's kind from the session
// record: a record whose role is `manager` is a manager, and a record whose
// role is `worker` is a session even when a stale ledger row says otherwise.
//
// ⚠️ A record that is absent, unreadable, or carries no role falls back to the
// Fleet Manager registry, because a plain-tab Fleet Manager is known there and
// its record may predate the role field. Missing data under-claims: an
// unregistered session with no record resolves to `session`.
func NewSessionProducerKindResolver(
	records SessionRecordStore,
	fleet FleetManagerRegistry,
) EventIngestProducerKindResolver {
	return func(ctx context.Context, sessionID string) ProducerKind {
		return resolveSessionProducerKind(ctx, records, fleet, sessionID)
	}
}

// resolveSessionProducerKind is the resolver's body.
func resolveSessionProducerKind(
	ctx context.Context,
	records SessionRecordStore,
	fleet FleetManagerRegistry,
	sessionID string,
) ProducerKind {
	if sessionID == "" {
		return SessionProducerKind
	}
	if records != nil {
		record, found, err := records.Get(ctx, sessionID)
		if err == nil && found {
			switch record.Role {
			case ManagerSessionRecordRole:
				return ManagerProducerKind
			case WorkerSessionRecordRole:
				return SessionProducerKind
			}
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
// ⚠️ It is a fallback, not a liveness check: a plain-tab Fleet Manager writes no
// ledger row, and a registration that outlives its session promotes nothing,
// because that session cannot push.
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
