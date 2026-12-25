// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// LastTurnEndLookup answers when a session's last recorded turn ended.
//
// ⚠️ It is NOT when the session ended: a session idles between turns, for days if
// nobody writes to it. It is a lower bound for the end of a session that is
// already known to be gone, and says nothing about one that is not.
type LastTurnEndLookup interface {
	// LastTurnEndedAt returns the recorded turn end and whether the session has a
	// record at all. A record without an end means a turn was running.
	LastTurnEndedAt(ctx context.Context, sessionID string) (*libtime.DateTime, bool, error)
}

// NewLedgerLastTurnEndLookup reads the turn end from the spawn ledger's
// `ended_at`, which the supervisor sets when a turn ends and clears when the next
// one starts.
func NewLedgerLastTurnEndLookup(ledger SessionLedgerRowReader) LastTurnEndLookup {
	return &ledgerLastTurnEndLookup{ledger: ledger}
}

type ledgerLastTurnEndLookup struct {
	ledger SessionLedgerRowReader
}

// LastTurnEndedAt implements LastTurnEndLookup.
func (l *ledgerLastTurnEndLookup) LastTurnEndedAt(
	ctx context.Context,
	sessionID string,
) (*libtime.DateTime, bool, error) {
	entry, found, err := l.ledger.Get(ctx, sessionID)
	if err != nil {
		return nil, false, errors.Wrapf(ctx, err, "read ledger row of session %s failed", sessionID)
	}
	if !found || entry.EndedAt == nil || entry.EndedAt.Time().IsZero() {
		return nil, found, nil
	}
	return entry.EndedAt, true, nil
}

// WithLastTurnEndLookup attaches the lookup that dates the upgrade backlog.
// Without one no card can be dated, so none is backlog.
func WithLastTurnEndLookup(lookup LastTurnEndLookup) AttentionStoreOption {
	return lastTurnEndLookupOption{lookup: lookup}
}

type lastTurnEndLookupOption struct {
	lookup LastTurnEndLookup
}

func (o lastTurnEndLookupOption) applyAttentionStoreOption(store *attentionStore) {
	if store.lastTurnEndLookup == nil {
		store.lastTurnEndLookup = o.lookup
	}
}
