// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"sync"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// blockingSink is the raw store sink the release arm posts through. Open
// signals that the poster has entered it and then blocks on gate, so a spec can
// land an ingest Close strictly between the hold's Claim and its FinishClaim.
type blockingSink struct {
	mutex         sync.Mutex
	opened        []string
	closed        []string
	started       chan string
	gate          chan struct{}
	openErr       error
	closeErr      error
	closeFailures int
}

func newBlockingSink() *blockingSink {
	return &blockingSink{
		started: make(chan string, 1),
		gate:    make(chan struct{}),
	}
}

func (s *blockingSink) Open(_ context.Context, record pkg.EventIngestRecord) error {
	select {
	case s.started <- record.ItemID:
	default:
	}
	<-s.gate
	if s.openErr != nil {
		return s.openErr
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.opened = append(s.opened, record.ItemID)
	return nil
}

func (s *blockingSink) Close(_ context.Context, record pkg.EventIngestRecord) error {
	if s.closeFailures > 0 {
		s.closeFailures--
		return s.closeErr
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.closed = append(s.closed, record.ItemID)
	return nil
}

func (s *blockingSink) openedIDs() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]string(nil), s.opened...)
}

func (s *blockingSink) closedIDs() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]string(nil), s.closed...)
}

// blockingLiveness blocks inside IsLive, the step between Claim and the pre-post
// WasClosed check. It is the seam a spec uses to land a Close after the claim
// but before the post.
type blockingLiveness struct {
	started chan string
	gate    chan struct{}
	live    bool
}

func newBlockingLiveness(live bool) *blockingLiveness {
	return &blockingLiveness{
		started: make(chan string, 1),
		gate:    make(chan struct{}),
		live:    live,
	}
}

func (l *blockingLiveness) IsLive(_ context.Context, sessionID string) bool {
	select {
	case l.started <- sessionID:
	default:
	}
	<-l.gate
	return l.live
}

