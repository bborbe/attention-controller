// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("fleet digest staleness checker", func() {
	var ctx context.Context
	var digestDir string
	var stateDir string
	var current time.Time
	var now libtime.CurrentDateTimeGetter
	var checker FleetDigestChecker

	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	BeforeEach(func() {
		ctx = context.Background()
		digestDir = GinkgoT().TempDir()
		stateDir = GinkgoT().TempDir()
		current = base
		now = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(current)
		})
		checker = NewFleetDigestStalenessChecker(digestDir, stateDir, 1080, 60, now)
	})

	writeDigest := func(name, content string, mtime time.Time) {
		path := filepath.Join(digestDir, name)
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, mtime, mtime)).To(Succeed())
	}

	check := func() FleetDigestCheckResult {
		result, err := checker.Check(ctx)
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	seedTick := func(at time.Time) {
		tick := strconv.FormatFloat(float64(at.UnixNano())/1e9, 'f', 3, 64)
		Expect(os.WriteFile(
			filepath.Join(stateDir, fleetDigestTicksFile),
			[]byte(tick+"\n"),
			0o600,
		)).To(Succeed())
	}

	Describe("parseFleetDigestSnapshot", func() {
		It("parses full and minute ISO timestamps", func() {
			epoch, quality := parseFleetDigestSnapshot("2026-12-17T09:45:00Z - 23 sessions")
			Expect(quality).To(Equal("parsed"))
			Expect(epoch).NotTo(BeNil())
			Expect(*epoch).To(Equal(time.Date(2026, 12, 17, 9, 45, 0, 0, time.UTC).Unix()))

			epoch, quality = parseFleetDigestSnapshot("2026-12-17T09:45")
			Expect(quality).To(Equal("parsed"))
			Expect(*epoch).To(Equal(time.Date(2026, 12, 17, 9, 45, 0, 0, time.UTC).Unix()))
		})

		It("classifies day precision, baseline kept, join-degraded and unknown forms", func() {
			epoch, quality := parseFleetDigestSnapshot("2026-12-17")
			Expect(epoch).To(BeNil())
			Expect(quality).To(Equal("day-precision"))

			epoch, quality = parseFleetDigestSnapshot(
				"skipped (pass not run; baseline kept at 2026-12-17T09:40:00Z)",
			)
			Expect(quality).To(Equal("parsed"))
			Expect(*epoch).To(Equal(time.Date(2026, 12, 17, 9, 40, 0, 0, time.UTC).Unix()))

			epoch, quality = parseFleetDigestSnapshot(
				"skipped (roster join incomplete: 5/52 resolved)",
			)
			Expect(epoch).To(BeNil())
			Expect(quality).To(Equal(fleetDigestJoinDegraded))

			epoch, quality = parseFleetDigestSnapshot(
				"skipped (roster not supplied; round failed)",
			)
			Expect(epoch).To(BeNil())
			Expect(quality).To(Equal("no-baseline"))

			epoch, quality = parseFleetDigestSnapshot(
				"snapshot written: 2026-12-17T09:45:00Z",
			)
			Expect(quality).To(Equal("parsed"))
			Expect(*epoch).To(Equal(time.Date(2026, 12, 17, 9, 45, 0, 0, time.UTC).Unix()))
		})
	})

	Describe("Check", func() {
		It("returns UNOBSERVED on the first tick and writes a heartbeat", func() {
			writeDigest("a.digest", "snapshot written: 2026-12-17T09:50:00Z\n", current)
			result := check()
			Expect(result.ExitCode).To(Equal(0))
			Expect(result.Output).To(ContainSubstring("UNOBSERVED gap=none"))
			heartbeat, err := os.ReadFile(filepath.Join(stateDir, fleetDigestHeartbeatFile))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(heartbeat)).To(ContainSubstring("rc=0"))
		})

		It("returns OK for a fresh digest", func() {
			seedTick(base.Add(-60 * time.Second))
			writeDigest("a.digest", "snapshot written: 2026-12-17T09:55:00Z\n", current)
			result := check()
			Expect(result.ExitCode).To(Equal(0))
			Expect(result.Output).To(ContainSubstring("OK digest=2026-12-17T09:55:00Z age=300s"))
		})

		It(
			"returns STALE once, suppresses a flat age, re-fires on rising age and recovers",
			func() {
				seedTick(base.Add(-60 * time.Second))
				writeDigest("a.digest", "snapshot written: 2026-12-17T09:30:00Z\n", current)
				result := check()
				Expect(result.ExitCode).To(Equal(fleetDigestExitStale))
				Expect(
					result.Output,
				).To(ContainSubstring("STALE digest=2026-12-17T09:30:00Z age=1800s"))

				current = base.Add(30 * time.Second)
				result = check()
				Expect(result.ExitCode).To(Equal(0))
				Expect(result.Output).To(ContainSubstring("SUPPRESSED"))

				var reFired bool
				for minute := 1; minute <= 6; minute++ {
					current = base.Add(30*time.Second + time.Duration(minute)*time.Minute)
					result = check()
					if result.ExitCode == fleetDigestExitStale {
						reFired = true
						break
					}
					Expect(result.ExitCode).To(Equal(0))
					Expect(result.Output).To(ContainSubstring("SUPPRESSED"))
				}
				Expect(reFired).To(BeTrue(), "rising age must re-fire STALE")

				writeDigest("a.digest", "snapshot written: 2026-12-17T10:07:00Z\n", current)
				current = current.Add(60 * time.Second)
				result = check()
				Expect(result.ExitCode).To(Equal(0))
				Expect(result.Output).To(ContainSubstring("RECOVERED"))
			},
		)

		It("returns FAILED exit 2 when the digest directory is unreadable", func() {
			seedTick(base.Add(-60 * time.Second))
			checker = NewFleetDigestStalenessChecker(
				filepath.Join(digestDir, "missing"),
				stateDir,
				1080,
				60,
				now,
			)
			result := check()
			Expect(result.ExitCode).To(Equal(fleetDigestExitFailed))
			Expect(result.Output).To(ContainSubstring("FAILED(rc=2)"))
		})

		It("keeps persistent failures observed instead of tripping the resume guard", func() {
			seedTick(base.Add(-60 * time.Second))
			checker = NewFleetDigestStalenessChecker(
				filepath.Join(digestDir, "missing"),
				stateDir,
				1080,
				60,
				now,
			)
			for i := 0; i < 4; i++ {
				current = base.Add(time.Duration(i) * time.Minute)
				result := check()
				Expect(result.ExitCode).To(Equal(fleetDigestExitFailed))
				Expect(result.Output).To(ContainSubstring("FAILED(rc=2)"))
			}
		})

		It("returns an error when the context is already cancelled", func() {
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err := checker.Check(cancelled)
			Expect(err).To(HaveOccurred())
		})

		It("logs state-write failures without aborting the check", func() {
			Expect(os.RemoveAll(stateDir)).To(Succeed())
			Expect(os.WriteFile(stateDir, []byte("not a dir"), 0o600)).To(Succeed())
			writeDigest("a.digest", "snapshot written: 2026-12-17T09:55:00Z\n", current)
			result := check()
			Expect(result.ExitCode).To(Equal(0))
			Expect(result.Output).To(ContainSubstring("UNOBSERVED"))
		})

		It("reads paths and limits from the environment", func() {
			setEnv := func(name, value string) {
				prior, had := os.LookupEnv(name)
				Expect(os.Setenv(name, value)).To(Succeed())
				DeferCleanup(func() {
					if had {
						_ = os.Setenv(name, prior)
					} else {
						_ = os.Unsetenv(name)
					}
				})
			}
			setEnv("FLEET_DIGEST_DIR", digestDir)
			setEnv("FLEET_DIGEST_STATE_DIR", stateDir)
			setEnv("FLEET_DIGEST_LIMIT", "100")
			setEnv("FLEET_DIGEST_TICK", "30")
			seedTick(base.Add(-30 * time.Second))
			writeDigest("a.digest", "snapshot written: 2026-12-17T09:55:00Z\n", current)
			envChecker := NewFleetDigestStalenessCheckerFromEnv("", stateDir, now)
			result, err := envChecker.Check(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.ExitCode).To(Equal(fleetDigestExitStale))
			Expect(result.Output).To(ContainSubstring("limit=100s"))
		})

		It("treats a gap over 2 x tick as a resume and resets the baseline", func() {
			seedTick(base.Add(-5 * time.Minute))
			writeDigest("a.digest", "snapshot written: 2026-12-17T08:00:00Z\n", current)
			result := check()
			Expect(result.ExitCode).To(Equal(0))
			Expect(result.Output).To(ContainSubstring("UNOBSERVED gap=300s"))
		})
	})

	Describe("default wiring", func() {
		It("builds the job with the in-process checker", func() {
			job, err := NewDefaultFleetDigestNotifyJob(ctx, "/vaults/private-personal")
			Expect(err).NotTo(HaveOccurred())
			Expect(job).NotTo(BeNil())
		})
	})

	Describe("fleetDigestWriteScript", func() {
		It("resolves the write script from the vault directory", func() {
			Expect(fleetDigestWriteScript("/vaults/private-personal")).
				To(Equal("/vaults/private-personal/.claude/scripts/trading-api-write.sh"))
		})

		It("returns an empty path when no vault directory is configured", func() {
			Expect(fleetDigestWriteScript("")).To(BeEmpty())
			Expect(fleetDigestWriteScript("   ")).To(BeEmpty())
		})
	})

	Describe("newestRound", func() {
		It("orders by parsed snapshot timestamp, not filename", func() {
			seedTick(base.Add(-60 * time.Second))
			writeDigest(
				"z-old-name.digest",
				"snapshot written: 2026-12-17T09:55:00Z\n",
				base.Add(-time.Hour),
			)
			writeDigest(
				"a-new-name.digest",
				"snapshot written: 2026-12-17T09:00:00Z\n",
				base,
			)
			result := check()
			Expect(result.Output).To(ContainSubstring("round=z-old-name.digest"))
			Expect(result.Output).To(ContainSubstring("quality=parsed"))
		})

		It("ages a join-degraded newest round by its mtime", func() {
			seedTick(base.Add(-60 * time.Second))
			writeDigest(
				"old.digest",
				"snapshot written: 2026-12-17T09:00:00Z\n",
				base.Add(-time.Hour),
			)
			writeDigest(
				"degraded.digest",
				"snapshot written: skipped (roster join incomplete: 5/52 resolved)\n",
				base.Add(-10*time.Second),
			)
			result := check()
			Expect(result.ExitCode).To(Equal(0))
			Expect(result.Output).To(ContainSubstring("quality=join-degraded"))
			Expect(result.Output).To(ContainSubstring("age=10s"))
		})

		It("carries the newest parseable baseline forward for an unknown newest round", func() {
			seedTick(base.Add(-60 * time.Second))
			writeDigest(
				"base.digest",
				"snapshot written: 2026-12-17T09:55:00Z\n",
				base.Add(-time.Hour),
			)
			writeDigest(
				"skipped.digest",
				"snapshot written: skipped (not persisted by this agent run)\n",
				base,
			)
			result := check()
			Expect(result.Output).To(ContainSubstring("quality=carried-forward"))
			Expect(result.Output).To(ContainSubstring("digest=2026-12-17T09:55:00Z"))
		})
	})
})
