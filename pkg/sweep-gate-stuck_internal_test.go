// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("sweep gate stuck rule", func() {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)

	Describe("SweepGateIdleStuck", func() {
		newTask := func() *SweepGateTask {
			return &SweepGateTask{
				Name:      "Some Task",
				Phase:     "execution",
				Met:       "1/3",
				Liveness:  SweepGateLivenessLive,
				UpdatedAt: now.Add(-31 * time.Minute),
			}
		}

		It("flags a task idle past the threshold in execution with an open box", func() {
			Expect(SweepGateIdleStuck(newTask(), now)).To(BeTrue())
		})

		It("does not flag a task whose page moved inside the threshold", func() {
			task := newTask()
			task.UpdatedAt = now.Add(-29 * time.Minute)
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())
		})

		It("does not flag a parked row — the parked guard", func() {
			task := newTask()
			task.Liveness = SweepGateLivenessParked
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())
		})

		It("does not flag a row outside execution", func() {
			task := newTask()
			task.Phase = "planning"
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())
		})

		It("does not flag a row with no open box", func() {
			task := newTask()
			task.Met = "3/3"
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())
		})

		It("does not flag a row whose change instant is unreadable", func() {
			// A zero instant is no age to measure, never an ancient page.
			task := newTask()
			task.UpdatedAt = time.Time{}
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())
		})

		It("measures the log file's change instant when the task has a log file", func() {
			task := newTask()
			task.HasLog = true
			// The page is ancient, but the log just moved: not stuck.
			task.LogChangedAt = now.Add(-1 * time.Minute)
			Expect(SweepGateIdleStuck(task, now)).To(BeFalse())

			// The log has not moved for 31 minutes: stuck.
			task.LogChangedAt = now.Add(-31 * time.Minute)
			Expect(SweepGateIdleStuck(task, now)).To(BeTrue())
		})

		It("keeps the page change instant when the task has no log file", func() {
			task := newTask()
			// A log clock from a log file that is gone must not be what is measured.
			task.LogChangedAt = now.Add(-31 * time.Minute)
			Expect(SweepGateIdleStuck(task, now)).To(BeTrue())
		})
	})

	Describe("SweepGateApplyStuck", func() {
		busyRegistry := func() SweepGateRegistry {
			return SweepGateRegistry{
				"s1": {PID: 1, Status: "busy", Alive: true},
			}
		}
		task := func() *SweepGateTask {
			return &SweepGateTask{
				Name:         "Some Task",
				Session:      "s1",
				Phase:        "execution",
				Met:          "1/3",
				ProgressHash: "abc",
				Liveness:     SweepGateLivenessLive,
				// Fresh page, so branch (b) cannot be what flags it.
				UpdatedAt: now,
			}
		}

		It("flags a busy session whose Progress has not moved for 31 minutes", func() {
			tracked := []*SweepGateTask{task()}
			busy := map[string]SweepGateBusy{
				"Some Task": {Since: now.Add(-31 * time.Minute), Progress: "abc"},
			}

			next := SweepGateApplyStuck(tracked, busyRegistry(), busy, now)
			Expect(tracked[0].Stuck).To(BeTrue())
			// The clock is carried forward, not restarted.
			Expect(next["Some Task"].Since).To(Equal(now.Add(-31 * time.Minute)))
		})

		It(
			"does not flag a busy session whose Progress just moved, and restarts the clock",
			func() {
				tracked := []*SweepGateTask{task()}
				busy := map[string]SweepGateBusy{
					"Some Task": {Since: now.Add(-31 * time.Minute), Progress: "older"},
				}

				next := SweepGateApplyStuck(tracked, busyRegistry(), busy, now)
				Expect(tracked[0].Stuck).To(BeFalse())
				Expect(next["Some Task"].Since).To(Equal(now))
				Expect(next["Some Task"].Progress).To(Equal("abc"))
			},
		)

		It("falls to the idle branch when the session is not busy", func() {
			// The branches are disjoint: a non-busy row is judged by page age, and
			// writes no busy clock.
			tracked := []*SweepGateTask{task()}
			tracked[0].UpdatedAt = now.Add(-31 * time.Minute)

			next := SweepGateApplyStuck(tracked, SweepGateRegistry{}, nil, now)
			Expect(tracked[0].Stuck).To(BeTrue())
			Expect(next).To(BeEmpty())
		})

		It("does not treat a dead pid as a busy session", func() {
			tracked := []*SweepGateTask{task()}
			registry := SweepGateRegistry{"s1": {PID: 1, Status: "busy", Alive: false}}

			SweepGateApplyStuck(tracked, registry, nil, now)
			Expect(tracked[0].Stuck).To(BeFalse())
		})

		It("uses the log file's hash for the busy rule — a new entry resets the clock", func() {
			before := SweepGateLogProgressHash(sweepGateTestLog("- 2026-12-12 — entry one\n"))
			after := SweepGateLogProgressHash(sweepGateTestLog(
				"- 2026-12-12 — entry one\n- 2026-12-12 — entry two\n",
			))
			Expect(after).ToNot(Equal(before))

			tracked := []*SweepGateTask{task()}
			tracked[0].HasLog = true
			tracked[0].ProgressHash = after
			busy := map[string]SweepGateBusy{
				"Some Task": {Since: now.Add(-31 * time.Minute), Progress: before},
			}

			next := SweepGateApplyStuck(tracked, busyRegistry(), busy, now)
			Expect(tracked[0].Stuck).To(BeFalse())
			Expect(next["Some Task"].Since).To(Equal(now))
			Expect(next["Some Task"].Progress).To(Equal(after))
		})

		It("flags a busy session whose log file has not moved for 31 minutes", func() {
			hash := SweepGateLogProgressHash(sweepGateTestLog("- 2026-12-12 — entry one\n"))
			tracked := []*SweepGateTask{task()}
			tracked[0].HasLog = true
			tracked[0].ProgressHash = hash
			busy := map[string]SweepGateBusy{
				"Some Task": {Since: now.Add(-31 * time.Minute), Progress: hash},
			}

			SweepGateApplyStuck(tracked, busyRegistry(), busy, now)
			Expect(tracked[0].Stuck).To(BeTrue())
		})
	})
})

// sweepGateTestLog renders a log file's content as vault-cli log append writes
// it: the log frontmatter followed by the dated entries.
func sweepGateTestLog(entries string) string {
	return "---\npage_type: log\n---\n\n" + entries
}
