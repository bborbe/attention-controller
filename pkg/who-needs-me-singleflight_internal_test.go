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
		// Every caller joined the one build before it was released.
		Eventually(func() int { return inflightWaiters(reader) }).Should(Equal(callers))
		Consistently(func() int32 { return atomic.LoadInt32(&calls) },
			200*time.Millisecond, 10*time.Millisecond).Should(Equal(int32(1)))
		close(release)

		for i := 0; i < callers; i++ {
			Expect(<-errs).To(BeNil())
		}
		Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)),
			"5 concurrent readers share one build")
	})

	It("cancels the shared build when its last waiter leaves", func() {
		started := make(chan struct{})
		buildCtxCh := make(chan context.Context, 1)
		var calls int32
		store := &singleFlightStore{read: func(c context.Context) (Items, error) {
			if atomic.AddInt32(&calls, 1) > 1 {
				return Items{}, nil
			}
			buildCtxCh <- c
			close(started)
			<-c.Done()
			return nil, c.Err()
		}}
		reader := newSingleFlightReader(store, now)

		reqCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := reader.Read(reqCtx)
			done <- err
		}()
		Eventually(started).Should(BeClosed())
		buildCtx := <-buildCtxCh
		Expect(buildCtx.Done()).NotTo(BeClosed())

		cancel()
		Expect(<-done).To(HaveOccurred())
		Eventually(buildCtx.Done()).Should(BeClosed(),
			"the build is cancelled once nobody waits")

		// A later caller starts a fresh build rather than joining the cancelled one.
		_, err := reader.Read(ctx)
		Expect(err).To(BeNil())
		Expect(atomic.LoadInt32(&calls)).To(Equal(int32(2)))
	})

	It("keeps the shared build running while one waiter remains", func() {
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
			select {
			case <-c.Done():
				return nil, c.Err()
			case <-release:
				return Items{}, nil
			}
		}}
		reader := newSingleFlightReader(store, now)

		ctxA, cancelA := context.WithCancel(ctx)
		errA := make(chan error, 1)
		go func() {
			_, err := reader.Read(ctxA)
			errA <- err
		}()
		Eventually(started).Should(BeClosed())
		buildCtx := <-buildCtxCh

		errB := make(chan error, 1)
		go func() {
			_, err := reader.Read(ctx)
			errB <- err
		}()
		Eventually(func() int { return inflightWaiters(reader) }).Should(Equal(2))

		cancelA()
		// One waiter still waits, so the build is not cancelled.
		Eventually(func() int { return inflightWaiters(reader) }).Should(Equal(1))
		Consistently(func() bool {
			select {
			case <-buildCtx.Done():
				return true
			default:
				return false
			}
		}, 100*time.Millisecond, 10*time.Millisecond).Should(BeFalse())
		close(release)

		Expect(<-errA).To(HaveOccurred())
		Expect(<-errB).To(BeNil())
		Expect(atomic.LoadInt32(&calls)).To(Equal(int32(1)),
			"the surviving waiter receives the same build")
	})
})
