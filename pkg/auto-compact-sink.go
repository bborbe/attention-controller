// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// AutoCompactSink starts and cancels the automatic compaction of a crossing
// session.
//
// ⚠️ It raises NO card. The crossing used to push a `compact:<session>` card
// that asked the operator to run the trio and did nothing on a dismissal; the
// compact job now runs the trio itself from the book entry this sink writes.
// A failure is reported by the compact job's failure notifier (SC4), so a
// successful compaction leaves no card anywhere.
type AutoCompactSink struct {
	book *AutoCompactBook
}

// NewAutoCompactSink creates the crossing sink over the auto-compact book.
func NewAutoCompactSink(book *AutoCompactBook) ContextCrossingSink {
	return &AutoCompactSink{book: book}
}

// Raise enqueues the session for automatic compaction.
func (s *AutoCompactSink) Raise(ctx context.Context, record ContextCrossingRecord) error {
	return s.book.Enqueue(ctx, record.SessionID)
}

// Rearm clears a pending compaction when the crossing ended (a real
// sub-threshold reading), so a session that dropped below the threshold is not
// compacted for a crossing that is over.
func (s *AutoCompactSink) Rearm(ctx context.Context, sessionID string) error {
	return s.book.Clear(ctx, sessionID)
}

// Compile-time guard: the sink must satisfy the job's own interface.
var _ ContextCrossingSink = (*AutoCompactSink)(nil)
