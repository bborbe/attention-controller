// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// singleFlightStore is an AttentionStore whose Read the spec controls. The
// embedded nil interface satisfies the rest of the interface — only Read is
// called on this path.
type singleFlightStore struct {
	AttentionStore
	read func(ctx context.Context) (Items, error)
}

func (s *singleFlightStore) Read(ctx context.Context) (Items, error) {
	return s.read(ctx)
}

// stubProvenance resolves nothing.
type stubProvenance struct{ ProvenanceResolver }

func (stubProvenance) Resolve(_ context.Context, _ Items) Provenances {
	return Provenances{}
}

// stubPanes lists no panes.
type stubPanes struct{ PaneLister }

func (stubPanes) List(_ context.Context) (map[int]Pane, error) {
	return map[int]Pane{}, nil
}

func newSingleFlightReader(store AttentionStore, now time.Time) *whoNeedsMeReader {
	clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
		return libtime.DateTime(now)
	})
	return &whoNeedsMeReader{
		store:       store,
		provenance:  stubProvenance{},
		panes:       stubPanes{},
		transcripts: NewTranscriptReader(""),
		now:         clock,
		caches:      newWhoNeedsMeCaches(nil, ""),
	}
}

// inflightWaiters reports how many callers are blocked in waitBuild on the
// current in-flight build, or -1 when no build is in flight.
func inflightWaiters(r *whoNeedsMeReader) int {
	r.feedMu.Lock()
	defer r.feedMu.Unlock()
	if r.inflight == nil {
		return -1
	}
	return r.inflight.waiters
}

var _ = Describe("whoNeedsMeReader shared build", func() {
	var ctx context.Context
	var now time.Time

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Unix(1765000000, 0)
	})

	It("runs one build for concurrent readers and serves every one of them", func() {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var calls int32
		store := &singleFlightStore{read: func(_ context.Context) (Items, error) {
			atomic.AddInt32(&calls, 1)
			once.Do(func() { close(started) })
			<-release
			return Items{}, nil
		}}
		reader := newSingleFlightReader(store, now)

		const callers = 5
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			go func() {
				_, err := reader.Read(ctx)
				errs <- err
			}()
		}

		Eventually(started).Should(BeClosed())
		Consistently(func() int32 { return atomic.LoadInt32(&calls) },
			200*time.Millisecond, 10*time.Millisecond).Should(Equal(int32(1)))
		close(release)

		for i := 0; i < callers; i++ {
			Expect(<-errs).To(BeNil())
		}
		Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)),
			"5 concurrent readers share one build")
	})

	It(
		"finishes the build after its caller leaves and serves the next caller from the memo",
		func() {
			started := make(chan struct{})
			release := make(chan struct{})
			buildCtxCh := make(chan context.Context, 1)
			var once sync.Once
			var calls int32
			store := &singleFlightStore{read: func(c context.Context) (Items, error) {
				atomic.AddInt32(&calls, 1)
				once.Do(func() {
					buildCtxCh <- c
					close(started)
				})
				<-release
				return Items{}, nil
			}}
			reader := newSingleFlightReader(store, now)

			reqCtx, cancel := context.WithCancel(ctx)
			errA := make(chan error, 1)
			go func() {
				_, err := reader.Read(reqCtx)
				errA <- err
			}()
			Eventually(started).Should(BeClosed())
			buildCtx := <-buildCtxCh
			deadline, hasDeadline := buildCtx.Deadline()
			Expect(hasDeadline).To(BeTrue(), "one build carries its own upper bound")
			Expect(time.Until(deadline)).To(BeNumerically("<=", whoNeedsMeBuildTimeout))

			// The caller leaves while the build runs.
			cancel()

			// The next caller arrives before the build finishes and joins it; the
			// build is released shortly after.
			go func() {
				time.Sleep(200 * time.Millisecond)
				close(release)
			}()
			feedB, errB := reader.Read(ctx)
			Expect(errB).To(BeNil())
			Expect(feedB.Source).NotTo(BeEmpty())

			// The caller that left gets the cancellation error; the build still ran
			// to completion and filled the memo.
			Expect(<-errA).To(HaveOccurred())
			Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)),
				"the next caller received the build the leaving caller started")

			// A later caller inside the TTL is served from the memo, no new build.
			_, errC := reader.Read(ctx)
			Expect(errC).To(BeNil())
			Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)))
		},
	)

	It(
		"returns the cancellation to a waiter that leaves while the build completes for the builder",
		func() {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var calls int32
			store := &singleFlightStore{read: func(_ context.Context) (Items, error) {
				atomic.AddInt32(&calls, 1)
				once.Do(func() { close(started) })
				<-release
				return Items{}, nil
			}}
			reader := newSingleFlightReader(store, now)

			errA := make(chan error, 1)
			go func() {
				_, err := reader.Read(ctx)
				errA <- err
			}()
			Eventually(started).Should(BeClosed())

			ctxB, cancelB := context.WithCancel(ctx)
			errB := make(chan error, 1)
			go func() {
				_, err := reader.Read(ctxB)
				errB <- err
			}()
			Eventually(func() int { return inflightWaiters(reader) }).Should(Equal(1),
				"the waiter is inside waitBuild before it cancels")
			cancelB()
			Expect(<-errB).To(HaveOccurred())

			close(release)
			Expect(<-errA).To(BeNil())
			Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)))
		},
	)

	It(
		"recovers a panicking build so waiters get an error and the next call starts a fresh build",
		func() {
			started := make(chan struct{})
			release := make(chan struct{})
			var calls int32
			store := &singleFlightStore{read: func(_ context.Context) (Items, error) {
				if atomic.AddInt32(&calls, 1) == 1 {
					close(started)
					<-release
					panic("boom")
				}
				return Items{}, nil
			}}
			reader := newSingleFlightReader(store, now)

			errA := make(chan error, 1)
			go func() {
				_, err := reader.Read(ctx)
				errA <- err
			}()
			Eventually(started).Should(BeClosed())

			errB := make(chan error, 1)
			go func() {
				_, err := reader.Read(ctx)
				errB <- err
			}()
			Eventually(func() int { return inflightWaiters(reader) }).Should(Equal(1),
				"the waiter is inside waitBuild before the build panics")
			close(release)

			Expect(<-errA).To(HaveOccurred(), "the builder gets an error, not a hung call")
			Expect(<-errB).To(HaveOccurred(), "the waiter gets an error, not a hung call")
			Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)))

			// The reader is not wedged: the next call starts a fresh build.
			feed, err := reader.Read(ctx)
			Expect(err).To(BeNil())
			Expect(feed.Source).NotTo(BeEmpty())
			Expect(atomic.LoadInt32(&calls)).To(Equal(int32(2)))
		},
	)
})
