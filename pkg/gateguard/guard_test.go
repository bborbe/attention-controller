// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gateguard_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/gateguard"
)

// fakePoster records the cards it is asked to push.
type fakePoster struct {
	posted []pkg.PushRequest
	err    error
}

func (f *fakePoster) Post(_ context.Context, request pkg.PushRequest) error {
	if f.err != nil {
		return f.err
	}
	f.posted = append(f.posted, request)
	return nil
}

// fixedNow is the clock every test runs against.
func fixedNow() time.Time {
	return time.Date(2026, 12, 11, 17, 38, 0, 0, time.UTC)
}

// harness is one guard wired to fakes.
type harness struct {
	guard  *gateguard.Guard
	run    *fakeRunner
	poster *fakePoster
	store  *gateguard.FileStore
	now    time.Time
}

// newHarness builds a guard whose clock the test can advance.
func newHarness(present bool) *harness {
	now := fixedNow()
	run := &fakeRunner{present: present}
	poster := &fakePoster{}
	store := &gateguard.FileStore{Path: filepath.Join(GinkgoT().TempDir(), "window.json")}
	h := &harness{run: run, poster: poster, store: store, now: now}
	h.guard = &gateguard.Guard{
		Plist:   tempPlist(),
		Label:   "com.example.job",
		UID:     501,
		TTL:     time.Minute,
		Ceiling: 2 * time.Minute,
		Now:     func() time.Time { return h.now },
		Store:   store,
		Cards:   poster,
		Run:     run.run,
	}
	return h
}

var _ = Describe("Guard.Tick", func() {
	It("reports the gate off when it is off and no window is recorded", func() {
		h := newHarness(false)
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeOff))
		Expect(h.poster.posted).To(BeEmpty())
	})

	It("clears a stale window when the gate is off", func() {
		h := newHarness(false)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner: "abc", EnabledAt: h.now, Deadline: h.now, Ceiling: h.now,
		})).To(Succeed())
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeOff))
		window, err := h.store.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(window).To(BeNil())
	})

	It("records an unclaimed window with owner unknown", func() {
		h := newHarness(true)
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeWithin))
		Expect(outcome.Window.Owner).To(Equal("unknown"))
		Expect(h.poster.posted).To(BeEmpty())
	})

	It("starts the window at the plist's write time, not the first sighting", func() {
		// The guard may not have been running when the key was written (a
		// sleeping laptop, a stopped job). Measuring the ceiling from the tick's
		// clock would make a "60-minute" bound hours long.
		h := newHarness(true)
		written := h.now.Add(-30 * time.Second)
		Expect(os.Chtimes(h.guard.Plist, written, written)).To(Succeed())
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeWithin))
		Expect(outcome.Window.EnabledAt).To(BeTemporally("==", written))
	})

	It("heals immediately when the plist is already older than the ceiling", func() {
		h := newHarness(true)
		written := h.now.Add(-time.Hour)
		Expect(os.Chtimes(h.guard.Plist, written, written)).To(Succeed())
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeHealed))
	})

	It("posts one card once the window is past its deadline", func() {
		h := newHarness(true)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner:     "session-abc",
			EnabledAt: h.now.Add(-90 * time.Second),
			Deadline:  h.now.Add(-30 * time.Second),
			Ceiling:   h.now.Add(30 * time.Second),
		})).To(Succeed())
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeOverdue))
		Expect(h.poster.posted).To(HaveLen(1))
		Expect(string(h.poster.posted[0].Payload)).To(ContainSubstring("session-abc"))
	})

	It("removes the key and reloads once the window is past its ceiling", func() {
		h := newHarness(true)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner:     "session-abc",
			EnabledAt: h.now.Add(-3 * time.Minute),
			Deadline:  h.now.Add(-2 * time.Minute),
			Ceiling:   h.now.Add(-time.Minute),
		})).To(Succeed())
		outcome, err := h.guard.Tick(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeHealed))
		Expect(outcome.Backup).To(BeAnExistingFile())
		Expect(h.run.present).To(BeFalse())
		calls := filepath.Join(h.run.calls...)
		Expect(calls).To(ContainSubstring("-remove"))
		Expect(calls).To(ContainSubstring("bootout"))
		Expect(calls).To(ContainSubstring("bootstrap"))
		Expect(h.poster.posted).To(HaveLen(1))
		window, err := h.store.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(window).To(BeNil())
	})
})

var _ = Describe("Guard.Record", func() {
	It("refuses when the gate is not on", func() {
		h := newHarness(false)
		_, err := h.guard.Record(context.Background(), "session-abc")
		Expect(err).To(HaveOccurred())
	})

	It("records the owner and deadline when the gate is on", func() {
		h := newHarness(true)
		outcome, err := h.guard.Record(context.Background(), "session-abc")
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Window.Owner).To(Equal("session-abc"))
		Expect(outcome.Window.Deadline).To(Equal(h.now.Add(time.Minute)))
		Expect(outcome.Window.Ceiling).To(Equal(h.now.Add(2 * time.Minute)))
	})
})

var _ = Describe("Guard.Remove", func() {
	It("removes the key and reloads the job", func() {
		h := newHarness(true)
		outcome, err := h.guard.Remove(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeHealed))
		Expect(h.run.present).To(BeFalse())
		Expect(filepath.Join(h.run.calls...)).To(ContainSubstring("bootstrap"))
	})

	It("is a no-op when the gate is already off", func() {
		h := newHarness(false)
		outcome, err := h.guard.Remove(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeOff))
	})

	It("off honours a pending reload instead of claiming the gate is off", func() {
		// The key is gone but a previous heal never reloaded, so the running job
		// may still carry it. `off` must retry the reload before clearing.
		h := newHarness(false)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner: "session-abc", EnabledAt: h.now, Deadline: h.now, Ceiling: h.now,
			ReloadPending: true,
		})).To(Succeed())
		outcome, err := h.guard.Remove(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.Kind).To(Equal(gateguard.OutcomeOff))
		Expect(filepath.Join(h.run.calls...)).To(ContainSubstring("bootstrap"))
		window, err := h.store.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(window).To(BeNil())
	})

	It("off keeps the pending window when the retry reload fails", func() {
		h := newHarness(false)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner: "session-abc", EnabledAt: h.now, Deadline: h.now, Ceiling: h.now,
			ReloadPending: true,
		})).To(Succeed())
		h.run.bootstrapErr = errors.New("bootstrap failed")
		_, err := h.guard.Remove(context.Background())
		Expect(err).To(HaveOccurred())
		window, err := h.store.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(window).NotTo(BeNil())
		Expect(window.ReloadPending).To(BeTrue())
	})

	It("keeps the window and cards when the reload fails", func() {
		// The key is gone but the running job still carries it: the gate is
		// still on. The window must survive so the next tick retries.
		h := newHarness(true)
		Expect(h.store.Save(context.Background(), gateguard.State{
			Owner: "session-abc", EnabledAt: h.now, Deadline: h.now, Ceiling: h.now,
		})).To(Succeed())
		h.run.bootstrapErr = errors.New("bootstrap failed")
		_, err := h.guard.Remove(context.Background())
		Expect(err).To(HaveOccurred())
		Expect(h.run.present).To(BeFalse())
		window, err := h.store.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(window).NotTo(BeNil())
		Expect(window.ReloadPending).To(BeTrue())
		Expect(h.poster.posted).To(HaveLen(1))
		Expect(string(h.poster.posted[0].Payload)).To(ContainSubstring("still on"))
	})
})
