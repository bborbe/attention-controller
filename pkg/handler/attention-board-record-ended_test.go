// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

var _ = Describe("AttentionBoardReadHandler record cards whose question ended", func() {
	const sessionID = "33333333-3333-4333-8333-333333333333"

	var (
		store      *mocks.AttentionStore
		records    *mocks.SessionRecordStore
		provenance *mocks.ProvenanceResolver
		liveness   *mocks.SessionLivenessChecker
		now        libtime.DateTime
		window     libtime.Duration
		vaultDir   string
	)

	parse := func(s string) libtime.DateTime {
		t, err := time.Parse(time.RFC3339, s)
		Expect(err).NotTo(HaveOccurred())
		return libtime.DateTime(t)
	}

	BeforeEach(func() {
		store = &mocks.AttentionStore{}
		store.ReadBoardReturns(pkg.Items{}, nil)
		store.DeliveryReportsReturns(map[pkg.ItemID]*pkg.DeliveryReport{}, nil)
		store.PendingDeliveriesForReturns(map[pkg.ItemID]*pkg.PendingDelivery{}, nil)
		records = &mocks.SessionRecordStore{}
		provenance = &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		liveness = &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		vaultDir = filepath.Join(GinkgoT().TempDir(), "Personal")
		now = parse("2026-12-25T20:00:00Z")
		window = libtime.Duration(60 * time.Second)
	})

	clock := func() libtime.CurrentDateTimeGetter {
		return libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
	}

	// transcriptChecker copies a fixture transcript under the session id and
	// builds the transcript-backed checker reading it.
	transcriptChecker := func(fixture string, live bool) pkg.QuestionEndedChecker {
		root := GinkgoT().TempDir()
		projectDir := filepath.Join(root, "project")
		Expect(os.MkdirAll(projectDir, 0o750)).To(Succeed())
		data, err := os.ReadFile(
			filepath.Join("..", "testdata", "question-transcript", fixture),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(
			filepath.Join(projectDir, sessionID+".jsonl"), data, 0o600,
		)).To(Succeed())
		liveness.IsLiveReturns(live)
		return pkg.NewQuestionTranscriptChecker(pkg.NewTranscriptReader(root), liveness)
	}

	choiceRecord := func(questionID, text, openedAt string) pkg.SessionRecord {
		opened := parse(openedAt)
		return pkg.SessionRecord{
			SessionID:   sessionID,
			Role:        pkg.WorkerSessionRecordRole,
			Owner:       "operator",
			SessionType: pkg.TabSessionRecordSessionType,
			Activity:    pkg.BusySessionRecordActivity,
			Question: &pkg.SessionRecordQuestion{
				ID:       questionID,
				Kind:     pkg.ChoiceSessionRecordQuestionKind,
				Text:     text,
				Channel:  pkg.PaneSessionRecordQuestionChannel,
				OpenedAt: &opened,
			},
			ObservedAt: now,
		}
	}

	readBoard := func(checker pkg.QuestionEndedChecker) []pkg.BoardItem {
		projector := pkg.NewSessionRecordProjector(clock(), window)
		httpHandler := handler.NewAttentionBoardReadHandler(
			store, nil, provenance, false, vaultDir,
			handler.WithSessionRecords(records, projector),
			handler.WithQuestionEndedChecker(checker),
		)
		req := httptest.NewRequest(http.MethodGet, "/api/1.0/attention/board", nil)
		resp := httptest.NewRecorder()
		httpHandler.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK), resp.Body.String())
		var decoded []pkg.BoardItem
		Expect(json.Unmarshal(resp.Body.Bytes(), &decoded)).To(Succeed())
		return decoded
	}

	questionIDs := func(board []pkg.BoardItem) map[string]bool {
		out := make(map[string]bool, len(board))
		for _, entry := range board {
			if entry.QuestionID != "" {
				out[entry.QuestionID] = true
			}
		}
		return out
	}

	Context("whose question has a closed store item", func() {
		const text = "you run: Enter in pane 208"
		closedAs := func(questionID string, reason pkg.CloseReason) {
			store.HistoryStub = func(
				_ context.Context, _ int, _ int, filters ...pkg.HistoryFilter,
			) (pkg.Items, error) {
				Expect(filters).To(HaveLen(1))
				Expect(filters[0].Producers).To(Equal([]pkg.ProducerID{sessionID}))
				if filters[0].QuestionID != questionID {
					return pkg.Items{}, nil
				}
				return pkg.Items{{
					ItemID:      "closed-item",
					QuestionID:  questionID,
					State:       pkg.ClosedState,
					CloseReason: reason,
				}}, nil
			}
		}

		It("omits a repeat the store closed as a redundant re-raise", func() {
			records.ListReturns(pkg.SessionRecords{
				choiceRecord("q-repeat", text, "2026-12-25T19:59:00Z"),
			}, nil)
			closedAs("q-repeat", pkg.RedundantReraiseCloseReason)
			Expect(questionIDs(readBoard(nil))).To(BeEmpty())
		})

		It("keeps a new question of the same session", func() {
			records.ListReturns(pkg.SessionRecords{
				choiceRecord("q-new", "Which color?", "2026-12-25T19:59:00Z"),
			}, nil)
			closedAs("q-repeat", pkg.RedundantReraiseCloseReason)
			Expect(questionIDs(readBoard(nil))).To(HaveKey("q-new"))
		})

		It("keeps a question closed for any other reason", func() {
			records.ListReturns(pkg.SessionRecords{
				choiceRecord("q-other", text, "2026-12-25T19:59:00Z"),
			}, nil)
			closedAs("q-other", pkg.NotOpenQuestionCloseReason)
			Expect(questionIDs(readBoard(nil))).To(HaveKey("q-other"))
		})

		It("keeps the card when the history cannot be read", func() {
			records.ListReturns(pkg.SessionRecords{
				choiceRecord("q-unread", text, "2026-12-25T19:59:00Z"),
			}, nil)
			store.HistoryReturns(nil, errors.New("history unavailable"))
			Expect(questionIDs(readBoard(nil))).To(HaveKey("q-unread"))
		})
	})

	It("omits a record card whose menu was cancelled", func() {
		// The record still holds the question open — a cancelled menu emits no
		// hook event — so the transcript's rejected tool_result is the only proof
		// the card is over.
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-cancelled", "Pick a color?", "2026-11-03T14:10:01Z"),
		}, nil)

		board := readBoard(transcriptChecker("rig-esc.jsonl", true))

		Expect(questionIDs(board)).NotTo(HaveKey("q-cancelled"),
			"a cancelled menu's card must leave the board")
	})

	It("omits a record card for a menu with several questions whose menu was cancelled", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-multi", "Pick a colour?", "2026-11-03T15:00:01Z"),
		}, nil)

		board := readBoard(transcriptChecker("rig-multi-esc.jsonl", true))

		Expect(questionIDs(board)).NotTo(HaveKey("q-multi"),
			"a multi-question menu's card must leave the board too")
	})

	It("omits a backed record card whose menu was cancelled", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-backed", "Pick a color?", "2026-11-03T14:10:01Z"),
		}, nil)
		store.ReadBoardReturns(pkg.Items{{
			ItemID:          "card-q-backed",
			ProducerID:      pkg.ProducerID(sessionID),
			ProducerKind:    pkg.SessionProducerKind,
			ProvenanceClass: pkg.HookProvenanceClass,
			LivenessRef:     pkg.LivenessRef("session:" + sessionID),
			Payload:         pkg.Payload("Pick a color?"),
			State:           pkg.OpenState,
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Target:          pkg.OperatorTarget,
			QuestionID:      "q-backed",
			CreatedAt:       now,
		}}, nil)

		board := readBoard(transcriptChecker("rig-esc.jsonl", true))

		Expect(questionIDs(board)).NotTo(HaveKey("q-backed"))
	})

	It("keeps a record card whose question is still open", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-open", "Pick a color?", "2026-11-03T14:40:01Z"),
		}, nil)

		board := readBoard(transcriptChecker("rig-open.jsonl", true))

		Expect(questionIDs(board)).To(HaveKey("q-open"),
			"an open question must never be removed")
	})

	It("keeps a record card when the same question text is asked again", func() {
		// The first ask was cancelled; the second, with the same text and no
		// tool_result yet, is the open question the card stands for.
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-reask", "Pick a color?", "2026-11-03T15:25:01Z"),
		}, nil)

		board := readBoard(transcriptChecker("rig-reask-open.jsonl", true))

		Expect(questionIDs(board)).To(HaveKey("q-reask"),
			"a re-ask of the same text is a new question and keeps its card")
	})

	It("keeps a record card when only the old session id reads dead", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-continued", "Pick a color?", "2026-11-03T14:40:01Z"),
		}, nil)

		board := readBoard(transcriptChecker("rig-open.jsonl", false))

		Expect(questionIDs(board)).To(HaveKey("q-continued"),
			"an open question in a continued session stays on the board")
	})

	It("keeps a record card when the transcript is missing", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-no-transcript", "Pick a color?", "2026-11-03T14:10:01Z"),
		}, nil)
		liveness.IsLiveReturns(true)
		checker := pkg.NewQuestionTranscriptChecker(
			pkg.NewTranscriptReader(GinkgoT().TempDir()), liveness,
		)

		board := readBoard(checker)

		Expect(questionIDs(board)).To(HaveKey("q-no-transcript"),
			"an unreadable transcript proves nothing and keeps the card")
	})

	It("keeps a record card when no checker is wired", func() {
		records.ListReturns(pkg.SessionRecords{
			choiceRecord("q-nil-checker", "Pick a color?", "2026-11-03T14:10:01Z"),
		}, nil)

		board := readBoard(nil)

		Expect(questionIDs(board)).To(HaveKey("q-nil-checker"))
	})
})
