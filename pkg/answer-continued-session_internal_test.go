// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"testing"
	"time"
)

// carrierForContinuation builds a fake pane writer with one pane holding the
// asker's session on a dtach-like tty and an empty composer.
func carrierForContinuation(
	t *testing.T,
	root string,
	session string,
	pane int,
) (*fakePaneWriter, *paneCarrier) {
	t.Helper()
	writer := &fakePaneWriter{
		sessionTTY:   map[string]string{session: "/dev/ttys099"},
		entries:      map[string]SessionEntry{session: {SessionID: session, PID: 4242, Entrypoint: "cli"}},
		panes:        map[int]Pane{pane: {PaneID: pane, TTYName: "/dev/ttys099"}},
		composer:     map[int]ComposerState{pane: ComposerEmpty},
		composerLine: map[int]string{},
	}
	carrier, ok := NewPaneCarrier(writer, NewTranscriptReader(root), nil, nil).(*paneCarrier)
	if !ok {
		t.Fatal("NewPaneCarrier did not build the concrete carrier")
	}
	carrier.submitPollInterval = 0
	carrier.submitWaitPolls = 1
	carrier.submitAttempts = 1
	return writer, carrier
}

// TestAnswerProvenInContinuedSessionIsConfirmedAndTypedOnce is the
// failing-before reproduction of the 2026-12-29 loss: the asking session
// continued in a new session id, the typed answer lands in the continued
// session's transcript, and the carrier must confirm it on Enter attempt 1
// instead of abandoning as "delivery uncertain".
func TestAnswerProvenInContinuedSessionIsConfirmedAndTypedOnce(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	const (
		asker = "11111111-2222-3333-4444-555555555555"
		cont  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		pane  = 7
	)
	answerAt := time.Date(2026, 12, 29, 11, 25, 30, 0, time.UTC)
	t0 := time.Date(2026, 12, 29, 11, 24, 24, 0, time.UTC)
	writeTranscriptFile(t, root, asker, continuationLine(t0, asker, cont))
	contPath := writeTranscriptFile(t, root, cont, timedUserLine(t0.Add(-30*time.Minute), "copied history"))

	writer, carrier := carrierForContinuation(t, root, asker, pane)
	delivery := &PaneDelivery{
		SessionID:   asker,
		Pane:        pane,
		StoreItemID: "abcdef0123456789",
		AnswerStamp: answerAt.Format(time.RFC3339),
	}
	line := carrier.renderLine(delivery, "allow", false)

	// The harness writes the typed line into the CONTINUED session's transcript
	// when the Enter is accepted (the mid-turn queue enqueue).
	writer.onEnter = func() {
		appendTranscriptFile(t, contPath, queueEnqueueLine(answerAt.Add(44*time.Second), line))
	}

	verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

	if verdict != DeliveryOK || !strings.Contains(reason, "submitted") {
		t.Fatalf("verdict=%s reason=%q, want delivered on the continued session's transcript", verdict, reason)
	}
	if got := nonEnterSends(writer.sent); got != 1 {
		t.Fatalf("typed the answer %d times, want exactly 1", got)
	}
}

// TestAnswerMissingFromEveryTranscriptIsNeverReportedDelivered is the negative
// control: an answer that is in no transcript must never come back as
// delivered, however many sessions the chain holds.
func TestAnswerMissingFromEveryTranscriptIsNeverReportedDelivered(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	const (
		asker = "11111111-2222-3333-4444-555555555555"
		cont  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		pane  = 7
	)
	answerAt := time.Date(2026, 12, 29, 11, 25, 30, 0, time.UTC)
	t0 := time.Date(2026, 12, 29, 11, 24, 24, 0, time.UTC)
	writeTranscriptFile(t, root, asker, continuationLine(t0, asker, cont))
	writeTranscriptFile(t, root, cont, timedUserLine(answerAt.Add(time.Minute), "unrelated output"))

	writer, carrier := carrierForContinuation(t, root, asker, pane)
	delivery := &PaneDelivery{
		SessionID:   asker,
		Pane:        pane,
		StoreItemID: "abcdef0123456789",
		AnswerStamp: answerAt.Format(time.RFC3339),
	}

	verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

	if verdict == DeliveryOK {
		t.Fatalf("an answer in no transcript was reported delivered: %q", reason)
	}
	if verdict != DeliveryRetry || !strings.Contains(reason, "delivery uncertain") {
		t.Fatalf("verdict=%s reason=%q, want a retryable delivery-uncertain", verdict, reason)
	}
	if got := nonEnterSends(writer.sent); got != 1 {
		t.Fatalf("typed the answer %d times, want exactly 1", got)
	}
}

