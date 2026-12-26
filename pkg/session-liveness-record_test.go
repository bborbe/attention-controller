// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// SC4: the liveness read is served from the session record. The registry
// directory is unreadable (a regular file, so OpenRoot fails), and no pane or
// transcript source is wired — the three sources that fail — yet the record
// answers live for a fresh session, unknown for a stale one and exited for an
// exited one. The pre-fix reader consulted only the unreadable registry and
// answered live for all three.
var _ = Describe("session liveness from the session record", func() {
	var (
		ctx      context.Context
		now      libtime.DateTime
		window   libtime.Duration
		records  *mocks.SessionRecordStore
		checker  pkg.SessionLivenessChecker
		sessions string
	)

	newChecker := func(dir string) pkg.SessionLivenessChecker {
		c := pkg.NewSessionLivenessChecker(dir)
		projector := pkg.NewSessionRecordProjector(
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now }),
			window,
		)
		setter, ok := c.(interface {
			SetSessionRecords(pkg.SessionRecordStore, pkg.SessionRecordProjector)
		})
		Expect(ok).To(BeTrue())
		setter.SetSessionRecords(records, projector)
		return c
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC))
		window = libtime.Duration(60 * time.Second)
		records = &mocks.SessionRecordStore{}
		// The registry path is a regular file, so every registry read fails.
		sessions = filepath.Join(GinkgoT().TempDir(), "sessions")
		Expect(os.WriteFile(sessions, []byte("not a directory"), 0o600)).To(Succeed())
		checker = newChecker(sessions)
	})

	record := func(sessionID string, age time.Duration, activity pkg.SessionRecordActivity) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Activity:    activity,
			ObservedAt:  libtime.DateTime(now.Time().Add(-age)),
		}
	}

	It("answers live, unknown and exited from the record with the registry unreadable", func() {
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			switch id {
			case "fresh":
				return record("fresh", 30*time.Second, pkg.BusySessionRecordActivity), true, nil
			case "stale":
				return record("stale", 61*time.Second, pkg.BusySessionRecordActivity), true, nil
			case "exited":
				return record("exited", time.Second, pkg.ExitedSessionRecordActivity), true, nil
			}
			return pkg.SessionRecord{}, false, nil
		})

		Expect(checker.Liveness(ctx, "fresh")).To(Equal(pkg.LiveSessionLiveness))
		Expect(checker.Liveness(ctx, "stale")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(checker.Liveness(ctx, "exited")).To(Equal(pkg.ExitedSessionLiveness))
		// IsLive keeps its fail-open bool over the tri-state: only exited is dead.
		Expect(checker.IsLive(ctx, "fresh")).To(BeTrue())
		Expect(checker.IsLive(ctx, "stale")).To(BeTrue())
		Expect(checker.IsLive(ctx, "exited")).To(BeFalse())
	})

	It("places the freshness boundary at the window", func() {
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			if id == "edge" {
				return record("edge", 60*time.Second, pkg.BusySessionRecordActivity), true, nil
			}
			return record("past", 61*time.Second, pkg.BusySessionRecordActivity), true, nil
		})

		Expect(checker.Liveness(ctx, "edge")).To(Equal(pkg.LiveSessionLiveness))
		Expect(checker.Liveness(ctx, "past")).To(Equal(pkg.UnknownSessionLiveness))
	})

	It("keeps an exited record exited past the freshness window", func() {
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			return record(id, 120*time.Second, pkg.ExitedSessionRecordActivity), true, nil
		})

		Expect(checker.Liveness(ctx, "exited-old")).To(Equal(pkg.ExitedSessionLiveness))
		Expect(checker.IsLive(ctx, "exited-old")).To(BeFalse())
	})

	It("answers unknown and live (fail-open) when the record store errors", func() {
		records.GetReturns(pkg.SessionRecord{}, false, errors.New("store down"))

		Expect(checker.Liveness(ctx, "any")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(checker.IsLive(ctx, "any")).To(BeTrue())
	})

	It("reads a stale record as unknown even when a readable registry disagrees", func() {
		registryDir := GinkgoT().TempDir()
		// A readable registry holding another session does not turn a stale
		// record into exited: a record past the window reads unknown.
		Expect(os.WriteFile(
			filepath.Join(registryDir, "12345.json"),
			[]byte(`{"sessionId":"other","status":"busy"}`),
			0o600,
		)).To(Succeed())
		readable := newChecker(registryDir)
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			return record(id, 120*time.Second, pkg.BusySessionRecordActivity), true, nil
		})

		Expect(readable.Liveness(ctx, "gone")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(readable.IsLive(ctx, "gone")).To(BeTrue())
	})

	It("reads a stale record as unknown even when the readable registry still holds it", func() {
		registryDir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(registryDir, "12345.json"),
			[]byte(`{"sessionId":"still-live","status":"busy"}`),
			0o600,
		)).To(Succeed())
		readable := newChecker(registryDir)
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			return record(id, 120*time.Second, pkg.BusySessionRecordActivity), true, nil
		})

		Expect(readable.Liveness(ctx, "still-live")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(readable.IsLive(ctx, "still-live")).To(BeTrue())
	})
})

// The absent-record and stale-record fallbacks share one registry rule: a
// readable listing proves presence or absence, an unreadable one proves nothing.
var _ = Describe("session liveness registry fallback", func() {
	var (
		ctx      context.Context
		now      libtime.DateTime
		window   libtime.Duration
		records  *mocks.SessionRecordStore
		checker  pkg.SessionLivenessChecker
		sessions string
	)

	newChecker := func(dir string) pkg.SessionLivenessChecker {
		c := pkg.NewSessionLivenessChecker(dir)
		projector := pkg.NewSessionRecordProjector(
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now }),
			window,
		)
		setter, ok := c.(interface {
			SetSessionRecords(pkg.SessionRecordStore, pkg.SessionRecordProjector)
		})
		Expect(ok).To(BeTrue())
		setter.SetSessionRecords(records, projector)
		return c
	}

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC))
		window = libtime.Duration(60 * time.Second)
		records = &mocks.SessionRecordStore{}
		records.GetReturns(pkg.SessionRecord{}, false, nil)
		sessions = GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(sessions, "12345.json"),
			[]byte(`{"sessionId":"present","status":"busy"}`),
			0o600,
		)).To(Succeed())
		checker = newChecker(sessions)
	})

	It("reads a session in the readable registry as live when it has no record", func() {
		Expect(checker.Liveness(ctx, "present")).To(Equal(pkg.LiveSessionLiveness))
		Expect(checker.IsLive(ctx, "present")).To(BeTrue())
	})

	It("reads a session absent from the readable registry as exited when it has no record", func() {
		Expect(checker.Liveness(ctx, "absent")).To(Equal(pkg.ExitedSessionLiveness))
		Expect(checker.IsLive(ctx, "absent")).To(BeFalse())
	})

	It("reads unknown when the registry is unreadable and the session has no record", func() {
		bad := filepath.Join(GinkgoT().TempDir(), "sessions")
		Expect(os.WriteFile(bad, []byte("not a directory"), 0o600)).To(Succeed())
		unreadable := newChecker(bad)
		Expect(unreadable.Liveness(ctx, "absent")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(unreadable.IsLive(ctx, "absent")).To(BeTrue())
	})
})
