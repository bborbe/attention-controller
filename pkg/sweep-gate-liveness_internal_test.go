// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sweepGateFakeFeed answers HasOpenGate from a fixed set.
type sweepGateFakeFeed struct {
	open map[string]bool
}

func (f sweepGateFakeFeed) HasOpenGate(sid string) bool {
	return f.open[sid]
}

var _ = Describe("sweep gate liveness rule", func() {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)

	Describe("SweepGateLivenessOf", func() {
		It("is none for an empty session id", func() {
			Expect(SweepGateLivenessOf("", nil, nil, "", now)).To(Equal(SweepGateLivenessNone))
		})

		It("is live for an alive registry record holding no gate", func() {
			registry := SweepGateRegistry{"s1": {PID: 1, Status: "busy", Alive: true}}
			Expect(SweepGateLivenessOf("s1", registry, nil, "", now)).
				To(Equal(SweepGateLivenessLive))
		})

		It("is parked when the feed reports an open gate", func() {
			registry := SweepGateRegistry{"s1": {PID: 1, Status: "busy", Alive: true}}
			feed := sweepGateFakeFeed{open: map[string]bool{"s1": true}}
			Expect(SweepGateLivenessOf("s1", registry, feed, "", now)).
				To(Equal(SweepGateLivenessParked))
		})

		It("is parked when the registry status is waiting", func() {
			registry := SweepGateRegistry{"s1": {PID: 1, Status: "waiting", Alive: true}}
			Expect(SweepGateLivenessOf("s1", registry, nil, "", now)).
				To(Equal(SweepGateLivenessParked))
		})

		It("is live for a headless worker with a fresh heartbeat and no record", func() {
			// The headless case: no registry record at all, and a fresh stamp is the
			// only thing that can tell it from an absent session.
			dir := GinkgoT().TempDir()
			stamp := filepath.Join(dir, "s1.json")
			Expect(os.WriteFile(stamp, []byte("{}"), 0o600)).To(Succeed())
			Expect(os.Chtimes(stamp, now.Add(-10*time.Second), now.Add(-10*time.Second))).
				To(Succeed())

			Expect(SweepGateLivenessOf("s1", SweepGateRegistry{}, nil, dir, now)).
				To(Equal(SweepGateLivenessLive))
		})

		It("is parked for a headless worker with a fresh heartbeat and an open gate", func() {
			dir := GinkgoT().TempDir()
			stamp := filepath.Join(dir, "s1.json")
			Expect(os.WriteFile(stamp, []byte("{}"), 0o600)).To(Succeed())
			Expect(os.Chtimes(stamp, now.Add(-10*time.Second), now.Add(-10*time.Second))).
				To(Succeed())
			feed := sweepGateFakeFeed{open: map[string]bool{"s1": true}}

			Expect(SweepGateLivenessOf("s1", SweepGateRegistry{}, feed, dir, now)).
				To(Equal(SweepGateLivenessParked))
		})

		It("is none when the heartbeat has aged past the TTL", func() {
			// A killed server never clears its stamp, so a stale stamp is a DEAD
			// worker — existence alone must not read as live.
			dir := GinkgoT().TempDir()
			stamp := filepath.Join(dir, "s1.json")
			Expect(os.WriteFile(stamp, []byte("{}"), 0o600)).To(Succeed())
			Expect(os.Chtimes(stamp, now.Add(-90*time.Second), now.Add(-90*time.Second))).
				To(Succeed())

			Expect(SweepGateLivenessOf("s1", SweepGateRegistry{}, nil, dir, now)).
				To(Equal(SweepGateLivenessNone))
		})
	})

	Describe("SweepGateLivenessOfSet", func() {
		It("takes live over parked over none across the whole id set", func() {
			// A dead owner id must not mask a live metrics id.
			registry := SweepGateRegistry{"live1": {PID: 1, Status: "busy", Alive: true}}
			Expect(SweepGateLivenessOfSet(
				[]string{"dead1", "live1"}, registry, nil, "", now,
			)).To(Equal(SweepGateLivenessLive))
		})

		It("is parked when no id is live but one holds a gate", func() {
			registry := SweepGateRegistry{"p1": {PID: 1, Status: "busy", Alive: true}}
			feed := sweepGateFakeFeed{open: map[string]bool{"p1": true}}
			Expect(SweepGateLivenessOfSet(
				[]string{"dead1", "p1"}, registry, feed, "", now,
			)).To(Equal(SweepGateLivenessParked))
		})

		It("is none for an empty set", func() {
			Expect(SweepGateLivenessOfSet(nil, nil, nil, "", now)).
				To(Equal(SweepGateLivenessNone))
		})
	})

	Describe("SweepGateEnrichLiveness", func() {
		It("sets each row's liveness from its own id set", func() {
			registry := SweepGateRegistry{"s1": {PID: 1, Status: "busy", Alive: true}}
			tracked := []*SweepGateTask{
				{Name: "Live", SessionIDs: []string{"s1"}},
				{Name: "Gone", SessionIDs: []string{"s9"}},
			}

			SweepGateEnrichLiveness(tracked, registry, nil, "", now)
			Expect(tracked[0].Liveness).To(Equal(SweepGateLivenessLive))
			Expect(tracked[1].Liveness).To(Equal(SweepGateLivenessNone))
		})
	})
})
