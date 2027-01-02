// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"errors"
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

var _ = Describe("AttentionBoardReadHandler record card join and backing", func() {
	var (
		store      *mocks.AttentionStore
		records    *mocks.SessionRecordStore
		provenance *mocks.ProvenanceResolver
		vaultDir   string
		now        libtime.DateTime
		window     libtime.Duration
	)

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.PendingDeliveriesForReturns(map[pkg.ItemID]*pkg.PendingDelivery{}, nil)
		records = &mocks.SessionRecordStore{}
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		vaultDir = filepath.Join(GinkgoT().TempDir(), "Personal")
		now = libtime.DateTime(time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC))
		window = libtime.Duration(60 * time.Second)
	})

	readBoard := func() []pkg.BoardItem {
		projector := pkg.NewSessionRecordProjector(
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now }),
			window,
		)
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

	record := func(sessionID, questionID string, channel pkg.SessionRecordQuestionChannel) pkg.SessionRecord {
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			Owner:       "operator",
			SessionType: pkg.HeadlessSessionRecordSessionType,
			Activity:    pkg.BusySessionRecordActivity,
			Question: &pkg.SessionRecordQuestion{
				ID:      questionID,
				Kind:    pkg.PermissionSessionRecordQuestionKind,
				Text:    "question " + questionID,
				Channel: channel,
			},
			ObservedAt: now,
		}
	}

	It("keeps the store item id of an unstamped hook card joined by dedup key", func() {
		records.ListReturns(pkg.SessionRecords{
			record("s1", "q-unstamped", pkg.PermissionToolSessionRecordQuestionChannel),
		}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-store-id",
			ProducerID:      "s1",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:s1",
			DedupKey:        "q-unstamped",
			Payload:         "question q-unstamped",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			WorkerMode:      pkg.HeadlessWorkerMode,
			Target:          pkg.OperatorTarget,
			RequestID:       "req-1",
			CreatedAt:       now,
		}}, nil)

		board := readBoard()
		Expect(board).To(HaveLen(1))
		Expect(board[0].QuestionID).To(Equal("q-unstamped"))
		Expect(board[0].ItemID).To(Equal(pkg.ItemID("card-store-id")))
		Expect(board[0].Board.QuestionBacked).To(BeTrue())
	})

	It("drops a hook card whose record shows the question closed", func() {
		closed := record("s1", "q-closed", pkg.PermissionToolSessionRecordQuestionChannel)
		closed.Question = nil
		closed.Activity = pkg.IdleSessionRecordActivity
		closed.Closed = &pkg.SessionRecordClosed{QuestionID: "q-closed", By: "pane"}
		records.ListReturns(pkg.SessionRecords{closed}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-closed",
			ProducerID:      "s1",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:s1",
			Payload:         "closed",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			QuestionID:      "q-closed",
			CreatedAt:       now,
		}}, nil)

		Expect(readBoard()).To(BeEmpty())
	})

	It("keeps an operator-targeted hook card when its session has no record yet", func() {
		records.ListReturns(pkg.SessionRecords{}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-lag",
			ProducerID:      "s1",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:s1",
			Payload:         "lagging",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			QuestionID:      "q-lag",
			CreatedAt:       now,
		}}, nil)

		board := readBoard()
		Expect(board).To(HaveLen(1))
		Expect(board[0].QuestionID).To(Equal("q-lag"))
	})

	It(
		"keeps an operator-targeted card from a manager-owned record and hides its manager-targeted twin",
		func() {
			managerOwned := record(
				"s-mgr",
				"q-escalated",
				pkg.PermissionToolSessionRecordQuestionChannel,
			)
			managerOwned.Owner = "goal:Some Goal"
			records.ListReturns(pkg.SessionRecords{managerOwned}, nil)
			operatorCard := pkg.Item{
				ItemID:          "card-escalated",
				ProducerID:      "s-mgr",
				ProducerKind:    pkg.SessionProducerKind,
				ProvenanceClass: pkg.HookProvenanceClass,
				LivenessRef:     "session:s-mgr",
				Payload:         "escalated",
				State:           pkg.OpenState,
				AnswerMechanism: pkg.MessageAnswerMechanism,
				Target:          pkg.OperatorTarget,
				QuestionID:      "q-escalated",
				CreatedAt:       now,
			}
			store.ReadBoardReturns(pkg.Items{operatorCard}, nil)

			board := readBoard()
			Expect(board).To(HaveLen(1))
			Expect(board[0].QuestionID).To(Equal("q-escalated"))
			Expect(board[0].Board.QuestionBacked).To(BeTrue())

			// The same manager-owned record with a manager-targeted card is not the
			// operator's.
			managerCard := operatorCard
			managerCard.Target = pkg.Target("goal:Some Goal")
			store.ReadBoardReturns(pkg.Items{managerCard}, nil)
			Expect(readBoard()).To(BeEmpty())
		},
	)

	It("advertises release only for a backed permission card on a permission channel", func() {
		records.ListReturns(pkg.SessionRecords{
			record("s-unbacked", "q-unbacked", pkg.PermissionToolSessionRecordQuestionChannel),
			record("s-backed", "q-backed", pkg.HookPermissionSessionRecordQuestionChannel),
		}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-backed",
			ProducerID:      "s-backed",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:s-backed",
			Payload:         "question q-backed",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			WorkerMode:      pkg.HeadlessWorkerMode,
			Target:          pkg.OperatorTarget,
			RequestID:       "req-1",
			QuestionID:      "q-backed",
			CreatedAt:       now,
		}}, nil)

		board := readBoard()
		byQuestion := make(map[string]pkg.BoardItem, len(board))
		for _, entry := range board {
			byQuestion[entry.QuestionID] = entry
		}
		Expect(byQuestion).To(HaveKey("q-unbacked"))
		Expect(byQuestion).To(HaveKey("q-backed"))
		Expect(byQuestion["q-unbacked"].Board.QuestionBacked).To(BeFalse())
		Expect(byQuestion["q-unbacked"].Board.CanRelease).To(BeFalse())
		Expect(byQuestion["q-backed"].Board.QuestionBacked).To(BeTrue())
		Expect(byQuestion["q-backed"].Board.CanRelease).To(BeTrue())
	})

	It("keeps a backed permission card off the release path on a non-permission channel", func() {
		records.ListReturns(pkg.SessionRecords{
			record("s-pane", "q-pane", pkg.PaneSessionRecordQuestionChannel),
		}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-pane",
			ProducerID:      "s-pane",
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     "session:s-pane",
			Payload:         "question q-pane",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.PermissionAnswerMechanism,
			WorkerMode:      pkg.HeadlessWorkerMode,
			Target:          pkg.OperatorTarget,
			RequestID:       "req-1",
			QuestionID:      "q-pane",
			CreatedAt:       now,
		}}, nil)

		board := readBoard()
		Expect(board).To(HaveLen(1))
		Expect(board[0].Board.QuestionBacked).To(BeTrue())
		Expect(board[0].Board.QuestionChannel).To(Equal("pane"))
		Expect(board[0].Board.CanRelease).To(BeFalse())
	})

	It("falls back to the store items when the record store cannot be read", func() {
		records.ListReturns(nil, errors.New("record store down"))
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "cron-1",
			ProducerID:      "fleet-keeper",
			ProducerKind:    pkg.CronProducerKind,
			ProvenanceClass: pkg.ExplicitProvenanceClass,
			Payload:         "cron card",
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			CreatedAt:       now,
		}}, nil)

		board := readBoard()
		Expect(board).To(HaveLen(1))
		Expect(board[0].ItemID).To(Equal(pkg.ItemID("cron-1")))
	})

	It("serves a record missing role or owner on the operator board (R16 fail-open)", func() {
		r := record("s-r16", "q-r16", pkg.PermissionToolSessionRecordQuestionChannel)
		r.Role = ""
		r.Owner = ""
		records.ListReturns(pkg.SessionRecords{r}, nil)
		store.ReadBoardReturns(pkg.Items{}, nil)

		board := readBoard()
		Expect(board).To(HaveLen(1))
		Expect(board[0].QuestionID).To(Equal("q-r16"))
	})
})