var _ = Describe("manager hold close-vs-release race", func() {
	var ctx context.Context
	var book pkg.ManagerHoldBook
	var now stdtime.Time
	var tasks *fakeTaskIndex
	var registry map[string]string

	BeforeEach(func() {
		ctx = context.Background()
		book = mustHoldBook(ctx)
		now = stdtime.Date(2026, 11, 30, 12, 0, 0, 0, stdtime.UTC)
		tasks = &fakeTaskIndex{
			tasks:  map[string]pkg.Task{"w1": {Goals: []string{"Goal A"}}},
			titles: []string{"Goal A"},
		}
		registry = map[string]string{"w1": "worker one", "m1": "Goal A Manager"}
	})

	holdSink := func(delegate pkg.EventIngestSink) pkg.EventIngestSink {
		return pkg.NewHoldEventSink(
			delegate,
			book,
			tasks,
			&fixedLiveness{live: true},
			func(context.Context) (map[string]string, error) { return registry, nil },
			nil,
			fakeClock(now),
		)
	}

	job := func(sink pkg.EventIngestSink, liveness pkg.SessionLivenessChecker) pkg.ReleaseExpiredHoldsJob {
		return pkg.NewReleaseExpiredHoldsJob(
			book,
			sink,
			liveness,
			5*stdtime.Minute,
			stdtime.Hour,
			fakeClock(now),
		)
	}

	holdExpired := func(itemID string) {
		_ = book.Hold(ctx, itemID, pkg.ManagerHold{
			Record: pkg.EventIngestRecord{
				ItemID:    itemID,
				SessionID: "w1",
				Kind:      "question",
				Open:      true,
			},
			Manager: "m1",
			Reason:  "goal manager",
			HeldAt:  now.Add(-10 * stdtime.Minute),
		})
	}

	closeRecord := func(itemID string) pkg.EventIngestRecord {
		return pkg.EventIngestRecord{
			ItemID:    itemID,
			SessionID: "w1",
			Kind:      "question",
			Open:      false,
		}
	}

	// GHOST CARD — the close lands after the claim and while the post is in
	// flight. Without MarkClosed/FinishClaim the poster cannot see it, and the
	// operator keeps a card the manager already answered. The fix is that the
	// poster retires what it just posted.
	It("retires a card whose close lands while its post is in flight", func() {
		holdExpired("item-1")
		raw := newBlockingSink()
		delegate := &recordingSink{}
		ingest := holdSink(delegate)
		release := job(raw, &fixedLiveness{live: true})

		done := make(chan error, 1)
		go func() { done <- release.ReleaseOnce(ctx) }()

		Expect(<-raw.started).To(Equal("item-1"), "the poster is inside Open")
		Expect(book.Len()).To(Equal(0), "the hold was claimed before the post")
		Expect(ingest.Close(ctx, closeRecord("item-1"))).To(Succeed())
		Expect(delegate.closed).To(BeEmpty(),
			"the ingest must not close a card the board does not have yet")
		close(raw.gate)
		Expect(<-done).To(Succeed())

		Expect(raw.openedIDs()).To(Equal([]string{"item-1"}))
		Expect(raw.closedIDs()).To(Equal([]string{"item-1"}),
			"the card posted after the close must be retired")
		Expect(book.Len()).To(Equal(0))
	})

	// GHOST CARD, earlier — the close lands after the claim but before the post
	// starts. The pre-post WasClosed check must skip the post entirely, so the
	// card is never shown even transiently.
	It("never posts a card whose close lands after the claim but before the post", func() {
		holdExpired("item-1")
		raw := newBlockingSink()
		liveness := newBlockingLiveness(true)
		ingest := holdSink(&recordingSink{})
		release := job(raw, liveness)

		done := make(chan error, 1)
		go func() { done <- release.ReleaseOnce(ctx) }()

		Expect(<-liveness.started).To(Equal("w1"), "the hold was claimed; liveness is being read")
		Expect(book.Len()).To(Equal(0), "the hold was claimed")
		Expect(ingest.Close(ctx, closeRecord("item-1"))).To(Succeed())
		close(liveness.gate)
		Expect(<-done).To(Succeed())

		Expect(raw.openedIDs()).To(BeEmpty(),
			"an answer inside the window wins over a post")
		Expect(book.Len()).To(Equal(0))
	})

	// LOST CARD — the post fails after the claim. Without Restore the hold is
	// gone and the gate is filtered out: a hold acting as a filter. The fix is
	// that the hold returns to the book and the next pass posts it.
	It("restores a hold whose post fails, so the gate is retried rather than lost", func() {
		holdExpired("item-1")
		raw := newBlockingSink()
		close(raw.gate)
		raw.openErr = fmt.Errorf("store down")
		release := job(raw, &fixedLiveness{live: true})

		Expect(release.ReleaseOnce(ctx)).NotTo(Succeed())
		Expect(book.Len()).To(Equal(1), "the hold must be back after a failed post")

		raw.openErr = nil
		Expect(release.ReleaseOnce(ctx)).To(Succeed())
		Expect(raw.openedIDs()).To(Equal([]string{"item-1"}))
		Expect(book.Len()).To(Equal(0))
	})

	// LOST CARD, answered — the close lands during a post that then fails. The
	// gate is resolved, so Restore must drop it rather than re-post a card the
	// manager already answered.
	It("drops an answered hold whose post then fails, without re-posting it", func() {
		holdExpired("item-1")
		raw := newBlockingSink()
		raw.openErr = fmt.Errorf("store down")
		ingest := holdSink(&recordingSink{})
		release := job(raw, &fixedLiveness{live: true})

		done := make(chan error, 1)
		go func() { done <- release.ReleaseOnce(ctx) }()

		Expect(<-raw.started).To(Equal("item-1"))
		Expect(book.Len()).To(Equal(0))
		Expect(ingest.Close(ctx, closeRecord("item-1"))).To(Succeed())
		close(raw.gate)
		Expect(<-done).NotTo(Succeed())

		Expect(raw.openedIDs()).To(BeEmpty())
		Expect(book.Len()).To(Equal(0), "an answered gate is not re-held after a failed post")
	})

	// GHOST CARD, retried retire — the post lands and the close arrives during
	// it, but the retire close fails. The card must not stay open: the retry
	// queue closes it on the next pass.
	It("retries a retire close that failed, so the posted card does not stay open", func() {
		holdExpired("item-1")
		raw := newBlockingSink()
		raw.closeErr = fmt.Errorf("store down")
		raw.closeFailures = 1
		ingest := holdSink(&recordingSink{})
		release := job(raw, &fixedLiveness{live: true})

		done := make(chan error, 1)
		go func() { done <- release.ReleaseOnce(ctx) }()

		Expect(<-raw.started).To(Equal("item-1"))
		Expect(ingest.Close(ctx, closeRecord("item-1"))).To(Succeed())
		close(raw.gate)
		Expect(<-done).To(Succeed())

		Expect(raw.openedIDs()).To(Equal([]string{"item-1"}))
		Expect(raw.closedIDs()).To(BeEmpty(), "the first retire failed and is queued")

		Expect(release.ReleaseOnce(ctx)).To(Succeed())
		Expect(raw.closedIDs()).To(Equal([]string{"item-1"}),
			"the queued retire is retried on the next pass")
	})
})
