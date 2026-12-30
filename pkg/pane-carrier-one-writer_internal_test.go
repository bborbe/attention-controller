// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sharedComposer models one session's input box with several writers: typed text
// is appended to whatever the box already holds, and Enter submits all of it as
// one turn. It is safe for concurrent use.
type sharedComposer struct {
	mu    sync.Mutex
	text  string
	turns []string
	// beforeText and afterText, when set, run around a non-Enter write, so a spec
	// can hold two writers at the point where they collide.
	beforeText func()
	afterText  func()
	// enters counts every Enter written, whether it submitted anything or not.
	enters int
	// swallowEnter models a TUI that drops an Enter.
	swallowEnter bool
}

func (s *sharedComposer) write(text string) {
	if text != "\r" && s.beforeText != nil {
		s.beforeText()
	}
	if text != "\r" {
		s.mu.Lock()
		s.text += text
		s.mu.Unlock()
		if s.afterText != nil {
			s.afterText()
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enters++
	if s.text == "" || s.swallowEnter {
		return
	}
	s.turns = append(s.turns, s.text)
	s.text = ""
}

func (s *sharedComposer) read() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text
}

func (s *sharedComposer) submitted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.turns...)
}

// sharedPaneWriter routes a WezTerm pane's writes and reads to the box of the
// session that owns the pane.
type sharedPaneWriter struct {
	*fakePaneWriter
	boxes map[int]*sharedComposer
}

func (w *sharedPaneWriter) SendText(_ context.Context, pane int, text string) error {
	w.boxes[pane].write(text)
	return nil
}

func (w *sharedPaneWriter) ObserveComposer(_ context.Context, pane int) ComposerObservation {
	text := w.boxes[pane].read()
	if text == "" {
		return ComposerObservation{State: ComposerEmpty, Live: true}
	}
	return ComposerObservation{
		State: ComposerBusy, Live: true, Line: text, Rows: []string{text},
	}
}

func (w *sharedPaneWriter) ComposerState(ctx context.Context, pane int) ComposerState {
	return w.ObserveComposer(ctx, pane).State
}

// sharedDtachWriter routes a dtach socket's writes and screen captures to the
// same kind of box.
type sharedDtachWriter struct {
	*fakeDtachWriter
	box *sharedComposer
}

func (w *sharedDtachWriter) DtachSendText(_ context.Context, _, text string) error {
	w.box.write(text)
	return nil
}

func (w *sharedDtachWriter) DtachScreen(_ context.Context, _, _ string) (string, bool) {
	return dtachScreen(w.box.read()), true
}

func (w *sharedDtachWriter) DtachSocketVerify(_ context.Context, _, _ string) bool { return true }

// sharedTranscript reads the submitted turns back, so a delivery is proven only
// by a turn that really was submitted.
type sharedTranscript struct {
	*fakeTranscriptReader
	boxes map[string]*sharedComposer
	// wideOnly models a turn further back than the narrow tail: only a search
	// from a byte mark finds it.
	wideOnly bool
}

func (t *sharedTranscript) HoldsLine(sessionID, line string, since *int64) bool {
	if t.wideOnly && since == nil {
		return false
	}
	for _, turn := range t.boxes[sessionID].submitted() {
		if strings.Contains(turn, line) {
			return true
		}
	}
	return false
}

// HoldsLineAcrossContinuation keeps the shared transcript's own proof on the
// continuation path: the embedded fake would otherwise answer from its maps.
func (t *sharedTranscript) HoldsLineAcrossContinuation(
	sessionID, line string, since *int64, _ string, _ time.Time,
) bool {
	return t.HoldsLine(sessionID, line, since)
}

// meet returns a hook that holds the first caller until a second caller arrives,
// or until peerDone reports that the second delivery returned without writing.
func meet(peerDone <-chan struct{}) func() {
	var once sync.Once
	var mu sync.Mutex
	arrived := 0
	both := make(chan struct{})
	return func() {
		mu.Lock()
		arrived++
		if arrived == 2 {
			once.Do(func() { close(both) })
		}
		mu.Unlock()
		select {
		case <-both:
		case <-peerDone:
		case <-time.After(5 * time.Second):
		}
	}
}

