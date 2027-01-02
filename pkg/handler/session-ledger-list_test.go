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

	libboltkv "github.com/bborbe/boltkv"
	libhttp "github.com/bborbe/http"
	libkv "github.com/bborbe/kv"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// handlerLedgerSecondSessionID is a second well-formed id, so a list spec can
// assert that EVERY row comes back rather than that the first one does.
const handlerLedgerSecondSessionID = "66666666-6666-4666-8666-666666666666"

// ⚠️ This suite exists because the list handler had no spec at all, and it is
// the endpoint that replaces the frozen roster — the defect this whole task
// exists to close. Two of its properties are load-bearing and neither was
// asserted anywhere: it must answer an ARRAY for an empty store (the reader's
// three-state contract distinguishes `[]` from an unreachable store), and it
// must return every row inside the list window, with no LIVENESS filter — the
// window bounds the body, not the store, so a row outside it still answers the
// per-id route.
var _ = Describe("SessionLedgerListHandler", func() {
	var ctx context.Context
	var db libkv.DB
	var store pkg.SessionLedgerStore
	var counter *mocks.LedgerProjectionCounter

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		store = pkg.NewSessionLedgerStore(db)
		counter = new(mocks.LedgerProjectionCounter)
	})

	AfterEach(func() {
		Expect(db.Close()).To(BeNil())
	})

	listURL := func(target http.Handler, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		target.ServeHTTP(rec, req)
		return rec
	}

	list := func(target http.Handler) *httptest.ResponseRecorder {
		return listURL(target, "/api/1.0/session-ledger")
	}

	It("answers the stored rows with 200", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSecondSessionID))).To(BeNil())

		rec := list(handler.NewSessionLedgerListHandler(store, counter))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(
			rec.Header().Get(libhttp.ContentTypeHeaderName),
		).To(Equal(libhttp.ApplicationJSONContentType))
		Expect(rec.Body.String()).To(ContainSubstring(handlerLedgerSessionID))
		Expect(rec.Body.String()).To(ContainSubstring(handlerLedgerSecondSessionID))
	})

	// ⚠️ An empty store answers `[]`, and `null` would be a DEFECT rather than a
	// cosmetic difference: the reader that consumes this endpoint distinguishes
	// three states — a `200 []` body means "nobody has ever been spawned", while
	// an unreachable or non-array answer means UNKNOWN, and the two must never
	// collapse because UNKNOWN REFUSES a spawn where an empty ledger permits
	// one. A `null` body is neither an array nor an error, so it would land in
	// the caller's unknown branch and make a working service read as a broken
	// one — or, read the other way, make a broken fleet read as an empty one.
	It("answers an empty ARRAY — never null — for an empty store", func() {
		rec := list(handler.NewSessionLedgerListHandler(store, counter))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(MatchJSON("[]"))
	})

	// ⚠️ No liveness filter and no staleness window, unlike the heartbeat list
	// beside it. 1480 of the legacy rows still say `running` for workers long
	// dead, and a caller that needs liveness joins the heartbeat store on
	// `session_id` — so a handler that filtered on `status` here would silently
	// drop most of the fleet while looking like it worked.
	It("returns a row that still claims running and has no ended_at", func() {
		entry := storedLedgerRow(handlerLedgerSessionID)
		entry.Status = "running"
		Expect(store.Post(ctx, entry)).To(BeNil())

		rec := list(handler.NewSessionLedgerListHandler(store, counter))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(handlerLedgerSessionID))
		Expect(rec.Body.String()).To(ContainSubstring("running"))
	})

	// ⚠️ An unreadable store is a FAILURE, never an empty fleet — the same rule
	// the get handler states, and the one the readers depend on to tell
	// "nobody was spawned" from "I could not find out".
	It("answers 500 — never an empty array — when the store cannot be read", func() {
		failing := &mocks.SessionLedgerStore{}
		failing.ListJSONReturns(errors.New("store unavailable"))

		rec := list(handler.NewSessionLedgerListHandler(failing, counter))
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(rec.Body.String()).NotTo(MatchJSON("[]"))
	})

	// ⚠️ The projection must return the WHOLE population reduced, never a subset.
	// A newest-N or truncated route satisfies every other property here — a small
	// body, a fresh row, two fixtures — while every live session whose row is older
	// silently stops being counted, which is the over-spawn this task exists to
	// prevent.
	It("returns the whole population reduced to the six identity fields", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSecondSessionID))).To(BeNil())

		rec := listURL(
			handler.NewSessionLedgerListHandler(store, counter),
			"/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		var rows []map[string]json.RawMessage
		Expect(json.Unmarshal(rec.Body.Bytes(), &rows)).To(BeNil())
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row).To(HaveLen(6))
			for _, field := range pkg.SessionLedgerIdentityProjectionFields {
				Expect(row).To(HaveKey(field))
			}
			// The payloads are the reason the projection is a tenth of the body;
			// a projection that carried them would pass the length check above.
			Expect(row).NotTo(HaveKey("result"))
			Expect(row).NotTo(HaveKey("parked_permission"))
		}
	})

	It("refuses a fields value that is not exactly the identity set", func() {
		for _, value := range []string{"session_id,role", "bogus", "session_id,agent_id,role,mode,cwd"} {
			rec := listURL(
				handler.NewSessionLedgerListHandler(store, counter),
				"/api/1.0/session-ledger?fields="+value,
			)
			Expect(rec.Code).To(Equal(http.StatusBadRequest), value)
			Expect(
				rec.Body.String(),
			).To(ContainSubstring("session_id,agent_id,role,mode,cwd,label"))
		}
	})

	// ⚠️ The tick projection is the second closed set: the five fields
	// claude-supervisor's FlaggedTick decodes, and nothing else. It must return
	// the whole population, with `ended_at` present only on rows that have one
	// (it is `omitempty`, so an open row carries four keys, not five).
	It("returns the whole population reduced to the five tick fields", func() {
		open := storedLedgerRow(handlerLedgerSessionID)
		open.Status = "running"
		Expect(store.Post(ctx, open)).To(BeNil())
		ended := storedLedgerRow(handlerLedgerSecondSessionID)
		ended.Status = "done"
		endedAt := mustParseLedgerTime("2026-10-13T11:00:00Z")
		ended.EndedAt = &endedAt
		Expect(store.Post(ctx, ended)).To(BeNil())

		rec := listURL(
			handler.NewSessionLedgerListHandler(store, counter),
			"/api/1.0/session-ledger?fields=session_id,label,status,spawned_at,ended_at",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))

		var rows []map[string]json.RawMessage
		Expect(json.Unmarshal(rec.Body.Bytes(), &rows)).To(BeNil())
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row).To(HaveKey("session_id"))
			Expect(row).To(HaveKey("label"))
			Expect(row).To(HaveKey("status"))
			Expect(row).To(HaveKey("spawned_at"))
			for key := range row {
				Expect(pkg.SessionLedgerTickProjectionFields).To(ContainElement(key))
			}
			Expect(row).NotTo(HaveKey("result"))
			Expect(row).NotTo(HaveKey("agent_id"))
		}
		withEnd := 0
		for _, row := range rows {
			if _, ok := row["ended_at"]; ok {
				withEnd++
			}
		}
		Expect(withEnd).To(Equal(1))
	})

	It("accepts the tick fields in any order and counts the projection", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())
		target := handler.NewSessionLedgerListHandler(store, counter)

		rec := listURL(
			target,
			"/api/1.0/session-ledger?fields=ended_at,spawned_at,status,label,session_id",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(handlerLedgerSessionID))
		Expect(counter.LedgerProjectionRequestsTotalCounterIncCallCount()).To(Equal(1))
	})

	It("refuses a fields value that is neither closed set", func() {
		for _, value := range []string{"session_id,label,status", "session_id,label,status,spawned_at", "session_id,agent_id,status,spawned_at,ended_at"} {
			rec := listURL(
				handler.NewSessionLedgerListHandler(store, counter),
				"/api/1.0/session-ledger?fields="+value,
			)
			Expect(rec.Code).To(Equal(http.StatusBadRequest), value)
			Expect(
				rec.Body.String(),
			).To(ContainSubstring("session_id,label,status,spawned_at,ended_at"))
		}
	})

	It("accepts the six fields in any order and with repetition", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())

		rec := listURL(
			handler.NewSessionLedgerListHandler(store, counter),
			"/api/1.0/session-ledger?fields=label,cwd,mode,role,agent_id,session_id,session_id",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(handlerLedgerSessionID))
	})

	// ⚠️ Every caller that does not ask for the projection must receive exactly
	// what it received before this route existed — byte for byte, not merely an
	// equal-looking JSON document.
	It("serves the unchanged whole-array body when no fields value is given", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())

		target := handler.NewSessionLedgerListHandler(store, counter)
		Expect(listURL(target, "/api/1.0/session-ledger").Body.String()).To(
			Equal(listURL(target, "/api/1.0/session-ledger?fields=").Body.String()),
		)
	})

	It("counts a projected request and not a whole-array one", func() {
		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())
		target := handler.NewSessionLedgerListHandler(store, counter)

		listURL(target, "/api/1.0/session-ledger")
		Expect(counter.LedgerProjectionRequestsTotalCounterIncCallCount()).To(Equal(0))

		listURL(target, "/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label")
		Expect(counter.LedgerProjectionRequestsTotalCounterIncCallCount()).To(Equal(1))
	})

	It("answers an empty array for both shapes on an empty store", func() {
		target := handler.NewSessionLedgerListHandler(store, counter)
		Expect(listURL(target, "/api/1.0/session-ledger").Body.String()).To(MatchJSON("[]"))
		Expect(
			listURL(
				target,
				"/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label",
			).Body.String(),
		).To(MatchJSON("[]"))
	})

	// ⚠️ SC2(a) on the projected cache: a row written AFTER a warm read must be
	// counted on the next read. A projection served from a snapshot that never
	// invalidates would answer the first population forever, and the census would
	// authorise spawns from a fleet that no longer exists.
	It("sees a row posted after a warm projected read", func() {
		target := handler.NewSessionLedgerListHandler(store, counter)
		projection := "/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label"

		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSessionID))).To(BeNil())
		Expect(
			listURL(target, projection).Body.String(),
		).To(ContainSubstring(handlerLedgerSessionID))

		Expect(store.Post(ctx, storedLedgerRow(handlerLedgerSecondSessionID))).To(BeNil())
		Expect(
			listURL(target, projection).Body.String(),
		).To(ContainSubstring(handlerLedgerSecondSessionID))
	})

	// ⚠️ A PATCH must reach the projected fragments too — the write path updates
	// the identity cache beside the whole-row one, and a divergence between the
	// two would make the census count a role the ledger no longer holds.
	It("sees a patched role on the next projected read", func() {
		entry := storedLedgerRow(handlerLedgerSessionID)
		entry.Role = "agent"
		Expect(store.Post(ctx, entry)).To(BeNil())

		target := handler.NewSessionLedgerListHandler(store, counter)
		projection := "/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label"
		Expect(listURL(target, projection).Body.String()).To(ContainSubstring(`"role":"agent"`))

		role := json.RawMessage(`"manager"`)
		_, found, err := store.Patch(
			ctx,
			handlerLedgerSessionID,
			pkg.SessionLedgerPatch{"role": role},
		)
		Expect(err).To(BeNil())
		Expect(found).To(BeTrue())
		Expect(listURL(target, projection).Body.String()).To(ContainSubstring(`"role":"manager"`))
	})

	// ⚠️ The projected read's failure must be a 500, never a truncated 200 — the
	// same rule the whole-array path carries, and the reason both paths wrap the
	// store error instead of writing a partial body.
	It("answers 500 when the projected read fails", func() {
		failing := &mocks.SessionLedgerStore{}
		failing.ListJSONIdentityReturns(errors.New("projection unavailable"))

		rec := listURL(
			handler.NewSessionLedgerListHandler(failing, counter),
			"/api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label",
		)
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(rec.Body.String()).NotTo(MatchJSON("[]"))
	})
})
