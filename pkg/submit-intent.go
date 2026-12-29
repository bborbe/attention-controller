// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// SubmitIntent is the durable record of the line a delivery typed and the
// transcript byte mark taken just before it.
//
// ⚠️ It is written BEFORE the Enter. A crash between the submit and the outcome
// otherwise loses the in-process pending marker (line + offset) and lets the next
// attempt re-type a line that already landed — a double send. With it, a restart
// reads the intent and either waits for the transcript to catch up or reports the
// delivery uncertain, never retypes.
//
// ⚠️ It is deliberately separate from the delivery attempt record: the attempt is
// last-write-wins on the OUTCOME, while this is a short-lived marker a confirmed
// delivery clears. Folding it into the attempt record would tie it to that
// record's overwrite semantics for no gain.
type SubmitIntent struct {
	// Line is the exact rendered line the delivery typed.
	Line string `json:"line"`
	// Offset is the transcript byte mark taken before the line was typed.
	Offset int64 `json:"offset"`
	// HasOffset reports whether Offset is meaningful.
	HasOffset bool `json:"has_offset"`
	// OffsetSessionID is the session whose transcript file Offset was read from.
	// A byte offset belongs to one file: when the session continued in a new id
	// after the mark, the mark stays on the old file and is never applied to the
	// new one. Empty for an intent persisted before this field existed — read as
	// the asker's own file.
	OffsetSessionID string `json:"offset_session_id,omitempty"`
	// RecordedAt is when the intent was written.
	RecordedAt libtime.DateTime `json:"recorded_at"`
	// EnterSent records that an Enter was sent for this line. It is kept apart
	// from the intent's own existence (the line was typed): a restart can tell
	// a stranded line whose Enter was never sent from one whose Enter was.
	EnterSent bool `json:"enter_sent,omitempty"`
	// EntersSent counts the Enters sent for this line — the bounded retry limit.
	EntersSent int `json:"enters_sent,omitempty"`
	// LastEnterAt is when the last Enter was sent.
	LastEnterAt *libtime.DateTime `json:"last_enter_at,omitempty"`
}

// SubmitIntentSessionStore is the optional form of SubmitIntentStore that also
// records which session's transcript the byte mark was read from. A store that
// does not implement it keeps the old RecordSubmitIntent (the mark is then read
// as the asker's own file).
type SubmitIntentSessionStore interface {
	RecordSubmitIntentSession(
		ctx context.Context,
		itemID ItemID,
		line string,
		offset int64,
		hasOffset bool,
		offsetSessionID string,
	) error
}

// SubmitIntentStore persists the submit-intent so a restart can read it.
//
// ⚠️ It is a narrow interface on purpose: the pane carrier needs only this, so a
// delivery does not depend on the whole attention store.
type SubmitIntentStore interface {
	// RecordSubmitIntent writes the intent BEFORE the Enter.
	RecordSubmitIntent(
		ctx context.Context,
		itemID ItemID,
		line string,
		offset int64,
		hasOffset bool,
	) error
	// RecordSubmitIntentEnter marks the intent as having sent an Enter for its
	// line, keeping "typed" and "Enter sent" apart in the durable record. It
	// creates the intent when none is recorded yet.
	RecordSubmitIntentEnter(
		ctx context.Context,
		itemID ItemID,
		line string,
		offset int64,
		hasOffset bool,
	) error
	// SubmitIntent reads the intent, or nil when none is recorded.
	SubmitIntent(ctx context.Context, itemID ItemID) (*SubmitIntent, error)
	// ClearSubmitIntent removes the intent once the delivery is confirmed.
	ClearSubmitIntent(ctx context.Context, itemID ItemID) error
}

// submitIntentBucketName is the bucket holding the per-item submit intents.
var submitIntentBucketName = libkv.NewBucketName("attention-submit-intents")
