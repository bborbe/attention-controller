// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The durable submit-intent must be recorded only when a keystroke is actually
// about to go out. Recording it before the composer guard leaves an intent on a
// card the guard refused (no keystroke sent), which the next attempt restores and
// misreads as an ambiguous delivery — so it never types the answer. Pinned after
// the 2026-12-08 review finding.

import (
	"context"
	"encoding/json"
	"errors"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeSubmitIntents records which item ids had an intent written.
type fakeSubmitIntents struct {
	recorded  []string
	recordErr error
	// intent is what SubmitIntent answers (nil: none recorded).
	intent *SubmitIntent
	// enterErr fails RecordSubmitIntentEnter; enters records each Enter mark.
	enterErr error
	enters   []string
}

func (f *fakeSubmitIntents) RecordSubmitIntent(
	_ context.Context,
	itemID ItemID,
	_ string,
	_ int64,
	_ bool,
	_ string,
) error {
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, string(itemID))
	return nil
}

func (f *fakeSubmitIntents) RecordSubmitIntentEnter(
	_ context.Context,
	itemID ItemID,
	_ string,
	_ int64,
	_ bool,
	_ string,
) error {
	if f.enterErr != nil {
		return f.enterErr
	}
	f.enters = append(f.enters, string(itemID))
	return nil
}

func (f *fakeSubmitIntents) SubmitIntent(_ context.Context, _ ItemID) (*SubmitIntent, error) {
	return f.intent, nil
}

func (f *fakeSubmitIntents) ClearSubmitIntent(_ context.Context, _ ItemID) error { return nil }

var _ = Describe("the submit-intent is recorded only after the composer guard", func() {
	const (
		intentSessionID = "11111111-2222-3333-4444-555555555555"
		intentTTY       = "/dev/ttys004"
		intentStoreID   = "abcdef0123456789"
	)
	var (
		ctx        context.Context
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		intents    *fakeSubmitIntents
		carrier    *paneCarrier
		delivery   *PaneDelivery
	)

	BeforeEach(func() {
		ctx = context.Background()
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{intentSessionID: intentTTY},
			entries: map[string]SessionEntry{
				intentSessionID: {
					SessionID:  intentSessionID,
					PID:        4242,
					Entrypoint: "cli",
					CWD:        "/tmp/ws",
				},
			},
			panes:        map[int]Pane{7: {PaneID: 7, TTYName: intentTTY}},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{intentSessionID: 100},
			holds:     map[string]bool{},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		intents = &fakeSubmitIntents{}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			intents:            intents,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		delivery = &PaneDelivery{SessionID: intentSessionID, Pane: 7, StoreItemID: intentStoreID}
	})

	It("records NO intent when the composer guard refuses (no keystroke sent)", func() {
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "half-typed operator draft"

		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(writer.sent).To(BeEmpty())
		Expect(
			intents.recorded,
		).To(BeEmpty(), "a guard refusal must not record a submit-intent")
	})

	It("records the intent when it does type", func() {
		// The transcript proves the line only once the Enter lands.
		writer.onEnter = func() { transcript.holdsAny[intentSessionID] = true }
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(intents.recorded).To(ContainElement(intentStoreID))
	})

	// SC6: failure to persist the submit intent prevents the keystroke — a
	// keystroke with no durable intent loses the evidence of whether Enter was
	// sent if the process dies.
	It("sends NO keystroke when the submit intent cannot be recorded", func() {
		intents.recordErr = errors.New("store unavailable")

		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("no keystroke sent"))
		Expect(writer.sent).To(BeEmpty(),
			"a failed intent write must not be followed by any keystroke")
		Expect(delivery.PendingLine).To(BeEmpty(),
			"nothing was typed, so the in-process marker is cleared")
	})
})

