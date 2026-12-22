// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"net/http"

	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/factory"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// registerAttentionAPIRoutes wires the JSON business endpoints under
// /api/1.0/attention. The push entry point takes a producer's declaration;
// nothing scrapes a pane, a hook event or a rendered closer line.
//
// They are registered in one place because gorilla mux matches in registration
// order and the literal paths must precede the /{itemID} routes: registered
// after them, `/api/1.0/attention/history` would resolve as an item whose id is
// literally `history`. Keeping the block whole is what makes that ordering
// visible; scattering the calls across the caller is how it gets broken
// silently, and the failure is a 404 on a working endpoint rather than a
// compile error.
func registerAttentionAPIRoutes(
	router *mux.Router,
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	ttsURL string,
	liveness pkg.SessionLivenessChecker,
	boardToken string,
	childTokens *handler.ChildTokenRegistry,
	spawnerToken string,
	counters pkg.AnswererCounters,
) {
	// The spawner binds a token to the child it just created.
	//
	// ⚠️ Mounted whenever a registry exists, NOT only when a spawner credential
	// does. Gating the route on the credential made an unconfigured deployment
	// answer 404 — indistinguishable from a wrong URL — and that is exactly how
	// the child-token binding went missing in production: the spawner POSTed here,
	// got a 404, treated it as non-fatal, and every session-record write for that
	// child was refused 403 thereafter with nothing naming the cause. The handler
	// already fails closed (503 "child token registration is disabled" when no
	// spawner token is configured), so mounting it unconditionally cannot turn
	// registration into an open door; it only makes the misconfiguration legible.
	//
	// The bearer-gated listener still passes no registry, so this stays off it.
	if childTokens != nil {
		router.Path("/api/1.0/attention-child-token").
			Methods(http.MethodPost).
			Handler(factory.CreateChildTokenPostHandler(childTokens, spawnerToken))
	}
	router.Path("/api/1.0/attention").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionPushHandler(store))
	// The arms' open read: every OPEN item, any target (operator, fleet, a
	// `goal:`/`topic:` manager), excluding `answered`. ⚠️ It is NOT the operator
	// board's population — the board renders `GET /api/1.0/attention/board`
	// (operator-targeted open rows plus the answered records it dims). The two
	// sets differ by design; see docs/attention-board.md.
	router.Path("/api/1.0/attention").
		Methods(http.MethodGet).
		Handler(factory.CreateAttentionReadHandler(store))
	// Every item regardless of state, for counting what resolved and what
	// escalated. Registered before /{itemID} so "history" is never read as
	// an item id.
	router.Path("/api/1.0/attention/history").
		Methods(http.MethodGet).
		Handler(factory.CreateAttentionHistoryHandler(store))
	// The weekly per-producer misroute count — the reader the item schema names
	// for a flag. Registered before /{itemID} for the same reason "history" is:
	// after it, "misroutes" would resolve as an item whose id is literally
	// `misroutes`, and the endpoint would 404 while looking correctly wired.
	router.Path("/api/1.0/attention/misroutes").
		Methods(http.MethodGet).
		Handler(factory.CreateAttentionMisroutesHandler(store))
	router.Path("/api/1.0/attention/{itemID}/answer").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionAnswerHandlerWithLiveness(store, liveness, boardToken, childTokens, counters))
	// Retry delivery re-evaluates the session and resets the retry schedule for
	// the current answer generation; it never re-posts the answer. The store
	// write notifies the delivery arm, so the retry takes effect without a tick.
	router.Path("/api/1.0/attention/{itemID}/retry-delivery").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionRetryDeliveryHandler(store, nil, libtime.NewCurrentDateTime()))
	// The live-invocation claim. A hook registers here before it waits, so the
	// answer route can tell a board answer with a waiting prompt from one
	// without — the condition behind "the board cannot release this prompt".
	router.Path("/api/1.0/attention/{itemID}/claim").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionClaimHandler(claims))
	router.Path("/api/1.0/attention/{itemID}/claim").
		Methods(http.MethodDelete).
		Handler(factory.CreateAttentionClaimReleaseHandler(claims))
	// Escalation is not a transition: the item stays open, and this route
	// records which session is carrying it. First to stamp wins; the loser
	// reads the item back rather than stamping over it.
	router.Path("/api/1.0/attention/{itemID}/escalate").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionEscalateHandler(store))
	router.Path("/api/1.0/attention/{itemID}/close").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionCloseHandler(store))
	// A flag is a field write on an open item, not a transition and not an
	// answer: the item stays open and answerable. Unflag clears both fields and
	// is reversible, unlike `closed`.
	router.Path("/api/1.0/attention/{itemID}/flag").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionFlagHandler(store))
	router.Path("/api/1.0/attention/{itemID}/unflag").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionUnflagHandler(store))
	// A hide takes a card off the operator's board without answering or closing
	// it: the item stays open, so a park card keeps suppressing its re-post and
	// the wake job's retract still closes it. It is not a close (which would
	// silence the gate) and not a flag (which would count a misroute that did
	// not occur). Unhide is reversible and idempotent.
	router.Path("/api/1.0/attention/{itemID}/hide").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionHideHandler(store))
	router.Path("/api/1.0/attention/{itemID}/unhide").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionUnhideHandler(store))
	// A rating is a measurement on any item state, not a transition, not an
	// answer and not a flag: it writes rating/rated_at and nothing else.
	router.Path("/api/1.0/attention/{itemID}/rate").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionRateHandler(store))
	// The seen write records that the board painted a card. The store stamps
	// displayed_at from its own clock, first write wins, and the call is LOCAL —
	// it is not forwarded upstream, unlike every other per-item write above.
	router.Path("/api/1.0/attention/{itemID}/seen").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionSeenHandler(store))
	// The delivery trail. The GET is the one query that answers "did this
	// item's answer reach the session?"; the POST is called by the arm that
	// ATTEMPTS delivery — never by the arm that records the answer, which
	// resolves a target and delivers nothing.
	router.Path("/api/1.0/attention/{itemID}/attempt").
		Methods(http.MethodGet).
		Handler(factory.CreateAttentionAttemptGetHandler(store))
	router.Path("/api/1.0/attention/{itemID}/attempt").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionAttemptRecordHandler(store))
	// Read-aloud is routed only when a tts server is configured, and the page
	// renders its control on the same condition. A control that renders while
	// its endpoint is unrouted is a value presented as working that is not.
	if ttsURL != "" {
		router.Path("/api/1.0/attention/{itemID}/speak").
			Methods(http.MethodPost).
			Handler(factory.CreateAttentionSpeakHandler(store, ttsURL))
		// The stop half of the same control, on the same condition: a
		// toggle whose stop endpoint is unrouted is a control that looks
		// like it can be stopped and cannot.
		router.Path("/api/1.0/attention/{itemID}/cancel").
			Methods(http.MethodPost).
			Handler(factory.CreateAttentionCancelHandler(ttsURL))
	}
	// Single-item read, distinct from the render path above: an arm reads
	// open items, but a caller checking a transition's outcome (or the
	// loser of an answer or escalation race reading back) needs the item
	// whatever state it is in.
	router.Path("/api/1.0/attention/{itemID}").
		Methods(http.MethodGet).
		Handler(factory.CreateAttentionGetHandler(store, claims))
}
