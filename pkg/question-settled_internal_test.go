// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("question cards settled by the transcript", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		question  = "Which way forward with the restart?"
		askInput  = `{"questions":[{"question":"Which way forward with the restart?",` +
			`"header":"Topic manager","multiSelect":false,` +
			`"options":[{"label":"Wait"},{"label":"Retry"}]}]}`
	)

	questionEventAt := func(itemID string, ask time.Time) EventIngestRecord {
		ts := float64(ask.UnixNano()) / float64(time.Second)
		return EventIngestRecord{
			ItemID:    itemID,
			SessionID: sessionID,
			Kind:      "question",
			TS:        &ts,
			Open:      true,
			Detail:    question,
			Raw:       []byte(`{}`),
		}
	}

	headlessRecord := SessionRecord{
		SessionID:   sessionID,
		SessionType: HeadlessSessionRecordSessionType,
	}

	refusedTranscript := func(ask time.Time) []string {
		return []string{
			toolUseLineAt(
				"tu-q", "AskUserQuestion", askInput, ask.Add(-300*time.Millisecond),
			),
			toolResultLine("tu-q"),
		}
	}

	It("does not create a card for a menu the guard refused", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", refusedTranscript(ask)...)
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-refused", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(BeEmpty())
	})

	It("does not create a card even when the session record still names the question open", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(sessionID, "", refusedTranscript(ask)...)
		opened := libtime.DateTime(ask.Add(-time.Second))
		reader := &gateTestRecordReader{
			found: true,
			record: SessionRecord{
				SessionID:   sessionID,
				SessionType: TabSessionRecordSessionType,
				Question: &SessionRecordQuestion{
					ID:       "dedup-question-refused",
					Kind:     ChoiceSessionRecordQuestionKind,
					OpenedAt: &opened,
				},
			},
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(reader),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-refused", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(BeEmpty())
	})

	It("creates the card for a menu that really opened", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt(
				"tu-q", "AskUserQuestion", askInput, ask.Add(-300*time.Millisecond),
			),
		)
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-open", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(string(items[0].Payload)).To(Equal(question))
	})

	It("keeps the card when the transcript cannot be read", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := &fixedTranscriptLocator{
			path: filepath.Join(GinkgoT().TempDir(), "missing.jsonl"),
		}
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-unreadable", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})

	It("keeps the card when only an earlier identical ask is settled", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		ask := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt(
				"tu-old", "AskUserQuestion", askInput, ask.Add(-30*time.Second),
			),
			toolResultLine("tu-old"),
			toolUseLineAt(
				"tu-q", "AskUserQuestion", askInput, ask.Add(-300*time.Millisecond),
			),
		)
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-earlier", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})

	It("does not create a card when the refusal result lands inside the settle window", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		oldWindow, oldPoll := questionRefusalSettleWindow, questionRefusalPollInterval
		questionRefusalSettleWindow = 400 * time.Millisecond
		questionRefusalPollInterval = 20 * time.Millisecond
		DeferCleanup(func() {
			questionRefusalSettleWindow = oldWindow
			questionRefusalPollInterval = oldPoll
		})
		ask := time.Now()
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt(
				"tu-q", "AskUserQuestion", askInput, ask.Add(-100*time.Millisecond),
			),
		)
		go func() {
			time.Sleep(80 * time.Millisecond)
			file, err := os.OpenFile(locator.path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return
			}
			_, _ = file.WriteString(toolResultLine("tu-q") + "\n")
			if closeErr := file.Close(); closeErr != nil {
				return
			}
		}()
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-race", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(BeEmpty())
	})

	It("creates the card when the menu stays open past the settle window", func() {
		store, _, cleanup := gateTestStore()
		defer cleanup()
		oldWindow, oldPoll := questionRefusalSettleWindow, questionRefusalPollInterval
		questionRefusalSettleWindow = 120 * time.Millisecond
		questionRefusalPollInterval = 20 * time.Millisecond
		DeferCleanup(func() {
			questionRefusalSettleWindow = oldWindow
			questionRefusalPollInterval = oldPoll
		})
		ask := time.Now()
		locator := writeGateTranscript(
			sessionID, "",
			toolUseLineAt(
				"tu-q", "AskUserQuestion", askInput, ask.Add(-100*time.Millisecond),
			),
		)
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestTranscriptLocator(locator),
			WithEventIngestSessionRecordReader(
				&gateTestRecordReader{found: true, record: headlessRecord},
			),
		)
		ctx := context.Background()
		Expect(sink.Open(ctx, questionEventAt("dedup-question-still-open", ask))).To(Succeed())

		items, err := store.ReadBoard(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
	})
})
