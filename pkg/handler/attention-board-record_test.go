// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("AttentionBoardReadHandler session-record cards", func() {
	var (
		store      *mocks.AttentionStore
		records    *mocks.SessionRecordStore
		provenance *mocks.ProvenanceResolver
		vaultDir   string
		now        libtime.DateTime
		window     libtime.Duration
	)

	parse := func(s string) libtime.DateTime {
		t, err := time.Parse(time.RFC3339, s)
		Expect(err).NotTo(HaveOccurred())
		return libtime.DateTime(t)
	}

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.PendingDeliveriesForReturns(map[pkg.ItemID]*pkg.PendingDelivery{}, nil)
		records = &mocks.SessionRecordStore{}
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		vaultDir = filepath.Join(GinkgoT().TempDir(), "Personal")
		now = parse("2026-12-25T20:00:00Z")
		window = libtime.Duration(60 * time.Second)
	})

	clock := func() libtime.CurrentDateTimeGetter {
		return libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
	}

	readBoard := func() []pkg.BoardItem {
		projector := pkg.NewSessionRecordProjector(clock(), window)
		httpHandler := handler.NewAttentionBoardReadHandler(
			store, nil, provenance, false, vaultDir,
			handler.WithSessionRecords(records, projector),
		)
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var decoded []pkg.BoardItem
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(Succeed())
		return decoded
	}

	openRecord := func(sessionID, questionID, owner string, kind pkg.SessionRecordQuestionKind, channel pkg.SessionRecordQuestionChannel) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			Owner:       owner,
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Activity:    pkg.BusySessionRecordActivity,
			Question: &pkg.SessionRecordQuestion{
				ID:      questionID,
				Kind:    kind,
				Text:    "question " + questionID,
				Channel: channel,
			},
			ObservedAt: now,
		}
	}

	hookCard := func(itemID, questionID, sessionID string) pkg.Item {
		return pkg.Item{
			ItemID:          pkg.ItemID(itemID),
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			Payload:         pkg.Payload("question " + questionID),
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			QuestionID:      questionID,
			CreatedAt:       now,
		}
	}

	It("serves exactly the operator-routed open questions and keeps a plain item", func() {
		records.ListReturns(pkg.SessionRecords{
			openRecord(
				"s1",
				"q1",
				"operator",
				pkg.PermissionSessionRecordQuestionKind,
				pkg.PermissionToolSessionRecordQuestionChannel,
			),
			openRecord(
				"s2",
				"q2",
				"operator",
				pkg.ChoiceSessionRecordQuestionKind,
				pkg.PaneSessionRecordQuestionChannel,
			),
			openRecord(
				"s3",
				"q3",
				"operator",
				pkg.CloserSessionRecordQuestionKind,
				pkg.PaneSessionRecordQuestionChannel,
			),
			openRecord(
				"s4",
				"q-mgr",
				"goal:Some Goal",
				pkg.PermissionSessionRecordQuestionKind,
				pkg.PermissionToolSessionRecordQuestionChannel,
			),
			{
				SessionID:   "s5",
				Role:        pkg.WorkerSessionRecordRole,
				Owner:       "operator",
				SessionType: pkg.HeadlessSessionRecordSessionType,
				Activity:    pkg.IdleSessionRecordActivity,
				Closed:      &pkg.SessionRecordClosed{QuestionID: "q-closed", By: "pane"},
				ObservedAt:  now,
			},
		}, nil)
		cronItem := pkg.Item{
			ItemID:          "cron-1",
			ProducerID:      "fleet-keeper",
			ProducerKind:    pkg.CronProducerKind,
			ProvenanceClass: pkg.ExplicitProvenanceClass,
			Payload:         pkg.Payload("cron card"),
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			CreatedAt:       now,
		}
		// The manager-routed question's store card is targeted at the manager,
		// so the operator board must not render it.
		managerCard := hookCard("card-q-mgr", "q-mgr", "s4")
		managerCard.Target = pkg.Target("goal:Some Goal")
		store.ReadBoardReturns(pkg.Items{
			hookCard("card-q1", "q1", "s1"),
			hookCard("card-q2", "q2", "s2"),
			hookCard("card-q3", "q3", "s3"),
			managerCard,
			hookCard("card-q-closed", "q-closed", "s5"),
			cronItem,
		}, nil)

		board := readBoard()

		questionIDs := make(map[string]bool, len(board))
		itemIDs := make(map[pkg.ItemID]bool, len(board))
		for _, entry := range board {
			itemIDs[entry.ItemID] = true
			if entry.QuestionID != "" {
				questionIDs[entry.QuestionID] = true
			}
		}
		Expect(questionIDs).To(Equal(map[string]bool{"q1": true, "q2": true, "q3": true}))
		Expect(itemIDs).To(HaveKey(pkg.ItemID("cron-1")), "the plain cron item stays listed")
		Expect(
			itemIDs,
		).NotTo(HaveKey(pkg.ItemID("card-q-mgr")), "a manager-routed question stays off the board")
		Expect(itemIDs).NotTo(HaveKey(pkg.ItemID("card-q-closed")), "a closed question has no card")
		Expect(board).To(HaveLen(4))
	})

	It("renders unknown past the freshness window and the activity inside it", func() {
		fresh := openRecord(
			"s-fresh",
			"q-fresh",
			"operator",
			pkg.PermissionSessionRecordQuestionKind,
			pkg.PermissionToolSessionRecordQuestionChannel,
		)
		fresh.ObservedAt = libtime.DateTime(now.Time().Add(-60 * time.Second))
		stale := openRecord(
			"s-stale",
			"q-stale",
			"operator",
			pkg.PermissionSessionRecordQuestionKind,
			pkg.PermissionToolSessionRecordQuestionChannel,
		)
		stale.ObservedAt = libtime.DateTime(now.Time().Add(-61 * time.Second))
		// A stale record whose question has no attention-store card has no
		// answer control and no card to hide, so the board omits it rather
		// than serving a card the operator cannot clear until retention prunes
		// the record.
		staleUnbacked := openRecord(
			"s-stale-unbacked",
			"q-stale-unbacked",
			"operator",
			pkg.PermissionSessionRecordQuestionKind,
			pkg.PermissionToolSessionRecordQuestionChannel,
		)
		staleUnbacked.ObservedAt = libtime.DateTime(now.Time().Add(-61 * time.Second))
		records.ListReturns(pkg.SessionRecords{fresh, stale, staleUnbacked}, nil)
		store.ReadBoardReturns(pkg.Items{
			hookCard("card-q-stale", "q-stale", "s-stale"),
		}, nil)

		board := readBoard()
		byQuestion := make(map[string]pkg.BoardView, len(board))
		for _, entry := range board {
			byQuestion[entry.QuestionID] = entry.Board
		}
		Expect(byQuestion).To(HaveKey("q-fresh"))
		Expect(byQuestion).To(HaveKey("q-stale"))
		Expect(byQuestion).NotTo(HaveKey("q-stale-unbacked"))
		Expect(byQuestion["q-fresh"].Activity).To(Equal("busy"))
		Expect(byQuestion["q-stale"].Activity).To(Equal("unknown"))
		Expect(byQuestion["q-stale"].QuestionBacked).To(BeTrue())
	})

	It("carries question.channel and gates can_release on a permission channel", func() {
		records.ListReturns(pkg.SessionRecords{
			openRecord(
				"s-none",
				"q-none",
				"operator",
				pkg.PermissionSessionRecordQuestionKind,
				pkg.NoSessionRecordQuestionChannel,
			),
			openRecord(
				"s-hook",
				"q-hook",
				"operator",
				pkg.PermissionSessionRecordQuestionKind,
				pkg.HookPermissionSessionRecordQuestionChannel,
			),
		}, nil)
		store.ReadBoardReturns(pkg.Items{}, nil)

		board := readBoard()
		byQuestion := make(map[string]pkg.BoardView, len(board))
		for _, entry := range board {
			byQuestion[entry.QuestionID] = entry.Board
		}
		Expect(byQuestion["q-none"].QuestionChannel).To(Equal("none"))
		Expect(byQuestion["q-none"].CanRelease).To(BeFalse())
		Expect(byQuestion["q-hook"].QuestionChannel).To(Equal("hook-permission"))
		// Record-only cards carry no backing store item, so they advertise no
		// release (the answer POST would find no item).
		Expect(byQuestion["q-hook"].QuestionBacked).To(BeFalse())
		Expect(byQuestion["q-hook"].CanRelease).To(BeFalse())
	})
})
