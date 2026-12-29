// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// PaneTypedLine is the durable record of the last line the carrier typed into
// one pane.
//
// ⚠️ It is the pane-keyed sibling of SubmitIntent. That one is keyed by item, so
// it can only recover the item's own line on that item's next attempt; a wake
// line stranded in a composer has to be recognisable by ANY later delivery to
// the same pane. Without this record a restart loses the in-process `typed` map
// and every wake to that pane is refused as foreign text until an operator
// clears the composer by hand.
type PaneTypedLine struct {
	// SessionID is the session the line was typed for.
	SessionID string `json:"session_id"`
	// Line is the exact text the carrier typed.
	Line string `json:"line"`
	// Bare reports a line typed without the delivery marker.
	Bare bool `json:"bare"`
	// At is the transcript byte mark taken before the line was typed.
	At int64 `json:"at"`
	// HasAt reports whether At is meaningful.
	HasAt bool `json:"has_at"`
	// AtSessionID is the session whose transcript file At was read from. Empty
	// for a record written before this field existed — read as the session's own
	// file.
	AtSessionID string `json:"at_session_id,omitempty"`
	// AtTime is when the byte mark At was taken. Empty for a record written
	// before this field existed — such a mark from another file is treated as
	// past the wait bound, so it never waits without end.
	AtTime *libtime.DateTime `json:"at_time,omitempty"`
	// StoreItemID is the card the line was typed for; empty for a wake line or
	// a record written before this field existed.
	StoreItemID string `json:"store_item_id,omitempty"`
	// AnswerID is the answer generation the line was typed for.
	AnswerID AnswerID `json:"answer_id,omitempty"`
	// EnterSent reports that an Enter was sent for the recorded line.
	EnterSent bool `json:"enter_sent,omitempty"`
	// EntersSent counts the Enters sent for the recorded line.
	EntersSent int `json:"enters_sent,omitempty"`
	// LastEnterAt is when the last Enter was sent for the recorded line.
	LastEnterAt *libtime.DateTime `json:"last_enter_at,omitempty"`
	// Earlier holds the lines typed into the pane before this one and not proven
	// submitted, newest first, so lines joined in one composer stay recognisable.
	Earlier []PaneTypedLine `json:"earlier,omitempty"`
	// JoinEntered reports that the one Enter for the joined lines was sent.
	JoinEntered bool `json:"join_entered,omitempty"`
}

// PaneTypedLineStore persists the per-pane typed line so a restart can restore
// it. Narrow on purpose, exactly like SubmitIntentStore: the carrier needs only
// this, so a delivery does not depend on the whole attention store.
type PaneTypedLineStore interface {
	// RecordTypedLine writes the line about to be typed into the pane.
	RecordTypedLine(ctx context.Context, pane int, line PaneTypedLine) error
	// TypedLines returns every recorded pane line, keyed by pane.
	TypedLines(ctx context.Context) (map[int]PaneTypedLine, error)
	// ClearTypedLine removes the record once that line is proven submitted.
	ClearTypedLine(ctx context.Context, pane int) error
}

// paneTypedLineBucketName is the bucket holding the per-pane typed lines.
var paneTypedLineBucketName = libkv.NewBucketName("attention-pane-typed-lines")