var _ = Describe("the submit-intent keeps typed and Enter sent apart", func() {
	It("reads an old record written before enter_sent existed without failure", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		const id = ItemID("abcdef0123456789")
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"
		// RecordSubmitIntent writes the same shape the old version wrote: the
		// enter_sent fields are omitempty and absent.
		Expect(store.RecordSubmitIntent(ctx, id, line, 50, true, "")).To(Succeed())
		intent, err := store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())
		Expect(intent.Line).To(Equal(line))
		Expect(intent.EnterSent).To(BeFalse(), "an old record carries no Enter")
		Expect(intent.EntersSent).To(BeZero())
		Expect(intent.LastEnterAt).To(BeNil())
	})

	It("records typed without Enter, then marks each Enter separately", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		const id = ItemID("abcdef0123456789")
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"

		Expect(store.RecordSubmitIntent(ctx, id, line, 50, true, "")).To(Succeed())
		intent, err := store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())
		Expect(intent.EnterSent).To(BeFalse(), "typed only — no Enter sent yet")
		Expect(intent.EntersSent).To(BeZero())
		Expect(intent.LastEnterAt).To(BeNil())

		Expect(store.RecordSubmitIntentEnter(ctx, id, "", 0, false, "")).To(Succeed())
		intent, err = store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent.EnterSent).To(BeTrue())
		Expect(intent.EntersSent).To(Equal(1))
		Expect(intent.LastEnterAt).NotTo(BeNil())
		Expect(intent.Line).To(Equal(line), "the typed line is kept")

		Expect(store.RecordSubmitIntentEnter(ctx, id, "", 0, false, "")).To(Succeed())
		intent, err = store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent.EntersSent).To(Equal(2))
	})

	It("records the byte mark's session id, and a pre-change record leaves it empty", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		const id = ItemID("abcdef0123456789")
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"
		// A pre-change record carries no offset session id: it reads as the
		// asker's own file.
		Expect(store.RecordSubmitIntent(ctx, id, line, 50, true, "")).To(Succeed())
		intent, err := store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())
		Expect(intent.OffsetSessionID).To(BeEmpty())

		const cont = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		Expect(store.RecordSubmitIntent(ctx, id, line, 70, true, cont)).To(Succeed())
		intent, err = store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent.OffsetSessionID).To(Equal(cont))
		Expect(intent.Offset).To(Equal(int64(70)))
	})

	It(
		"reads both record forms: an old record without offset_session_id and a new one with it",
		func() {
			ctx := context.Background()
			db, err := libboltkv.OpenTemp(ctx)
			Expect(err).To(BeNil())
			DeferCleanup(func() {
				Expect(db.Close()).To(BeNil())
			})
			store := NewAttentionStore(
				db,
				NewItemIDGenerator(),
				crashLiveChecker{},
				libtime.NewCurrentDateTime(),
				libtime.Duration(15*60*1e9),
			)
			const id = ItemID("abcdef0123456789")
			const line = "Operator answer, via attention board: allow [abcdef0123456789]"

			// An old record: the JSON a pre-change store left (no offset_session_id).
			rawStore := libkv.NewStoreTx[string, json.RawMessage](submitIntentBucketName)
			oldJSON := json.RawMessage(
				`{"line":"` + line + `","offset":50,"has_offset":true,"recorded_at":"2026-12-29T11:00:00Z"}`,
			)
			Expect(db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
				return rawStore.Add(ctx, tx, id.String(), oldJSON)
			})).To(Succeed())

			intent, err := store.SubmitIntent(ctx, id)
			Expect(err).To(BeNil())
			Expect(intent).NotTo(BeNil())
			Expect(
				intent.OffsetSessionID,
			).To(BeEmpty(), "an old record reads as the asker's own file")
			Expect(intent.Offset).To(Equal(int64(50)))
			Expect(intent.Line).To(Equal(line))

			// A new record carries the field; a pre-change reader (a struct without
			// it) still decodes it, because JSON ignores an unknown key.
			Expect(store.RecordSubmitIntent(
				ctx, id, line, 70, true, "66666666-7777-8888-9999-aaaaaaaaaaaa",
			)).To(Succeed())
			var oldShape struct {
				Line      string `json:"line"`
				Offset    int64  `json:"offset"`
				HasOffset bool   `json:"has_offset"`
			}
			Expect(db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
				raw, err := rawStore.Get(ctx, tx, id.String())
				if err != nil {
					return err
				}
				return json.Unmarshal(*raw, &oldShape)
			})).To(Succeed())
			Expect(oldShape.Line).To(Equal(line))
			Expect(oldShape.Offset).To(Equal(int64(70)))
		},
	)

	It(
		"keeps a legacy intent's offset and empty session id when an Enter is recorded with another session id",
		func() {
			ctx := context.Background()
			db, err := libboltkv.OpenTemp(ctx)
			Expect(err).To(BeNil())
			DeferCleanup(func() {
				Expect(db.Close()).To(BeNil())
			})
			store := NewAttentionStore(
				db,
				NewItemIDGenerator(),
				crashLiveChecker{},
				libtime.NewCurrentDateTime(),
				libtime.Duration(15*60*1e9),
			)
			const id = ItemID("abcdef0123456789")
			const line = "Operator answer, via attention board: allow [abcdef0123456789]"
			// A legacy intent: offset recorded, session id empty (the asker's own file).
			Expect(store.RecordSubmitIntent(ctx, id, line, 50, true, "")).To(Succeed())
			// An Enter recorded later with a different session id must not pair the
			// old offset with the new session's file: offset and id stay unchanged.
			Expect(store.RecordSubmitIntentEnter(
				ctx, id, line, 90, true, "66666666-7777-8888-9999-aaaaaaaaaaaa",
			)).To(Succeed())
			intent, err := store.SubmitIntent(ctx, id)
			Expect(err).To(BeNil())
			Expect(intent).NotTo(BeNil())
			Expect(intent.Offset).To(Equal(int64(50)))
			Expect(intent.OffsetSessionID).To(BeEmpty())
			Expect(intent.EnterSent).To(BeTrue())
		},
	)

	It("carries the byte mark's session id through the production store chain", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		rawStore := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		// The chain the factory builds: raw -> notifying -> emitting.
		chain := NewEmittingAttentionStore(
			NewNotifyingAttentionStore(rawStore, NewAttentionChangeNotifier()),
			nil,
			libtime.NewCurrentDateTime(),
		)
		const id = ItemID("abcdef0123456789")
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"
		const cont = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		Expect(chain.RecordSubmitIntent(ctx, id, line, 70, true, cont)).To(Succeed())

		// A fresh store on the same database (a restart) reads the same session id.
		reopened := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		intent, err := reopened.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())
		Expect(intent.OffsetSessionID).To(Equal(cont))
		Expect(intent.Offset).To(Equal(int64(70)))
	})

	It("creates the intent when none is recorded yet", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() {
			Expect(db.Close()).To(BeNil())
		})
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		const id = ItemID("abcdef0123456789")
		const line = "Operator answer, via attention board: allow [abcdef0123456789]"

		Expect(store.RecordSubmitIntentEnter(ctx, id, line, 50, true, "")).To(Succeed())
		intent, err := store.SubmitIntent(ctx, id)
		Expect(err).To(BeNil())
		Expect(intent).NotTo(BeNil())
		Expect(intent.Line).To(Equal(line))
		Expect(intent.Offset).To(Equal(int64(50)))
		Expect(intent.HasOffset).To(BeTrue())
		Expect(intent.RecordedAt.Time().IsZero()).To(BeFalse())
		Expect(intent.EnterSent).To(BeTrue())
		Expect(intent.EntersSent).To(Equal(1))
		Expect(intent.LastEnterAt).NotTo(BeNil())
	})

	It("returns an error when the store is closed", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			crashLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)
		Expect(db.Close()).To(Succeed())
		Expect(store.RecordSubmitIntentEnter(
			ctx, ItemID("abcdef0123456789"), "line", 50, true, "",
		)).NotTo(Succeed())
	})
})