var _ = Describe("one delivery at a time per session", func() {
	const (
		sessionA = "11111111-2222-3333-4444-555555555555"
		sessionB = "66666666-7777-8888-9999-000000000000"
		ttyA     = "/dev/ttys004"
		ttyB     = "/dev/ttys005"
		storeID  = "abcdef0123456789"
		gateLine = "attention gate: e9c57df5a8b817bf79b724cf8e9db6f8: manager loop lapsed"
		answer   = "Operator answer, via attention board: allow [" + storeID + "]"
	)

	var (
		ctx     context.Context
		boxA    *sharedComposer
		boxB    *sharedComposer
		base    *fakePaneWriter
		reader  *sharedTranscript
		carrier *paneCarrier
	)

	newCarrier := func(writer PaneTextWriter) *paneCarrier {
		return &paneCarrier{
			writer:          writer,
			transcripts:     reader,
			submitWaitPolls: 3,
			submitAttempts:  2,
		}
	}

	// overlap starts the answer and the gate line together, first the one named
	// first, and returns both verdicts once both deliveries are over.
	overlap := func(answerFirst bool) (DeliveryVerdict, DeliveryVerdict) {
		sendAnswer := func() DeliveryVerdict {
			verdict, _ := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: sessionA, StoreItemID: storeID}, "allow", false,
			)
			return verdict
		}
		sendGate := func() DeliveryVerdict {
			verdict, _ := carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: sessionA}, gateLine, true,
			)
			return verdict
		}
		first, second := sendAnswer, sendGate
		if !answerFirst {
			first, second = sendGate, sendAnswer
		}
		secondDone := make(chan struct{})
		started := make(chan struct{})
		meetBefore, meetAfter := meet(secondDone), meet(secondDone)
		var startOnce sync.Once
		boxA.beforeText = func() {
			startOnce.Do(func() { close(started) })
			meetBefore()
		}
		boxA.afterText = meetAfter
		var firstVerdict, secondVerdict DeliveryVerdict
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			firstVerdict = first()
		}()
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			defer close(secondDone)
			<-started
			secondVerdict = second()
		}()
		wg.Wait()
		boxA.beforeText, boxA.afterText = nil, nil
		if answerFirst {
			return firstVerdict, secondVerdict
		}
		return secondVerdict, firstVerdict
	}

	// settle repeats whichever delivery did not go through, as the jobs do on
	// their next pass.
	settle := func(answerVerdict, gateVerdict DeliveryVerdict) {
		if answerVerdict != DeliveryOK {
			answerVerdict, _ = carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: sessionA, StoreItemID: storeID}, "allow", false,
			)
		}
		if gateVerdict != DeliveryOK {
			gateVerdict, _ = carrier.TypeIntoPane(
				ctx, &PaneDelivery{SessionID: sessionA}, gateLine, true,
			)
		}
		Expect(answerVerdict).To(Equal(DeliveryOK))
		Expect(gateVerdict).To(Equal(DeliveryOK))
	}

	BeforeEach(func() {
		ctx = context.Background()
		boxA = &sharedComposer{}
		boxB = &sharedComposer{}
		base = &fakePaneWriter{
			sessionTTY: map[string]string{sessionA: ttyA, sessionB: ttyB},
			entries: map[string]SessionEntry{
				sessionA: {SessionID: sessionA, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
				sessionB: {SessionID: sessionB, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{
				7: {PaneID: 7, TTYName: ttyA},
				8: {PaneID: 8, TTYName: ttyB},
			},
		}
		reader = &sharedTranscript{
			fakeTranscriptReader: &fakeTranscriptReader{
				offsets: map[string]int64{sessionA: 100, sessionB: 100},
			},
			boxes: map[string]*sharedComposer{sessionA: boxA, sessionB: boxB},
		}
	})

	DescribeTable("submits an overlapping answer and gate line as two turns in a pane",
		func(answerFirst bool) {
			carrier = newCarrier(&sharedPaneWriter{
				fakePaneWriter: base, boxes: map[int]*sharedComposer{7: boxA, 8: boxB},
			})
			settle(overlap(answerFirst))
			Expect(boxA.submitted()).To(ConsistOf(answer, gateLine))
			Expect(boxA.read()).To(BeEmpty())
		},
		Entry("the answer types first", true),
		Entry("the gate line types first", false),
	)

	DescribeTable("submits an overlapping answer and gate line as two turns through dtach",
		func(answerFirst bool) {
			base.panes = map[int]Pane{}
			base.sessionPanes = map[string]SessionPaneResult{
				sessionA: {Found: false, Reason: "no-pane"},
			}
			carrier = newCarrier(&sharedDtachWriter{
				fakeDtachWriter: &fakeDtachWriter{
					fakePaneWriter: base,
					sockets:        map[string]string{sessionA: "/tmp/a.sock"},
					statuses:       map[string]string{sessionA: "idle"},
				},
				box: boxA,
			})
			settle(overlap(answerFirst))
			Expect(boxA.submitted()).To(ConsistOf(answer, gateLine))
			Expect(boxA.read()).To(BeEmpty())
		},
		Entry("the answer types first", true),
		Entry("the gate line types first", false),
	)

	Describe("while one delivery holds a session", func() {
		var release func()

		BeforeEach(func() {
			carrier = newCarrier(&sharedPaneWriter{
				fakePaneWriter: base, boxes: map[int]*sharedComposer{7: boxA, 8: boxB},
			})
			var ok bool
			release, ok = carrier.AcquireTyping(ctx, sessionA)
			Expect(ok).To(BeTrue())
		})

		It("types nothing, reports busy and leaves the delivery unchanged", func() {
			delivery := &PaneDelivery{SessionID: sessionA, StoreItemID: storeID}
			before := *delivery
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryBusy))
			Expect(verdict.Validate(ctx)).To(Succeed())
			Expect(isUncertainDelivery(reason)).To(BeFalse())
			Expect(*delivery).To(Equal(before))
			Expect(boxA.read()).To(BeEmpty())

			release()
			verdict, _ = carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(boxA.submitted()).To(Equal([]string{answer}))
		})

		It("still delivers to another session", func() {
			verdict, _ := carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: sessionB},
				gateLine,
				true,
			)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(boxB.submitted()).To(Equal([]string{gateLine}))
		})

		It("keeps the turn of the next holder when a release runs twice", func() {
			release()
			_, ok := carrier.AcquireTyping(ctx, sessionA)
			Expect(ok).To(BeTrue())
			release()
			_, ok = carrier.AcquireTyping(ctx, sessionA)
			Expect(ok).To(BeFalse())
		})
	})

	It("types no line between the keys of a menu answer", func() {
		writer := &menuPaneWriter{
			sharedPaneWriter: &sharedPaneWriter{
				fakePaneWriter: base, boxes: map[int]*sharedComposer{7: boxA, 8: boxB},
			},
			open: true,
		}
		carrier = newCarrier(writer)
		var during DeliveryVerdict
		writer.onKey = func() {
			writer.onKey = nil
			during, _ = carrier.TypeIntoPane(
				ctx,
				&PaneDelivery{SessionID: sessionA},
				gateLine,
				true,
			)
		}
		job, ok := NewMenuAnswerJob(
			menuStoreStub{}, carrier, writer, time.Hour, WithMenuAnswerTimings(0, 2),
		).(*menuAnswerJob)
		Expect(ok).To(BeTrue())
		item := Item{
			ItemID:      storeID,
			LivenessRef: LivenessRef("session:" + sessionA),
			Answer:      &Answer{Kind: OptionAnswerKind, Value: "Yes"},
		}
		job.deliver(ctx, item, []MenuQuestion{{Labels: []string{"Yes", "No"}}})

		Expect(during).To(Equal(DeliveryBusy))
		Expect(writer.keys).To(Equal([]string{"1"}))
		verdict, _ := carrier.TypeIntoPane(ctx, &PaneDelivery{SessionID: sessionA}, gateLine, true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(boxA.submitted()).To(Equal([]string{gateLine}))
	})
})

// menuPaneWriter shows an open menu until its first key, then an empty composer.
type menuPaneWriter struct {
	*sharedPaneWriter
	open  bool
	keys  []string
	onKey func()
}

func (w *menuPaneWriter) Text(_ context.Context, _ int) (string, bool) {
	if w.open {
		return "pick one\nEnter to select", true
	}
	return "working\n", true
}

func (w *menuPaneWriter) SendText(ctx context.Context, pane int, text string) error {
	if !w.open {
		return w.sharedPaneWriter.SendText(ctx, pane, text)
	}
	if w.onKey != nil {
		w.onKey()
	}
	w.keys = append(w.keys, text)
	w.open = false
	return nil
}

// menuStoreStub is the part of the store a delivered menu answer writes to.
type menuStoreStub struct{ AttentionStore }

func (menuStoreStub) RecordAttemptWithReason(
	_ context.Context,
	_ ItemID,
	_ string,
	_ DeliveryOutcome,
	_, _ string,
) (*DeliveryAttempt, error) {
	return &DeliveryAttempt{}, nil
}

func (menuStoreStub) SettleAnswer(_ context.Context, _ ItemID) (*Item, error) {
	return &Item{}, nil
}
