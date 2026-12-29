// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ⚠️ These specs use the REAL store on purpose. The carrier types nothing when it
// cannot store what it is about to type, and only the real store refuses an empty
// key: with a fake one, a line without a card id looked deliverable while no such
// line was ever typed.
var _ = Describe("a line that belongs to no single card", func() {
	const (
		manager = "11111111-2222-3333-4444-555555555555"
		worker  = "66666666-7777-8888-9999-000000000000"
		tty     = "/dev/ttys004"
		line    = "attention gate: two cards wait"
	)

	var (
		ctx     context.Context
		store   AttentionStore
		box     *sharedComposer
		base    *fakePaneWriter
		reader  *sharedTranscript
		carrier *paneCarrier
	)

	useRoute := func(pane bool) {
		var writer PaneTextWriter = &sharedPaneWriter{
			fakePaneWriter: base, boxes: map[int]*sharedComposer{7: box},
		}
		if !pane {
			base.panes = map[int]Pane{}
			base.sessionPanes = map[string]SessionPaneResult{
				manager: {Found: false, Reason: "no-pane"},
			}
			writer = &sharedDtachWriter{
				fakeDtachWriter: &fakeDtachWriter{
					fakePaneWriter: base,
					sockets:        map[string]string{manager: "/tmp/a.sock"},
					statuses:       map[string]string{manager: "idle"},
				},
				box: box,
			}
		}
		carrier = &paneCarrier{
			writer:          writer,
			transcripts:     reader,
			intents:         store,
			typedLines:      store,
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		// The same chain main.go builds: a decorator that drops a call would hide
		// the store's answer from the carrier.
		store = NewEmittingAttentionStore(
			NewNotifyingAttentionStore(
				NewAttentionStore(
					db, NewItemIDGenerator(), crashLiveChecker{}, libtime.NewCurrentDateTime(),
					libtime.Duration(15*60*1e9),
				),
				NewAttentionChangeNotifier(),
			),
			&typingTestSink{}, libtime.NewCurrentDateTime(),
		)
		box = &sharedComposer{}
		base = &fakePaneWriter{
			sessionTTY: map[string]string{manager: tty},
			entries: map[string]SessionEntry{
				manager: {SessionID: manager, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{7: {PaneID: 7, TTYName: tty}},
		}
		reader = &sharedTranscript{
			fakeTranscriptReader: &fakeTranscriptReader{offsets: map[string]int64{manager: 100}},
			boxes:                map[string]*sharedComposer{manager: box},
		}
	})

	DescribeTable("is typed and submitted once", func(pane bool) {
		useRoute(pane)
		verdict, reason := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: manager}, line, true)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(box.submitted()).To(Equal([]string{line}))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("is submitted after a restart when its Enter never went out", func(pane bool) {
		useRoute(pane)
		key := 7
		if !pane {
			key = dtachTypedKey(manager)
		}
		carrier.rememberTyped(ctx, key, typedLine{
			sessionID: manager, line: line, bare: true, at: 100, hasAt: true,
		})
		box.text = line
		useRoute(pane)
		verdict, reason := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: manager}, line, true)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(box.submitted()).To(Equal([]string{line}))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("is not typed again after a restart when it already reached the session",
		func(pane bool) {
			useRoute(pane)
			key := 7
			if !pane {
				key = dtachTypedKey(manager)
			}
			// Typed and submitted, but the process ended before it saw the proof.
			carrier.rememberTyped(ctx, key, typedLine{
				sessionID: manager, line: line, bare: true, at: 100, hasAt: true,
			})
			box.turns = []string{line}
			reader.wideOnly = true
			useRoute(pane)
			verdict, reason := carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: manager},
				line,
				true,
			)
			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(box.submitted()).To(Equal([]string{line}))
		},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("waits inside the bound and is uncertain past it when the session continued",
		func(pane bool) {
			useRoute(pane)
			key := 7
			if !pane {
				key = dtachTypedKey(manager)
			}
			recordAt := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
			now := recordAt
			reader.markSessionID = map[string]string{
				manager: "77777777-8888-9999-aaaa-bbbbbbbbbbbb",
			}
			at := libtime.DateTime(recordAt)
			typedStore := &fakePaneTypedLineStore{lines: map[int]PaneTypedLine{
				key: {
					SessionID: manager, Line: line, Bare: true, At: 100, HasAt: true,
					AtSessionID: manager, AtTime: &at,
				},
			}}
			carrier.typedLines = typedStore
			carrier.now = func() time.Time { return now }

			now = recordAt.Add(time.Second)
			verdict, reason := carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: manager},
				line,
				true,
			)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("transcript still behind — waiting"))
			Expect(box.read()).To(BeEmpty(), "nothing typed")
			Expect(box.submitted()).To(BeEmpty())

			now = recordAt.Add(AttentionDeliveryBound + time.Second)
			verdict, reason = carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: manager},
				line,
				true,
			)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(box.read()).To(BeEmpty(), "nothing typed")
			Expect(typedStore.lines).NotTo(HaveKey(key), "the record is cleared")

			const next = "attention gate: one card waits"
			verdict, reason = carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: manager},
				next,
				true,
			)
			Expect(verdict).To(Equal(DeliveryOK), reason)
			Expect(box.submitted()).To(Equal([]string{next}))
		},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("is not typed when its record cannot be stored", func(pane bool) {
		useRoute(pane)
		carrier.typedLines = &fakePaneTypedLineStore{err: context.DeadlineExceeded}
		verdict, reason := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: manager}, line, true)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring(unrecordedLineMarker))
		Expect(box.read()).To(BeEmpty())
		Expect(box.submitted()).To(BeEmpty())
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	It("is recorded in one write that keeps the line typed before it", func() {
		useRoute(true)
		lines := &fakePaneTypedLineStore{}
		carrier.typedLines = lines
		carrier.rememberTyped(ctx, 7, typedLine{
			sessionID: manager, line: "allow", storeItemID: "aaaaaaaaaaaaaaaa",
		})
		lines.recorded = nil

		Expect(carrier.recordBeforeTyping(
			ctx, 7, typedLine{sessionID: manager, line: line, bare: true},
		)).To(Succeed())
		Expect(lines.recorded).To(HaveLen(1))
		Expect(lines.lines[7].Line).To(Equal(line))
		Expect(lines.lines[7].Earlier).To(HaveLen(1))
		Expect(lines.lines[7].Earlier[0].Line).To(Equal("allow"))
	})

	It("leaves the previous record in place when its own cannot be stored", func() {
		useRoute(true)
		lines := &fakePaneTypedLineStore{}
		carrier.typedLines = lines
		carrier.rememberTyped(ctx, 7, typedLine{sessionID: manager, line: "before", bare: true})
		lines.err = context.DeadlineExceeded

		Expect(carrier.recordBeforeTyping(
			ctx, 7, typedLine{sessionID: manager, line: line, bare: true},
		)).NotTo(Succeed())
		Expect(carrier.typed[7].line).To(Equal("before"))
		Expect(lines.lines[7].Line).To(Equal("before"))
	})

	It("reaches the manager as one wake for two cards", func() {
		useRoute(true)
		items := make([]Item, 0, 2)
		for _, key := range []string{"first", "second"} {
			item, err := store.Push(ctx, PushRequest{
				ProducerID: worker, ProducerKind: SessionProducerKind,
				LivenessRef: LivenessRef("session:" + worker), DedupKey: DedupKey(key),
				InterruptClass: "approve", Payload: Payload(key + "?"),
				AnswerMechanism: MessageAnswerMechanism,
			})
			Expect(err).To(BeNil())
			items = append(items, *item)
		}
		pass := &wakePass{
			ctx: ctx,
			job: &managerWakeJob{
				store: store, carrier: carrier, sink: &typingTestSink{}, parks: map[string]string{},
				emitted: map[string]map[ItemID]libtime.DateTime{},
			},
			items: items,
			now:   libtime.NewCurrentDateTime().Now(),
		}
		typed, parked, reason := pass.typeBatch(manager, &managerWakeBatch{items: items}, nil)
		Expect(parked).To(BeFalse(), reason)
		Expect(typed).To(HaveLen(2))
		Expect(box.submitted()).To(HaveLen(1))
		for _, item := range items {
			Expect(box.submitted()[0]).To(ContainSubstring(string(item.ItemID)))
		}
	})

	It("still types no answer whose submit intent cannot be stored", func() {
		useRoute(true)
		carrier.intents = &fakeSubmitIntents{recordErr: context.DeadlineExceeded}
		verdict, _ := carrier.TypeIntoPane(
			ctx, &PaneDelivery{SessionID: manager, StoreItemID: "aaaaaaaaaaaaaaaa"}, "allow", false,
		)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(box.read()).To(BeEmpty())
		Expect(box.submitted()).To(BeEmpty())
	})

	It("reaches the manager as a gate transition and is not kept for another pass", func() {
		useRoute(true)
		sink := &typingTestSink{}
		pass := &wakePass{
			ctx: ctx,
			job: &managerWakeJob{carrier: carrier, sink: sink, parks: map[string]string{}},
			items: Items{{
				ItemID: "0123456789abcdef0123456789abcdef", ProducerID: worker,
				LivenessRef: "session:" + worker,
			}},
			now: libtime.NewCurrentDateTime().Now(),
		}
		pass.typeGateRecords(manager, nil, []ManagerGateRecord{{
			Kind: ManagerGateRecordNewGate, Session: worker, Label: "worker", Detail: "5 minutes",
		}})
		Expect(box.submitted()).To(Equal([]string{
			"attention gate: 0123456789abcdef0123456789abcdef (worker): 5 minutes",
		}))
		Expect(sink.emissions).To(HaveLen(1))
		Expect(pass.job.deferredGates).To(BeEmpty())
	})
})
