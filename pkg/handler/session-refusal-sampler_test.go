// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"strconv"

	"github.com/bborbe/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/handler"
)

// countingSampler allows a fixed number of samples, then refuses, and counts how
// many times it was consulted. It stands in for log.NewSampleTime so the spec can
// assert the CONTRACT (one sampler per session, consulted once per refusal)
// rather than a wall-clock window — pkg/handler captures no glog output, so a
// line count cannot be asserted here; that half lives in the live measurement.
type countingSampler struct {
	allowed int
	seen    int
}

func (s *countingSampler) IsSample() bool {
	s.seen++
	return s.seen <= s.allowed
}

// recordingFactory hands out one countingSampler per call and remembers them, so
// a spec can tell "one sampler reused" from "a new sampler per call".
type recordingFactory struct {
	created []*countingSampler
}

func (f *recordingFactory) Sampler() log.Sampler {
	s := &countingSampler{allowed: 1}
	f.created = append(f.created, s)
	return s
}

var _ = Describe("SessionRefusalSamplers", func() {
	var factory *recordingFactory
	var subject *handler.SessionRefusalSamplers

	BeforeEach(func() {
		factory = &recordingFactory{}
		subject = handler.NewSessionRefusalSamplers(factory)
	})

	It("logs a session's first refusal and suppresses the rest", func() {
		Expect(subject.ShouldLog("session-a")).To(BeTrue())
		Expect(subject.ShouldLog("session-a")).To(BeFalse())
		Expect(subject.ShouldLog("session-a")).To(BeFalse())
		Expect(factory.created).To(HaveLen(1))
		Expect(factory.created[0].seen).To(Equal(3))
	})

	// The whole point of the per-session map: a second session must not inherit
	// the first one's spent budget.
	It("gives each session its own sampler so one cannot silence another", func() {
		Expect(subject.ShouldLog("session-a")).To(BeTrue())
		Expect(subject.ShouldLog("session-a")).To(BeFalse())
		Expect(subject.ShouldLog("session-b")).To(BeTrue())
		Expect(factory.created).To(HaveLen(2))
	})

	It("drops a session's sampler on Forget so the map does not grow forever", func() {
		Expect(subject.ShouldLog("session-a")).To(BeTrue())
		Expect(subject.ShouldLog("session-a")).To(BeFalse())
		subject.Forget("session-a")
		Expect(subject.ShouldLog("session-a")).To(BeTrue())
		Expect(factory.created).To(HaveLen(2))
	})

	// A handler built without a sampler must keep logging rather than going
	// silent: a missing cap is the old behaviour, not no logging at all.
	It("always logs when no sampler set was provided", func() {
		var absent *handler.SessionRefusalSamplers
		Expect(absent.ShouldLog("session-a")).To(BeTrue())
		Expect(absent.ShouldLog("session-a")).To(BeTrue())
	})

	// The session id is caller-supplied — any party that can reach the listener
	// can name one — so the map must not grow without bound.
	It("keeps the per-session map bounded however many ids it is shown", func() {
		for i := 0; i < 4096; i++ {
			subject.ShouldLog("session-" + strconv.Itoa(i))
		}
		Expect(subject.Tracked()).To(BeNumerically("<=", 1024))
	})
})
