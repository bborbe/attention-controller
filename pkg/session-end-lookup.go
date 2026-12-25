// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// SessionEndLookup answers when a session really ended.
//
// ⚠️ It exists because the reconciler's first sighting of a gone session is not
// the end of that session: after a controller restart every session that ended
// days ago is first seen gone in the same pass.
type SessionEndLookup interface {
	// SessionEndedAt returns the recorded end, or nil when none is recorded.
	SessionEndedAt(ctx context.Context, sessionID string) (*libtime.DateTime, error)
}

// NewLedgerSessionEndLookup reads the end from the spawn ledger's `ended_at`.
func NewLedgerSessionEndLookup(ledger SessionLedgerRowReader) SessionEndLookup {
	return &ledgerSessionEndLookup{ledger: ledger}
}

type ledgerSessionEndLookup struct {
	ledger SessionLedgerRowReader
}

// SessionEndedAt implements SessionEndLookup.
func (l *ledgerSessionEndLookup) SessionEndedAt(
	ctx context.Context,
	sessionID string,
) (*libtime.DateTime, error) {
	entry, found, err := l.ledger.Get(ctx, sessionID)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read ledger row of session %s failed", sessionID)
	}
	if !found || entry.EndedAt == nil || entry.EndedAt.Time().IsZero() {
		return nil, nil
	}
	return entry.EndedAt, nil
}

// WithSessionEndLookup attaches the lookup the session-ended wait takes its
// start from. Without one the wait starts at the first sighting.
func WithSessionEndLookup(lookup SessionEndLookup) AttentionStoreOption {
	return sessionEndLookupOption{lookup: lookup}
}

type sessionEndLookupOption struct {
	lookup SessionEndLookup
}

func (o sessionEndLookupOption) applyAttentionStoreOption(store *attentionStore) {
	if store.sessionEndLookup == nil {
		store.sessionEndLookup = o.lookup
	}
}
