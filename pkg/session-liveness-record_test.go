// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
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
		reader   interface {
			Liveness(context.Context, string) pkg.SessionLiveness
		}
		sessions string
	)

	BeforeEach(func() {
		ctx = context.Background()
		now = libtime.DateTime(time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC))
		window = libtime.Duration(60 * time.Second)
		records = &mocks.SessionRecordStore{}
		// The registry path is a regular file, so every registry read fails.
		sessions = filepath.Join(GinkgoT().TempDir(), "sessions")
		Expect(os.WriteFile(sessions, []byte("not a directory"), 0o600)).To(Succeed())
		checker = pkg.NewSessionLivenessChecker(sessions)
		projector := pkg.NewSessionRecordProjector(
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now }),
			window,
		)
		setter, ok := checker.(interface {
			SetSessionRecords(pkg.SessionRecordStore, pkg.SessionRecordProjector)
		})
		Expect(ok).To(BeTrue())
		setter.SetSessionRecords(records, projector)
		var isReader bool
		reader, isReader = checker.(interface {
			Liveness(context.Context, string) pkg.SessionLiveness
		})
		Expect(isReader).To(BeTrue())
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

		Expect(reader.Liveness(ctx, "fresh")).To(Equal(pkg.LiveSessionLiveness))
		Expect(reader.Liveness(ctx, "stale")).To(Equal(pkg.UnknownSessionLiveness))
		Expect(reader.Liveness(ctx, "exited")).To(Equal(pkg.ExitedSessionLiveness))
	})

	It("places the freshness boundary at the window", func() {
		records.GetCalls(func(_ context.Context, id string) (pkg.SessionRecord, bool, error) {
			if id == "edge" {
				return record("edge", 60*time.Second, pkg.BusySessionRecordActivity), true, nil
			}
			return record("past", 61*time.Second, pkg.BusySessionRecordActivity), true, nil
		})

		Expect(reader.Liveness(ctx, "edge")).To(Equal(pkg.LiveSessionLiveness))
		Expect(reader.Liveness(ctx, "past")).To(Equal(pkg.UnknownSessionLiveness))
	})
})
