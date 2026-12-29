// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the durable submit-intent store. It lives in its own file so
// attention-store-impl.go stays off its ceiling and the intent's small surface
// reads on its own.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// RecordSubmitIntent writes the intent BEFORE the Enter, so a crash cannot lose
// the line+offset the in-process pending marker held.
func (a *attentionStore) RecordSubmitIntent(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
) error {
	return a.RecordSubmitIntentSession(ctx, itemID, line, offset, hasOffset, "")
}

// RecordSubmitIntentSession is RecordSubmitIntent that also records the session
// whose transcript file the byte mark was read from.
func (a *attentionStore) RecordSubmitIntentSession(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
	offsetSessionID string,
) error {
	intent := SubmitIntent{
		Line:            line,
		Offset:          offset,
		HasOffset:       hasOffset,
		OffsetSessionID: offsetSessionID,
		RecordedAt:      a.currentDateTimeGetter.Now(),
	}
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.submitIntents.Add(ctx, tx, itemID.String(), intent)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "record submit intent failed")
	}
	return nil
}

// RecordSubmitIntentEnter marks the durable intent as having sent an Enter for
// its line, keeping that apart from the intent's own existence (the line was
// typed). It creates the intent when none is recorded yet (a stranded line
// discovered after a restart).
func (a *attentionStore) RecordSubmitIntentEnter(
	ctx context.Context,
	itemID ItemID,
	line string,
	offset int64,
	hasOffset bool,
) error {
	now := a.currentDateTimeGetter.Now()
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		intent, err := a.submitIntents.Get(ctx, tx, itemID.String())
		if err != nil {
			// ⚠️ Return the raw error: the outer Wrap names the operation, and
			// wrapping inside the closure too would double-wrap it.
			if !isNotFound(err) {
				return err
			}
			intent = &SubmitIntent{
				Line:       line,
				Offset:     offset,
				HasOffset:  hasOffset,
				RecordedAt: now,
			}
		}
		if intent.Line == "" {
			intent.Line = line
		}
		intent.EnterSent = true
		intent.EntersSent++
		intent.LastEnterAt = &now
		return a.submitIntents.Add(ctx, tx, itemID.String(), *intent)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "record submit intent enter failed")
	}
	return nil
}

// SubmitIntent reads the recorded intent, or nil when none is recorded.
func (a *attentionStore) SubmitIntent(
	ctx context.Context,
	itemID ItemID,
) (*SubmitIntent, error) {
	var result *SubmitIntent
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		intent, err := a.submitIntents.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get submit intent failed")
		}
		result = intent
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read submit intent failed")
	}
	return result, nil
}

// ClearSubmitIntent removes the intent once the delivery is confirmed.
func (a *attentionStore) ClearSubmitIntent(ctx context.Context, itemID ItemID) error {
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.submitIntents.Remove(ctx, tx, itemID.String())
	})
	if err != nil {
		return errors.Wrap(ctx, err, "clear submit intent failed")
	}
	return nil
}