// TestAnswerAlreadyInContinuedTranscriptIsNotTypedASecondTime is the
// no-second-typing spec: a fresh carrier (no in-process pending marker) must
// find the line in the continued transcript and type nothing.
func TestAnswerAlreadyInContinuedTranscriptIsNotTypedASecondTime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	const (
		asker = "11111111-2222-3333-4444-555555555555"
		cont  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		pane  = 7
	)
	answerAt := time.Date(2026, 12, 29, 11, 25, 30, 0, time.UTC)
	t0 := time.Date(2026, 12, 29, 11, 24, 24, 0, time.UTC)
	delivery := &PaneDelivery{
		SessionID:   asker,
		Pane:        pane,
		StoreItemID: "abcdef0123456789",
		AnswerStamp: answerAt.Format(time.RFC3339),
	}
	line := "Operator answer, via attention board: allow [abcdef0123456789 @ " +
		answerAt.Format(time.RFC3339) + "]"

	writeTranscriptFile(t, root, asker, continuationLine(t0, asker, cont))
	writeTranscriptFile(t, root, cont, queueEnqueueLine(answerAt.Add(44*time.Second), line))

	writer, carrier := carrierForContinuation(t, root, asker, pane)

	verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

	if verdict != DeliveryOK || !strings.Contains(reason, "already delivered") {
		t.Fatalf("verdict=%s reason=%q, want already delivered from the continued transcript", verdict, reason)
	}
	if got := nonEnterSends(writer.sent); got != 0 {
		t.Fatalf("typed the answer %d times although the continued transcript holds it, want 0", got)
	}
}

// TestOldByteMarkIsNotAppliedToTheContinuedTranscript covers the byte-mark rule:
// a mark read from the old file stays on the old file; when the session
// continued since the mark, the lag comparison does not apply it to the new
// file. A mark read from the continued file is compared with that file.
func TestOldByteMarkIsNotAppliedToTheContinuedTranscript(t *testing.T) {
	root := t.TempDir()
	const (
		asker = "11111111-2222-3333-4444-555555555555"
		cont  = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		pane  = 7
	)
	t0 := time.Date(2026, 12, 29, 11, 24, 24, 0, time.UTC)
	writeTranscriptFile(t, root, asker, continuationLine(t0, asker, cont))
	writeTranscriptFile(t, root, cont, timedUserLine(t0.Add(time.Minute), "output"))

	_, carrier := carrierForContinuation(t, root, asker, pane)

	// A mark read from the asker's own file is compared only with that file: the
	// session continued since the mark, so the old offset is never applied to the
	// new file (the transcript has moved on).
	delivery := &PaneDelivery{
		SessionID:          asker,
		PendingAt:          10,
		HasPendingAt:       true,
		PendingAtSessionID: asker,
	}
	if carrier.transcriptBehind(delivery) {
		t.Fatal("an old-file mark must not be compared with the continued transcript")
	}

	// A mark read from the continued file is compared with the continued file.
	mark := carrier.transcriptMark(asker)
	if !mark.HasOffset || mark.SessionID != cont {
		t.Fatalf("transcriptMark = %+v, want the continued file's mark", mark)
	}
	delivery.PendingAt = mark.Offset - 10
	delivery.PendingAtSessionID = cont
	if !carrier.transcriptBehind(delivery) {
		t.Fatal("a mark from the continued file 10 bytes back must still be behind the lag window")
	}
}
