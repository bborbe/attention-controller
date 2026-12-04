// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/subtle"
	"net/http"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// BoardTokenHeader is the header the board page's own JavaScript sends. The
// token is minted by the controller at start and injected into the page it
// serves, so holding it is evidence the request came from a page the controller
// handed out — not from a caller that chose a header.
const BoardTokenHeader = "X-Board-Token" //nolint:gosec // a header name, not a credential

// AnswererIdentity is who the controller could prove sent a request, as
// distinct from who the body claimed. Arm is what the controller is willing to
// record; Verified says whether a check passed rather than a declaration
// arrived.
type AnswererIdentity struct {
	// Arm is the identity the controller derived: "operator" when the board
	// token matched, the declared arm when a resolved_by proved out, and the
	// declared arm unverified otherwise.
	Arm string
	// Verified is true only when a check passed. It is the fact the enforcing
	// build refuses on; the observing build logs it and refuses nothing.
	Verified bool
	// Reason names which check passed or why none did, so the observe log is
	// reconcilable against the caller inventory without reading the request.
	Reason string
}

// AnswererVerifier derives the answerer's identity from the request itself.
//
// It exists because the answer handler used to take the answerer's word for it:
// `answered_by` arrived in the body and the operator tier was a string match on
// it, so any local process could answer an operator-tier card by declaring the
// arm. A verifier answers the question the body cannot — is the caller who it
// says it is — and the handler records the result beside the declared value.
type AnswererVerifier interface {
	Verify(req *http.Request, declaredAnsweredBy string, resolvedBy string) AnswererIdentity
}

// BoardTokenVerifier verifies the two channels that can carry an answer: the
// operator's board page (a token minted at start and injected into that page)
// and a manager-tier session (a `resolved_by` that is live in the session
// registry).
//
// What it does not do, stated here because the distinction is the whole
// contract: it does not stop a process that reads the operator's channel — the
// served page, the controller's memory, or a browser profile. A same-user
// attacker is outside what a local check can decide, and the threat model says
// so. It stops a script that declares the arm, and an agent session that calls
// the API as a convenience.
type BoardTokenVerifier struct {
	// BoardToken is minted per process start. Empty disables the operator
	// channel check, which is what a build with no page to serve should do.
	BoardToken string
	// Liveness resolves a session id against the registry. Nil disables the
	// manager-tier check.
	Liveness pkg.SessionLivenessChecker
}

// Verify derives the identity. It never trusts the declared arm: the arm is
// returned only once a check has passed, and the reason names which one.
func (v *BoardTokenVerifier) Verify(
	req *http.Request,
	declaredAnsweredBy string,
	resolvedBy string,
) AnswererIdentity {
	if v == nil {
		return AnswererIdentity{
			Arm:      declaredAnsweredBy,
			Verified: false,
			Reason:   "no verifier configured",
		}
	}
	if v.BoardToken != "" {
		presented := req.Header.Get(BoardTokenHeader)
		if subtle.ConstantTimeCompare([]byte(presented), []byte(v.BoardToken)) == 1 {
			// The board token wins over a declared arm: a page that holds the
			// token is the operator's channel whatever the body says, and the
			// controller records the channel rather than the claim.
			return AnswererIdentity{Arm: "operator", Verified: true, Reason: "board token matched"}
		}
	}
	if resolvedBy != "" && v.Liveness != nil && v.Liveness.IsLive(req.Context(), resolvedBy) {
		return AnswererIdentity{
			Arm:      declaredAnsweredBy,
			Verified: true,
			Reason:   "resolved_by is a live session",
		}
	}
	return AnswererIdentity{
		Arm:      declaredAnsweredBy,
		Verified: false,
		Reason:   "no board token, and resolved_by is absent or not a live session",
	}
}

// ObserveAnswererIdentity records a write whose declared identity could not be
// verified.
//
// Release 1 observes only: this logs and refuses nothing. The log line is the
// inventory's check — a legitimate caller that shows up here is a caller that
// is not ready for enforcement — so it names the item, the declared arm, the
// derived arm and the reason, and carries no token or other credential.
func ObserveAnswererIdentity(
	ctx context.Context,
	itemID pkg.ItemID,
	declaredAnsweredBy string,
	identity AnswererIdentity,
) {
	if identity.Verified {
		return
	}
	glog.V(1).Infof(
		"answerer identity unverified item=%s declared=%q derived=%q reason=%q",
		itemID,
		declaredAnsweredBy,
		identity.Arm,
		identity.Reason,
	)
}
