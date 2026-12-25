// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/attnlog"
)

var _ = Describe("PermissionDecisionLog", func() {
	const sessionID = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"

	var ctx context.Context
	var path string
	var now time.Time

	writeRow := func(row map[string]any) {
		encoded, err := json.Marshal(row)
		Expect(err).NotTo(HaveOccurred())
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = file.Close() }()
		_, err = file.Write(append(encoded, '\n'))
		Expect(err).NotTo(HaveOccurred())
	}

	permissionRecord := func(command string) pkg.EventIngestRecord {
		detail := attnlog.ScrubDetail("Bash: " + command)
		stored := detail
		if runes := []rune(stored); len(runes) > attnlog.DetailLimit {
			stored = string(runes[:attnlog.DetailLimit])
		}
		ts := float64(now.UnixNano()) / float64(time.Second)
		return pkg.EventIngestRecord{
			ItemID:    attnlog.EventItemID(sessionID, "permission", detail),
			SessionID: sessionID,
			Kind:      "permission",
			TS:        &ts,
			Open:      true,
			Detail:    stored,
		}
	}

	decisionRow := func(command string, at time.Time) map[string]any {
		return map[string]any{
			"ts":         at.Format("2006-01-02T15:04:05.000Z07:00"),
			"agent":      sessionID,
			"request_id": "req-1",
			"tool":       "Bash",
			"key":        command,
			"decision":   "allow",
			"decided_by": "policy",
			"via":        "wrapper",
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = time.Now()
		path = filepath.Join(GinkgoT().TempDir(), "permissions.jsonl")
	})

	It("matches a policy decision recorded at the ask", func() {
		writeRow(decisionRow("ls -la", now))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeTrue())
	})

	It("matches a manager decision recorded after the ask", func() {
		writeRow(decisionRow("ls -la", now.Add(30*time.Second)))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeTrue())
	})

	It("ignores an escalated row that carries no decision", func() {
		row := decisionRow("ls -la", now)
		row["decision"] = nil
		row["decided_by"] = "escalated"
		writeRow(row)
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeFalse(),
			"an escalated prompt is still waiting for a manager, not decided")
	})

	It("ignores a decision for a different command", func() {
		writeRow(decisionRow("ls -la", now))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("rm -rf /tmp/x"), time.Time{})).To(BeFalse())
	})

	It("ignores a decision for another session", func() {
		row := decisionRow("ls -la", now)
		row["agent"] = "bbbbbbbb-2222-3333-4444-cccccccccccc"
		writeRow(row)
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeFalse())
	})

	It("ignores a decision recorded long before the ask", func() {
		writeRow(decisionRow("ls -la", now.Add(-10*time.Minute)))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeFalse())
	})

	It("proves a cut command by the event's item id", func() {
		command := "echo " + strings.Repeat("a", 5000)
		writeRow(decisionRow(command, now))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		record := permissionRecord(command)

		Expect(len([]rune(record.Detail))).To(Equal(attnlog.DetailLimit))
		Expect(log.Decided(ctx, record, time.Time{})).To(BeTrue(),
			"the full command is proven against the event's dedup key, never a prefix")
	})

	It("ignores a cut command that differs only after the cut", func() {
		command := "echo " + strings.Repeat("a", 5000)
		writeRow(decisionRow(command, now))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		other := "echo " + strings.Repeat("a", 4000) + "b"

		Expect(log.Decided(ctx, permissionRecord(other), time.Time{})).To(BeFalse(),
			"two commands sharing their first 4000 characters must not match")
	})

	It("reads a decision appended after the first read", func() {
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		record := permissionRecord("ls -la")
		Expect(log.Decided(ctx, record, time.Time{})).To(BeFalse())

		writeRow(decisionRow("ls -la", now))
		Expect(log.Decided(ctx, record, time.Time{})).To(BeTrue(),
			"the reader tails the log and sees a row appended after its first read")
	})

	It("re-reads from the tail when the log is replaced by a shorter file", func() {
		long := "echo old " + strings.Repeat("x", 200)
		writeRow(decisionRow(long, now))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())
		Expect(log.Decided(ctx, permissionRecord(long), time.Time{})).To(BeTrue())

		Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
		writeRow(decisionRow("ls -la", now))
		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeTrue())
	})

	It("answers not decided when the log file is missing", func() {
		log := pkg.NewPermissionDecisionLog(
			filepath.Join(GinkgoT().TempDir(), "absent.jsonl"),
			libtime.NewCurrentDateTime(),
		)

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeFalse())
	})

	It("ignores a decision row older than the hook-write lag", func() {
		writeRow(decisionRow("ls -la", now.Add(-3*time.Second)))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeFalse(),
			"a row recorded long before the ask belongs to an earlier identical prompt")
	})

	It("matches a decision row within the hook-write lag", func() {
		writeRow(decisionRow("ls -la", now.Add(-1*time.Second)))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), time.Time{})).To(BeTrue(),
			"the wrapper decides before the hook writes its event line")
	})

	It("ignores a decision row recorded before the previous identical prompt's close", func() {
		writeRow(decisionRow("ls -la", now.Add(-1*time.Second)))
		log := pkg.NewPermissionDecisionLog(path, libtime.NewCurrentDateTime())

		Expect(log.Decided(ctx, permissionRecord("ls -la"), now)).To(BeFalse(),
			"a row older than the previous ask's close is a stale row from that ask")
	})
})
