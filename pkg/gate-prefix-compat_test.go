// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// These specs use only the pre-fix public API, so they compile and run against
// both origin/master and this branch: they are the SC5 before/after pair.

type compatLiveChecker struct{}

func (compatLiveChecker) IsLive(_ context.Context, _ string) bool { return true }

func (compatLiveChecker) Liveness(_ context.Context, _ string) pkg.SessionLiveness {
	return pkg.LiveSessionLiveness
}

var _ = Describe("terminal lookup failure (pre-fix compatible)", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("returns a retry verdict when ps fails instead of refusing as no-terminal", func() {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		sessionsDir := filepath.Join(home, ".claude", "sessions")
		Expect(os.MkdirAll(sessionsDir, 0o755)).To(Succeed())
		body := `{"sessionId":"` + sessionID + `","pid":` + strconv.Itoa(os.Getpid()) +
			`,"entrypoint":"cli","cwd":"/tmp"}`
		Expect(os.WriteFile(
			filepath.Join(sessionsDir, strconv.Itoa(os.Getpid())+".json"),
			[]byte(body), 0o600,
		)).To(Succeed())
		binDir := GinkgoT().TempDir()
		Expect(os.WriteFile(
			filepath.Join(binDir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o755,
		)).To(Succeed())
		GinkgoT().Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		writer := pkg.NewWrapperPaneTextWriter(pkg.NewPaneClient("http://127.0.0.1:1"))
		carrier := pkg.NewPaneCarrier(writer, nil, nil, nil)
		delivery := &pkg.PaneDelivery{
			SessionID:       sessionID,
			Pane:            0,
			StoreItemID:     "abcdef0123456789",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		}
		verdict, reason := carrier.TypeIntoPane(context.Background(), delivery, "allow", false)
		Expect(verdict).To(Equal(pkg.DeliveryRetry), "reason: "+reason)
		Expect(reason).To(ContainSubstring("terminal lookup failed"))
	})
})

var _ = Describe("unbound headless permission card (pre-fix compatible)", func() {
	It("refuses a board answer to a card that has no bound gate", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = db.Close() }()
		clock := libtime.NewCurrentDateTime()
		store := pkg.NewAttentionStore(
			db, pkg.NewItemIDGenerator(), compatLiveChecker{}, clock,
			libtime.Duration(15*60*1e9),
		)
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "gate-held-1",
			InterruptClass:  "approve",
			Payload:         "Bash: ls -la",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			WorkerMode:      pkg.HeadlessWorkerMode,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(HaveOccurred(),
			"an unbound headless permission card must refuse a board answer")
	})
})
