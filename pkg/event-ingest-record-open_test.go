// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// These specs drive the WHOLE event path — the event-log lines, the ingest
// job's decode and forward, the sink, and the real store — so the card's state
// asserted is the store's own, not a fake's recording. The case is the one
// measured on 2026-12-24 on a live card: a machine message starts a new turn,
// the hook's open slot moves on and writes a `SupersededByNewItem` close, while
// the session record writer still names the closer question open. The record is
// the question-id authority, so the slot supersede must not end the card.
var _ = Describe("Event ingest keeps a question open while the record names it", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.AttentionStore
	var stateDir string
	var recordStore *mocks.SessionRecordStore

	const sessionID = "11111111-1111-4111-8111-111111111111"
	const hookItemID = "q-closer-1"
	const closerID = sessionID + ":closer:1700000000.000000"

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).NotTo(HaveOccurred())
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store = pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*time.Minute),
			managerTierPermissionStoreOptions()...,
		)
		stateDir, err = os.MkdirTemp("", "event-ingest-record-")
		Expect(err).NotTo(HaveOccurred())
		recordStore = &mocks.SessionRecordStore{}
	})

	AfterEach(func() {
		_ = os.RemoveAll(stateDir)
		Expect(db.Close()).To(BeNil())
	})

	writeEvents := func(lines ...string) {
		path := filepath.Join(stateDir, sessionID+".events.jsonl")
		Expect(os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)).To(Succeed())
	}

	openLine := `{"item_id":"` + hookItemID + `","session_id":"` + sessionID +
		`","kind":"question","detail":"pick — 1. TEST yes · 2. TEST no",` +
		`"options":[{"label":"TEST yes"},{"label":"TEST no"}],` +
		`"ts":1700000000,"event":"Stop","type":"open"}`

	closeLine := func(closedBy string) string {
		return `{"item_id":"` + hookItemID + `","session_id":"` + sessionID +
			`","ts":1700000020,"closed_by":"` + closedBy +
			`","superseded_by":"idle-1"}`
	}

	recordWith := func(
		question *pkg.SessionRecordQuestion,
		observedAt time.Time,
	) pkg.SessionRecord {
		at := libtime.DateTime(observedAt)
		return pkg.SessionRecord{
			SessionID:   sessionID,
			SessionType: pkg.TabSessionRecordSessionType,
			Activity:    pkg.BusySessionRecordActivity,
			Question:    question,
			ObservedAt:  at,
		}
	}

	openQuestion := func(id string) *pkg.SessionRecordQuestion {
		openedAt := libtime.DateTime(time.Unix(1700000000, 0).UTC())
		return &pkg.SessionRecordQuestion{
			ID:       id,
			Kind:     pkg.CloserSessionRecordQuestionKind,
			Channel:  pkg.PaneSessionRecordQuestionChannel,
			OpenedAt: &openedAt,
		}
	}

	ingest := func(options ...pkg.StoreEventSinkOption) {
		sink := pkg.NewEventIngestSink(store, nil, stateDir, nil, options...)
		job := pkg.NewEventIngestJob(stateDir, sink, nil, time.Hour)
		Expect(job.IngestOnce(ctx)).To(Succeed())
	}

	recordOptions := func() []pkg.StoreEventSinkOption {
		return []pkg.StoreEventSinkOption{
			pkg.WithEventIngestSessionRecordReader(recordStore),
			pkg.WithEventIngestSessionRecordProjector(
				pkg.NewSessionRecordProjector(
					libtime.NewCurrentDateTime(),
					libtime.Duration(60*time.Second),
				),
			),
		}
	}

	ingestWith := func(rec pkg.SessionRecord) {
		recordStore.GetReturns(rec, true, nil)
		ingest(recordOptions()...)
	}

	cardState := func() pkg.State {
		items, err := store.History(ctx, 10, 0)
		Expect(err).NotTo(HaveOccurred())
		for _, item := range items {
			if item.DedupKey == pkg.DedupKey(hookItemID) {
				return item.State
			}
		}
		keys := make([]string, 0, len(items))
		for _, item := range items {
			keys = append(keys, string(item.DedupKey)+"="+string(item.State))
		}
		Fail("the question card was not created; history: " + strings.Join(keys, ", "))
		return ""
	}

	It(
		"keeps the card open when a SupersededByNewItem close arrives and the live record names the question open",
		func() {
			writeEvents(openLine, closeLine("SupersededByNewItem"))
			ingestWith(recordWith(openQuestion(closerID), time.Now()))

			Expect(cardState()).To(Equal(pkg.OpenState),
				"the record names the question open; the slot supersede must not end the card")
		},
	)

	It("closes the card when the record moved on to a newer question", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		ingestWith(recordWith(
			openQuestion(sessionID+":closer:1700000030.000000"), time.Now(),
		))

		Expect(cardState()).To(Equal(pkg.ClosedState))
	})

	It("closes the card when the record is stale", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		ingestWith(recordWith(openQuestion(closerID), time.Now().Add(-10*time.Minute)))

		Expect(cardState()).To(Equal(pkg.ClosedState),
			"a stale record is a snapshot, not a statement about now")
	})

	It("closes the card when the record no longer names the question open", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		ingestWith(recordWith(nil, time.Now()))

		Expect(cardState()).To(Equal(pkg.ClosedState))
	})

	It("still applies a close that is not a slot supersede", func() {
		writeEvents(openLine, closeLine("SessionEnd"))
		ingestWith(recordWith(openQuestion(closerID), time.Now()))

		Expect(cardState()).To(Equal(pkg.ClosedState))
	})

	It("keeps the card open when the record names the question by the card's dedup key", func() {
		// A permission card's expiry is its ask time plus the park bound, so the
		// ask time must be now — a fixed 2023 ts makes the card expire at once.
		permissionOpen := fmt.Sprintf(
			`{"item_id":%q,"session_id":%q,"kind":"permission","detail":"Bash: ls","ts":%.0f,"type":"open"}`,
			hookItemID,
			sessionID,
			float64(time.Now().Unix()),
		)
		writeEvents(permissionOpen, closeLine("SupersededByNewItem"))
		openedAt := libtime.DateTime(time.Unix(1700000000, 0).UTC())
		ingestWith(recordWith(&pkg.SessionRecordQuestion{
			ID:       hookItemID,
			Kind:     pkg.PermissionSessionRecordQuestionKind,
			Channel:  pkg.HookPermissionSessionRecordQuestionChannel,
			OpenedAt: &openedAt,
		}, time.Now()))

		Expect(cardState()).To(Equal(pkg.OpenState),
			"a hook card with no tool_use_id carries the open line's item id as its question id")
	})

	It(
		"closes the card when the record names a closer whose turn key equals the close line's ts",
		func() {
			writeEvents(openLine, closeLine("SupersededByNewItem"))
			ingestWith(recordWith(
				openQuestion(sessionID+":closer:1700000020.000000"), time.Now(),
			))

			Expect(cardState()).To(Equal(pkg.ClosedState),
				"the close line's ts is the close's own time, never the question's turn key")
		},
	)

	It("closes a closer card with no question id when the record names a closer", func() {
		openNoTS := `{"item_id":"` + hookItemID + `","session_id":"` + sessionID +
			`","kind":"question","detail":"pick — 1. TEST yes · 2. TEST no",` +
			`"event":"Stop","type":"open"}`
		writeEvents(openNoTS, closeLine("SupersededByNewItem"))
		ingestWith(recordWith(openQuestion(closerID), time.Now()))

		Expect(cardState()).To(Equal(pkg.ClosedState),
			"without an open-line ts the card carries no closer id to match")
	})

	It("closes the card when the record read fails", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		recordStore.GetReturns(pkg.SessionRecord{}, false, errors.New("record store down"))
		ingest(recordOptions()...)

		Expect(cardState()).To(Equal(pkg.ClosedState),
			"a failed read leaves today's close applied rather than inventing a keep")
	})

	It("closes the card when the session has no record", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		recordStore.GetReturns(pkg.SessionRecord{}, false, nil)
		ingest(recordOptions()...)

		Expect(cardState()).To(Equal(pkg.ClosedState))
	})

	It("closes the card when no record projector is attached", func() {
		writeEvents(openLine, closeLine("SupersededByNewItem"))
		recordStore.GetReturns(recordWith(openQuestion(closerID), time.Now()), true, nil)
		ingest(pkg.WithEventIngestSessionRecordReader(recordStore))

		Expect(cardState()).To(Equal(pkg.ClosedState),
			"without a projector the record is not consulted and the close applies as before")
	})
})
