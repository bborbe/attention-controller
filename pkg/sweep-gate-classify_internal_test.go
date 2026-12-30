// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// sweepGateFailingClient fails the first call the classifier makes.
type sweepGateFailingClient struct {
	sweepGateFakeClient
	// message overrides the failure text, so a spec can produce a DISTINCT error
	// and exercise the per-distinct-text re-notification.
	message string
}

func (c *sweepGateFailingClient) ListGoals(_ context.Context) ([]vaultapi.GoalItem, error) {
	if c.message != "" {
		return nil, errors.New(c.message)
	}
	return nil, errors.New("vault-api is down")
}

var _ = Describe("sweep gate classifier", func() {
	Describe("SweepGateFailOpenReason", func() {
		It("returns the text after the marker with the strip set the script used", func() {
			// The script stripped ` :)` from both ends.
			Expect(SweepGateFailOpenReason("noise fail-open: unreadable subject :)")).To(
				Equal("unreadable subject"),
			)
		})

		It("returns empty for a verdict that is not a fail-open", func() {
			Expect(SweepGateFailOpenReason("recorded_at=2026-12-12T01:00:00Z")).To(BeEmpty())
		})
	})

	Describe("SweepGateClassifyDiff", func() {
		row := func(status, phase, liveness string, stuck bool) sweepGateSnapshotTask {
			return sweepGateSnapshotTask{
				Status: status, Phase: phase, Liveness: liveness, Stuck: stuck,
			}
		}

		It("emits one event per named kind, and ignores a new member", func() {
			prev := map[string]sweepGateSnapshotTask{
				"Closed":    row("in_progress", "execution", "live", false),
				"Review":    row("in_progress", "execution", "live", false),
				"Parked":    row("in_progress", "execution", "live", false),
				"Stuck":     row("in_progress", "execution", "live", false),
				"Gone":      row("in_progress", "execution", "live", false),
				"Untouched": row("in_progress", "execution", "live", false),
			}
			cur := map[string]sweepGateSnapshotTask{
				"Closed":    row("completed", "execution", "none", false),
				"Review":    row("in_progress", "human_review", "live", false),
				"Parked":    row("in_progress", "execution", "parked", false),
				"Stuck":     row("in_progress", "execution", "live", true),
				"Gone":      row("in_progress", "execution", "none", false),
				"Untouched": row("in_progress", "execution", "live", false),
				"Brand New": row("in_progress", "execution", "live", false),
			}

			Expect(SweepGateClassifyDiff(prev, cur)).To(Equal([]string{
				"completed: Closed",
				"worker gone: Gone",
				"gate raised: Parked",
				"human_review: Review",
				"stuck: Stuck",
			}))
		})

		It("emits nothing when the rows are unchanged", func() {
			same := map[string]sweepGateSnapshotTask{
				"A": row("in_progress", "execution", "live", false),
			}
			Expect(SweepGateClassifyDiff(same, same)).To(BeEmpty())
		})

		It("emits defer due when a row crosses from deferred to due", func() {
			prev := map[string]sweepGateSnapshotTask{
				"Due": {
					Status:   "in_progress",
					Phase:    "execution",
					Liveness: "live",
					Deferred: true,
				},
				"Stays": {
					Status:   "in_progress",
					Phase:    "execution",
					Liveness: "live",
					Deferred: true,
				},
			}
			cur := map[string]sweepGateSnapshotTask{
				"Due": {
					Status:   "in_progress",
					Phase:    "execution",
					Liveness: "live",
					Deferred: false,
				},
				"Stays": {
					Status:   "in_progress",
					Phase:    "execution",
					Liveness: "live",
					Deferred: true,
				},
			}
			Expect(SweepGateClassifyDiff(prev, cur)).To(Equal([]string{"defer due: Due"}))
		})
	})

	Describe("sweepGateIsDeferred", func() {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local)

		It("reads a bare date as a calendar date compared to today", func() {
			Expect(sweepGateIsDeferred(now, "2026-12-30")).To(BeTrue())
			Expect(sweepGateIsDeferred(now, "2026-12-29")).To(BeFalse())
			Expect(sweepGateIsDeferred(now, "2026-12-28")).To(BeFalse())
		})

		It("reads an RFC 3339 instant as an instant", func() {
			Expect(sweepGateIsDeferred(now, now.Add(time.Hour).Format(time.RFC3339))).To(BeTrue())
			Expect(sweepGateIsDeferred(now, now.Add(-time.Hour).Format(time.RFC3339))).To(BeFalse())
		})

		It("treats an empty or unparseable value as not deferred", func() {
			Expect(sweepGateIsDeferred(now, "")).To(BeFalse())
			Expect(sweepGateIsDeferred(now, "nonsense")).To(BeFalse())
		})
	})

	Describe("sweepGateApplyLogChangeClock", func() {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

		It("carries the previous tick's clock while the log hash is unchanged", func() {
			earlier := now.Add(-31 * time.Minute)
			prev := &sweepGateSnapshot{Tasks: map[string]sweepGateSnapshotTask{
				"With Log": {
					ProgressHash:      "hash-a",
					ProgressChangedAt: libtime.DateTime(earlier).String(),
				},
			}}
			tracked := []*SweepGateTask{{Name: "With Log", HasLog: true, ProgressHash: "hash-a"}}

			sweepGateApplyLogChangeClock(tracked, prev, now)

			Expect(tracked[0].LogChangedAt).To(BeTemporally("==", earlier))
		})

		It("resets the clock to now when a new log entry moves the hash", func() {
			earlier := now.Add(-31 * time.Minute)
			prev := &sweepGateSnapshot{Tasks: map[string]sweepGateSnapshotTask{
				"With Log": {
					ProgressHash:      "hash-a",
					ProgressChangedAt: libtime.DateTime(earlier).String(),
				},
			}}
			tracked := []*SweepGateTask{{Name: "With Log", HasLog: true, ProgressHash: "hash-b"}}

			sweepGateApplyLogChangeClock(tracked, prev, now)

			Expect(tracked[0].LogChangedAt).To(BeTemporally("==", now))
		})

		It("starts the clock at now on first sight of a log file", func() {
			tracked := []*SweepGateTask{{Name: "With Log", HasLog: true, ProgressHash: "hash-a"}}

			sweepGateApplyLogChangeClock(tracked, nil, now)

			Expect(tracked[0].LogChangedAt).To(BeTemporally("==", now))
		})

		It("leaves a task with no log file untouched", func() {
			tracked := []*SweepGateTask{{Name: "No Log", ProgressHash: "hash-a"}}

			sweepGateApplyLogChangeClock(tracked, nil, now)

			Expect(tracked[0].LogChangedAt.IsZero()).To(BeTrue())
		})
	})

	Describe("gate-verdict fail-open", func() {
		It("emits once per distinct reason and stays quiet on a repeat", func() {
			dir := GinkgoT().TempDir()
			classifier := NewSweepGateGoClassifier(nil, nil, libtime.NewCurrentDateTime())
			verdict := "noise fail-open: unreadable registry"

			first, err := classifier.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				verdict,
				dir,
			)
			Expect(err).To(BeNil())
			Expect(first.ExitCode).To(Equal(sweepGateClassifyActionableCode))
			Expect(first.Output).To(Equal("fail-open: unreadable registry"))

			second, err := classifier.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				verdict,
				dir,
			)
			Expect(err).To(BeNil())
			// Same reason: suppressed, and a quiet run is exit 0 with no output.
			Expect(second.ExitCode).To(Equal(0))
			Expect(second.Output).To(BeEmpty())

			// A DIFFERENT reason notifies again.
			third, err := classifier.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				"fail-open: unreadable subject",
				dir,
			)
			Expect(err).To(BeNil())
			Expect(third.Output).To(Equal("fail-open: unreadable subject"))
		})

		It("keeps the previous task state rather than diffing against nothing", func() {
			dir := GinkgoT().TempDir()
			classifier := NewSweepGateGoClassifier(nil, nil, libtime.NewCurrentDateTime())
			path := SweepGateSnapshotPath(dir, "Some Goal")
			Expect(SweepGateSaveSnapshot(path, map[string]sweepGateSnapshotTask{
				"Kept": {Status: "in_progress"},
			}, "", nil, libtime.NewCurrentDateTime().Now())).To(Succeed())

			_, err := classifier.Classify(
				context.Background(), "Some Goal", "private-personal", "fail-open: boom", dir,
			)
			Expect(err).To(BeNil())

			snapshot := SweepGateLoadSnapshot(path)
			Expect(snapshot).NotTo(BeNil())
			Expect(snapshot.Tasks).To(HaveKey("Kept"))
			Expect(snapshot.FailOpen).NotTo(BeNil())
			Expect(*snapshot.FailOpen).To(Equal("boom"))
		})
	})

	Describe("crash fail-open", func() {
		It("emits the classifier-error line once per distinct text", func() {
			dir := GinkgoT().TempDir()
			classifier := NewSweepGateGoClassifier(
				&sweepGateFailingClient{}, nil, libtime.NewCurrentDateTime(),
			)

			first, err := classifier.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				"",
				dir,
			)
			Expect(err).To(BeNil())
			Expect(first.ExitCode).To(Equal(sweepGateClassifyActionableCode))
			// The prefix is fixed; the text after it is this port's own error, which
			// is what SC3(c) requires now that a Python class name has no counterpart.
			Expect(first.Output).To(HavePrefix("fail-open: classifier error: "))

			second, err := classifier.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				"",
				dir,
			)
			Expect(err).To(BeNil())
			Expect(second.ExitCode).To(Equal(0))
			Expect(second.Output).To(BeEmpty())

			// A DISTINCT error text notifies again. Captured from the script on
			// 2026-12-13 (a surviving copy at
			// ~/code/claude-sweep-gate-classify/scripts/): run1 rc=10
			// printed, run2/run3 rc=0 silent, then a different subject rc=10 printed.
			// The marker compares the whole line, so the suppression is per distinct
			// text and not a latch.
			other := NewSweepGateGoClassifier(
				&sweepGateFailingClient{message: "distinct"}, nil, libtime.NewCurrentDateTime(),
			)
			third, err := other.Classify(
				context.Background(),
				"Some Goal",
				"private-personal",
				"",
				dir,
			)
			Expect(err).To(BeNil())
			Expect(third.ExitCode).To(Equal(sweepGateClassifyActionableCode))
			Expect(third.Output).To(HavePrefix("fail-open: classifier error: "))
		})
	})

	Describe("zero-row fail-open", func() {
		It("reports a named fail-open reason instead of an empty diff", func() {
			// SC2 regression: a subject that resolves zero rows must report the named
			// fail-open reason, never an empty diff — a gate that read nothing cannot
			// pass for a clean sweep.
			dir := GinkgoT().TempDir()
			client := &sweepGateFakeClient{
				topics: []vaultapi.TopicItem{{
					ID: "empty-topic", Title: "Empty Topic", Vault: "private-personal",
				}},
			}
			classifier := NewSweepGateGoClassifier(
				client, nil, libtime.NewCurrentDateTime(),
			).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", GinkgoT().TempDir())

			first, err := classifier.Classify(
				context.Background(), "Empty Topic", "private-personal", "", dir,
			)
			Expect(err).To(BeNil())
			Expect(first.ExitCode).To(Equal(sweepGateClassifyActionableCode))
			Expect(first.Output).To(Equal("fail-open: " + SweepGateZeroRowsReason))
			Expect(first.Output).To(ContainSubstring("zero rows"))

			snapshot := SweepGateLoadSnapshot(SweepGateSnapshotPath(dir, "Empty Topic"))
			Expect(snapshot).NotTo(BeNil())
			Expect(snapshot.FailOpen).NotTo(BeNil())
			Expect(*snapshot.FailOpen).To(Equal(SweepGateZeroRowsReason))

			// A repeat of the same reason is suppressed, as for any other fail-open.
			second, err := classifier.Classify(
				context.Background(), "Empty Topic", "private-personal", "", dir,
			)
			Expect(err).To(BeNil())
			Expect(second.ExitCode).To(Equal(0))
			Expect(second.Output).To(BeEmpty())
		})
	})

	Describe("snapshot persistence", func() {
		It("round-trips and appends to the history file", func() {
			dir := GinkgoT().TempDir()
			path := SweepGateSnapshotPath(dir, "Some Goal")
			Expect(SweepGateSaveSnapshot(path, map[string]sweepGateSnapshotTask{
				"Row": {Status: "in_progress", Liveness: "live"},
			}, "", []string{"stuck: Row"}, libtime.NewCurrentDateTime().Now())).To(Succeed())

			snapshot := SweepGateLoadSnapshot(path)
			Expect(snapshot).NotTo(BeNil())
			Expect(snapshot.Events).To(Equal([]string{"stuck: Row"}))
			Expect(snapshot.FailOpen).To(BeNil())

			history := filepath.Join(dir, sweepGateSlug("Some Goal")+".snapshot.history.jsonl")
			Expect(history).To(BeAnExistingFile())
		})

		It("treats a snapshot without a tasks key as no baseline", func() {
			dir := GinkgoT().TempDir()
			path := filepath.Join(dir, "bad.snapshot.json")
			Expect(os.WriteFile(path, []byte(`{"events":[]}`), 0o600)).To(Succeed())
			Expect(SweepGateLoadSnapshot(path)).To(BeNil())
		})
	})

	Describe("snapshot bucket", func() {
		It("keeps the prior snapshot's per-task bucket key when it rewrites the snapshot", func() {
			ctx := context.Background()
			root := GinkgoT().TempDir()
			vault := filepath.Join(root, "vault")
			heartbeatDir := filepath.Join(root, "heartbeat")
			Expect(os.MkdirAll(heartbeatDir, 0o750)).To(Succeed())

			now := time.Now()
			tasks := []sweepGateEquivTask{
				{Name: "Kept", Status: "in_progress", Phase: "execution"},
				{Name: "Fresh", Status: "in_progress", Phase: "execution"},
			}
			Expect(sweepGateEquivWriteVault(vault, tasks, now)).To(Succeed())

			state := filepath.Join(root, "state")
			path := SweepGateSnapshotPath(state, sweepGateEquivSubject)
			Expect(SweepGateSaveSnapshot(path, map[string]sweepGateSnapshotTask{
				"Kept": {
					Status:   "in_progress",
					Phase:    "execution",
					Liveness: "none",
					Bucket:   "orphaned",
				},
			}, "", nil, libtime.NewCurrentDateTime().Now())).To(Succeed())

			classifier := NewSweepGateGoClassifier(
				sweepGateEquivClient(vault, tasks, now), nil, libtime.NewCurrentDateTime(),
			).WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)
			_, err := classifier.Classify(
				ctx, sweepGateEquivSubject, "private-personal", "", state,
			)
			Expect(err).To(BeNil())

			snapshot := SweepGateLoadSnapshot(path)
			Expect(snapshot).NotTo(BeNil())
			Expect(snapshot.Tasks).To(HaveKey("Kept"))
			Expect(snapshot.Tasks["Kept"].Bucket).To(Equal("orphaned"))
			Expect(snapshot.Tasks).To(HaveKey("Fresh"))
			Expect(snapshot.Tasks["Fresh"].Bucket).To(BeEmpty())
		})

		It("writes the bucket key into the snapshot JSON", func() {
			dir := GinkgoT().TempDir()
			path := SweepGateSnapshotPath(dir, "Some Goal")
			Expect(SweepGateSaveSnapshot(path, map[string]sweepGateSnapshotTask{
				"Kept": {Status: "in_progress", Bucket: "ready"},
			}, "", nil, libtime.NewCurrentDateTime().Now())).To(Succeed())

			raw, err := os.ReadFile(path)
			Expect(err).To(BeNil())
			Expect(string(raw)).To(ContainSubstring(`"bucket": "ready"`))
		})
	})

	Describe("defer due across a manager-round snapshot overwrite", func() {
		It(
			"emits defer due when the shared snapshot was rewritten deferred=false between ticks",
			func() {
				// 2026-12-29 sequence: the 17:02:26Z tick saw the row deferred=true;
				// claude-wrapper's manager round then rewrote the shared snapshot with
				// deferred=false before the 18:08:47Z hourly tick; the classifier's own
				// last-seen bit must still report the crossing.
				ctx := context.Background()
				root := GinkgoT().TempDir()
				vault := filepath.Join(root, "vault")
				heartbeatDir := filepath.Join(root, "heartbeat")
				Expect(os.MkdirAll(heartbeatDir, 0o750)).To(Succeed())
				state := filepath.Join(root, "state")

				now := time.Date(2026, 12, 29, 17, 2, 26, 0, time.UTC)
				clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
					return libtime.DateTime(now)
				})
				tasks := []sweepGateEquivTask{
					{Name: "Deferred Row", Status: "in_progress", Phase: "execution"},
				}
				Expect(sweepGateEquivWriteVault(vault, tasks, now)).To(Succeed())
				client := sweepGateEquivClient(vault, tasks, now)
				// The defer_date is still ahead at the 17:02:26Z tick and due by the
				// 18:08:47Z tick.
				client.tasks[0].DeferDateRaw = "2026-12-29T17:30:00Z"

				classifier := NewSweepGateGoClassifier(client, nil, clock).
					WithGateFeed(sweepGateFakeFeed{}).WithDirs("", heartbeatDir)

				first, err := classifier.Classify(
					ctx, sweepGateEquivSubject, "private-personal", "", state,
				)
				Expect(err).To(BeNil())
				Expect(first.Output).To(BeEmpty())

				snapshotPath := SweepGateSnapshotPath(state, sweepGateEquivSubject)
				prev := SweepGateLoadSnapshot(snapshotPath)
				Expect(prev).NotTo(BeNil())
				Expect(prev.Tasks["Deferred Row"].Deferred).To(BeTrue())

				// The manager round's manager-predispatch overwrites the shared snapshot
				// with deferred=false at its own instant.
				overwritten := prev.Tasks
				row := overwritten["Deferred Row"]
				row.Deferred = false
				overwritten["Deferred Row"] = row
				Expect(SweepGateSaveSnapshot(
					snapshotPath, overwritten, "", nil, libtime.DateTime(now),
				)).To(Succeed())

				now = time.Date(2026, 12, 29, 18, 8, 47, 0, time.UTC)
				// Keep the page fresh so the idle-stuck rule stays quiet and the
				// assertion isolates the defer due event.
				client.tasks[0].UpdatedAt = now.Format(time.RFC3339)
				second, err := classifier.Classify(
					ctx, sweepGateEquivSubject, "private-personal", "", state,
				)
				Expect(err).To(BeNil())
				Expect(second.ExitCode).To(Equal(sweepGateClassifyActionableCode))
				Expect(second.Output).To(Equal("defer due: Deferred Row"))

				// The classifier's own state now records the due row.
				Expect(SweepGateLoadClassifierDeferred(
					SweepGateClassifierDeferredPath(state, sweepGateEquivSubject),
				)).To(HaveKeyWithValue("Deferred Row", false))
			},
		)

		It(
			"falls back to the shared snapshot's bit for a row the classifier state does not know",
			func() {
				prev := map[string]sweepGateSnapshotTask{
					"Known":   {Status: "in_progress", Deferred: false},
					"Unknown": {Status: "in_progress", Deferred: true},
				}
				overlaid := sweepGateWithClassifierDeferred(prev, map[string]bool{"Known": true})
				Expect(overlaid["Known"].Deferred).To(BeTrue())
				Expect(overlaid["Unknown"].Deferred).To(BeTrue())
				// The caller's map is not mutated.
				Expect(prev["Known"].Deferred).To(BeFalse())
			},
		)
	})
})
