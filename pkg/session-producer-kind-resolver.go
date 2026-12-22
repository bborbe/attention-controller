// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// NewSessionProducerKindResolver derives a producer's kind from the session
// record: a record whose role is `manager` is a manager, and a record whose
// role is `worker` or absent — or no record at all — is a session.
//
// ⚠️ The record is the one authority for who a session is. The spawn ledger and
// the Fleet Manager registry are deliberately not consulted here: a session
// whose record says manager is a manager whichever way it was opened, and a
// record saying worker is a worker even if a stale ledger row says otherwise.
func NewSessionProducerKindResolver(
	records SessionRecordStore,
) EventIngestProducerKindResolver {
	return func(ctx context.Context, sessionID string) ProducerKind {
		return resolveSessionProducerKind(ctx, records, sessionID)
	}
}

// resolveSessionProducerKind is the resolver's body.
func resolveSessionProducerKind(
	ctx context.Context,
	records SessionRecordStore,
	sessionID string,
) ProducerKind {
	if sessionID == "" || records == nil {
		return SessionProducerKind
	}
	record, found, err := records.Get(ctx, sessionID)
	if err != nil || !found {
		return SessionProducerKind
	}
	if record.Role == ManagerSessionRecordRole {
		return ManagerProducerKind
	}
	return SessionProducerKind
}
