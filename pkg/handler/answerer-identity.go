// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/subtle"
	"net/http"
	"sync"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// BoardTokenHeader is the header the board page's own JavaScript sends. The
// token is minted by the controller at start and injected into the page it
// serves, so holding it is evidence the request came from a page the controller
// handed out — not from a caller that chose a header.
const BoardTokenHeader = "X-Board-Token" //nolint:gosec // a header name, not a credential

// AnswererOutcome is what the controller could establish about the caller.
//
// Unavailable is deliberately its own outcome rather than a flavour of
// Unverified: "the registry could not be read" is a fact about the controller,
// and collapsing it into "not a member" would report a broken controller as a
// hostile caller. Enforcement treats the two the same; the observe log must not.
type AnswererOutcome int

const (
	// AnswererVerified means a check passed for the channel the caller claimed.
	AnswererVerified AnswererOutcome = iota
	// AnswererUnverified means the controller could read the evidence and it
	// did not support the claim.
	AnswererUnverified
	// AnswererUnavailable means the controller could not read the evidence.
	AnswererUnavailable
)

// String renders the outcome for a log line.
func (o AnswererOutcome) String() string {
	switch o {
	case AnswererVerified:
		return "verified"
	case AnswererUnavailable:
		return "unavailable"
	default:
		return "unverified"
	}
}

// AnswererIdentity is who the controller could prove sent a request, as
// distinct from who the body claimed.
type AnswererIdentity struct {
	// Arm is the identity the controller derived: "operator" when the board
	// token matched, otherwise the claimed arm.
	Arm string
	// Outcome is what the check established. Only AnswererVerified licenses
	// recording the claimed arm as proven.
	Outcome AnswererOutcome
	// Reason names which check passed or why none did, so the observe log is
	// reconcilable against the caller inventory without reading the request.
	Reason string
}

// Presented is what the request carried, already extracted, so the request path
// can capture four strings and hand the work to the observer.
type Presented struct {
	// BoardToken is the operator page's token, from X-Board-Token.
	BoardToken string
	// Declared is the answered_by the body claimed.
	Declared string
	// ResolvedBy is the session the body named, empty for a spawned child.
	ResolvedBy string
	// ChildSession and ChildToken are the pair a spawned child presents, since
	// it has no CLAUDE_CODE_SESSION_ID to put in ResolvedBy.
	ChildSession string
	ChildToken   string
}

// AnswererVerifier derives the answerer's identity from the request itself.
type AnswererVerifier interface {
	Verify(req *http.Request, declaredAnsweredBy string, resolvedBy string) AnswererIdentity
	// VerifyValues is Verify over the values already extracted, so the caller
	// can capture them cheaply on the request path and do the work elsewhere.
	VerifyValues(presented Presented) AnswererIdentity
}

// sessionPresence is the readable-aware listing the registry already offers.
// It is asserted for rather than added to SessionLivenessChecker so the four
// existing implementors (including the mocks) keep compiling; a checker that
// does not implement it falls back to IsLive and reports a miss as unverified
// rather than unavailable.
type sessionPresence interface {
	LiveSessions(ctx context.Context) (pkg.SessionIDs, bool)
}

// BoardTokenVerifier verifies the two channels that can carry an answer: the
// operator's board page (a token minted at start) and a session (a `resolved_by`
// that is a live member of the registry).
//
// ⚠️ Proof must match the CLAIMED channel. A live session proves a session
// answered; it proves nothing about an operator claim, because any live worker
// could otherwise declare `operator` and have the declaration marked verified —
// which would suppress the very audit entry the observe build exists to write.
type BoardTokenVerifier struct {
	// BoardToken is minted per process start. Empty disables the operator
	// channel check, which is what a build with no page to serve should do.
	BoardToken string
	// Liveness resolves a session id against the registry. Nil disables the
	// session channel check.
	Liveness pkg.SessionLivenessChecker
	// ChildTokens holds the tokens minted for spawned children. Nil disables the
	// child channel, which is what a build with no spawn path should do.
	ChildTokens *ChildTokenRegistry
}

// Verify derives the identity from the request.
func (v *BoardTokenVerifier) Verify(
	req *http.Request,
	declaredAnsweredBy string,
	resolvedBy string,
) AnswererIdentity {
	return v.VerifyValues(Presented{
		BoardToken:   req.Header.Get(BoardTokenHeader),
		Declared:     declaredAnsweredBy,
		ResolvedBy:   resolvedBy,
		ChildSession: req.Header.Get(ChildSessionHeader),
		ChildToken:   req.Header.Get(ChildTokenHeader),
	})
}

// VerifyValues derives the identity from already-extracted values. It never
// trusts the declared arm: the arm is returned as proven only once a check for
// that channel has passed.
func (v *BoardTokenVerifier) VerifyValues(presented Presented) AnswererIdentity {
	presentedToken := presented.BoardToken
	declaredAnsweredBy := presented.Declared
	resolvedBy := presented.ResolvedBy
	if v == nil {
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererUnavailable,
			Reason:  "no verifier configured",
		}
	}
	// A spawned child presents a token minted for it at spawn, because Claude
	// Code strips CLAUDE_CODE_SESSION_ID from a child — which is why these
	// answers carried no resolved_by. The pair proves the child's own identity,
	// so it does not collapse into its parent.
	if resolvedBy == "" && presented.ChildSession != "" && presented.ChildToken != "" {
		if v.ChildTokens.Verify(presented.ChildSession, presented.ChildToken) {
			return AnswererIdentity{
				Arm:     presented.ChildSession,
				Outcome: AnswererVerified,
				Reason:  "child token matched",
			}
		}
		return AnswererIdentity{
			Arm:     presented.ChildSession,
			Outcome: AnswererUnverified,
			Reason:  "child token does not match the session it names",
		}
	}

	// The operator channel is the only proof an operator claim can carry.
	if pkg.IsOperatorArm(declaredAnsweredBy) {
		return v.verifyOperatorChannel(presentedToken, declaredAnsweredBy)
	}

	// Every other arm is proven by a live session, never by the board token —
	// a page cannot speak for a session.
	if resolvedBy == "" {
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererUnverified,
			Reason:  "no resolved_by and the arm is not an operator arm",
		}
	}
	if v.Liveness == nil {
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererUnavailable,
			Reason:  "no session registry configured",
		}
	}
	if presence, ok := v.Liveness.(sessionPresence); ok {
		ids, readable := presence.LiveSessions(context.Background())
		if !readable {
			return AnswererIdentity{
				Arm:     declaredAnsweredBy,
				Outcome: AnswererUnavailable,
				Reason:  "session registry unreadable",
			}
		}
		if ids.Contains(resolvedBy) {
			return AnswererIdentity{
				Arm:     declaredAnsweredBy,
				Outcome: AnswererVerified,
				Reason:  "resolved_by is a live session",
			}
		}
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererUnverified,
			Reason:  "resolved_by is not a member of the session registry",
		}
	}
	// A checker with no readable-aware listing cannot tell "gone" from
	// "unreadable", so a positive answer is the only one it can support.
	if v.Liveness.IsLive(context.Background(), resolvedBy) {
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererVerified,
			Reason:  "resolved_by is live",
		}
	}
	return AnswererIdentity{
		Arm:     declaredAnsweredBy,
		Outcome: AnswererUnavailable,
		Reason:  "liveness checker cannot distinguish absent from unreadable",
	}
}

// verifyOperatorChannel proves an operator claim through the operator's own
// channel. Nothing else can: a live session proves a session answered.
func (v *BoardTokenVerifier) verifyOperatorChannel(
	presentedToken string,
	declaredAnsweredBy string,
) AnswererIdentity {
	if v.BoardToken == "" {
		return AnswererIdentity{
			Arm:     declaredAnsweredBy,
			Outcome: AnswererUnavailable,
			Reason:  "operator arm claimed but no board token is configured",
		}
	}
	if subtle.ConstantTimeCompare([]byte(presentedToken), []byte(v.BoardToken)) == 1 {
		return AnswererIdentity{
			Arm:     "operator",
			Outcome: AnswererVerified,
			Reason:  "board token matched",
		}
	}
	return AnswererIdentity{
		Arm:     declaredAnsweredBy,
		Outcome: AnswererUnverified,
		Reason:  "operator arm claimed without a matching board token",
	}
}

// answerObservation is what the request path captures: four strings and an id,
// nothing that requires the request to stay alive.
type answerObservation struct {
	itemID    pkg.ItemID
	presented Presented
}

// IdentityEntry is one answerer-identity observation, as a value rather than a
// format string.
//
// ⚠️ It exists because the line is a criterion: a spec cannot read glog's files,
// so a line nobody can assert against is a line nobody can prove. Both outcomes
// travel through it — a verified answer writes the same line as a refused one,
// with Outcome naming which happened — so a reader counts verified answers
// instead of inferring them from the absence of failures.
type IdentityEntry struct {
	// ItemID is the card the answer named.
	ItemID pkg.ItemID
	// Declared is the arm the body claimed, evidence and never proof.
	Declared string
	// Derived is the arm the check established.
	Derived string
	// Outcome is what the check established.
	Outcome AnswererOutcome
	// Reason names which check passed or why none did.
	Reason string
}

// IdentityLogger records one answerer-identity observation.
//
// It is a port for the same reason RefusalLogger is one, and it must never be
// able to fail the answer: the answer has already settled by the time it is
// called. Implementations are expected to swallow their own failures, and the
// observer recovers a panic regardless.
type IdentityLogger interface {
	Observed(entry IdentityEntry)
}

// NewGlogIdentityLogger returns the production sink: one V(1) line per
// observation, verified or not.
func NewGlogIdentityLogger() IdentityLogger {
	return glogIdentityLogger{}
}

// glogIdentityLogger writes the observation to glog.
type glogIdentityLogger struct{}

// Observed writes the line and swallows a sink failure.
//
// glog's own writers can abort the process on an I/O error; an audit line must
// not be able to do that, so the write is guarded the same way the observer's
// is. The format is unchanged from the failure-only line this replaces, which
// is what keeps both outcomes greppable under one `answerer identity` prefix.
func (glogIdentityLogger) Observed(entry IdentityEntry) {
	defer func() { _ = recover() }()
	glog.V(1).Infof(
		"answerer identity %s item=%q declared=%q derived=%q reason=%q",
		entry.Outcome.String(),
		entry.ItemID.String(),
		entry.Declared,
		entry.Derived,
		entry.Reason,
	)
}

// AnswererObserver records answerer identities off the settlement path.
//
// ⚠️ It exists because observation must never change which answer settles. The
// verification it defers can take registry locks, scan a directory, or block on
// a log sink; running that inline let a competing answer win the compare-and-set
// while the first waited, or let a panicking verifier escape into the handler.
// So the request path does one non-blocking send, and everything else happens on
// a single worker that recovers its own panics.
type AnswererObserver struct {
	verifier    AnswererVerifier
	identityLog IdentityLogger
	drops       pkg.AnswererObservationCounter
	queue       chan answerObservation
	once        sync.Once
	dropped     uint64
	mu          sync.Mutex
}

// AnswererObserverOption configures an observer without widening the
// constructor every caller already uses.
type AnswererObserverOption func(*AnswererObserver)

// WithIdentityLogger overrides the sink an observation is written to, so a spec
// can read the entry back instead of asserting against a glog file.
func WithIdentityLogger(logger IdentityLogger) AnswererObserverOption {
	return func(o *AnswererObserver) {
		if logger != nil {
			o.identityLog = logger
		}
	}
}

// WithObservationDropCounter makes a dropped observation countable.
//
// ⚠️ Without it a drop is invisible: the observer writes no line when the queue
// is full, so a missing `answerer identity` line cannot be told apart from a
// verified one. The counter is the observable, and it is incremented on the same
// non-blocking path the drop happens on.
func WithObservationDropCounter(counter pkg.AnswererObservationCounter) AnswererObserverOption {
	return func(o *AnswererObserver) {
		o.drops = counter
	}
}

// NewAnswererObserver creates an observer with a bounded queue. A full queue
// drops the observation rather than blocking the answer: losing an audit line is
// recoverable, delaying a settlement is not.
func NewAnswererObserver(
	verifier AnswererVerifier,
	size int,
	options ...AnswererObserverOption,
) *AnswererObserver {
	if size <= 0 {
		size = 1024
	}
	observer := &AnswererObserver{
		verifier:    verifier,
		identityLog: NewGlogIdentityLogger(),
		queue:       make(chan answerObservation, size),
	}
	for _, option := range options {
		option(observer)
	}
	return observer
}

// Dropped is the number of observations this observer has dropped.
func (o *AnswererObserver) Dropped() uint64 {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dropped
}

// Start runs the worker until ctx is done. Calling it twice is a no-op.
func (o *AnswererObserver) Start(ctx context.Context) {
	if o == nil {
		return
	}
	o.once.Do(func() {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case obs, ok := <-o.queue:
					if !ok {
						return
					}
					o.record(obs)
				}
			}
		}()
	})
}

// Observe enqueues without blocking. A nil observer, or a full queue, is a
// drop — the answer path must not depend on this succeeding.
//
// ⚠️ A drop is counted, never logged here: this branch is the one place the
// answer path must stay free of I/O, and a log sink can block. The counter is
// the observable — without it a missing line reads as verified, dropped, or not
// wired, three states a reader cannot tell apart.
func (o *AnswererObserver) Observe(itemID pkg.ItemID, presented Presented) {
	if o == nil {
		return
	}
	select {
	case o.queue <- answerObservation{itemID: itemID, presented: presented}:
	default:
		o.mu.Lock()
		o.dropped++
		o.mu.Unlock()
		if o.drops != nil {
			o.drops.AnswererObservationDroppedTotalCounterInc()
		}
	}
}

// record does the verification and the logging, and survives either failing.
//
// ⚠️ Every outcome is written, verified included. Returning early on a verified
// identity made the observe build report zero verified answers for a correct
// token path — the measurement this build exists to produce could not exist.
func (o *AnswererObserver) record(obs answerObservation) {
	defer func() {
		if r := recover(); r != nil {
			// A panic here is a bug in the verifier or the sink, not a reason to
			// take the process down: the answer already settled.
			o.nonfatalLog("answerer observation panicked: %v", r)
		}
	}()
	identity := o.verifier.VerifyValues(obs.presented)
	o.identityLog.Observed(IdentityEntry{
		ItemID:   obs.itemID,
		Declared: obs.presented.Declared,
		Derived:  identity.Arm,
		Outcome:  identity.Outcome,
		Reason:   identity.Reason,
	})
}

// nonfatalLog writes a line and swallows a sink failure. glog's own writers can
// abort the process on an I/O error; an audit line must not be able to do that.
func (o *AnswererObserver) nonfatalLog(format string, args ...any) {
	defer func() { _ = recover() }()
	glog.V(1).Infof(format, args...)
}

// ObserveAnswererIdentity is the inline fallback used where no observer is
// wired — the specs and any caller that has not moved to the observer yet. It
// logs synchronously and is not on the production answer path.
//
// ⚠️ Like the observer's worker, it writes the verified outcome too: the two
// paths must agree, or a build that falls back here would look like a build
// with a broken token check.
func ObserveAnswererIdentity(
	ctx context.Context,
	itemID pkg.ItemID,
	declaredAnsweredBy string,
	identity AnswererIdentity,
) {
	NewGlogIdentityLogger().Observed(IdentityEntry{
		ItemID:   itemID,
		Declared: declaredAnsweredBy,
		Derived:  identity.Arm,
		Outcome:  identity.Outcome,
		Reason:   identity.Reason,
	})
}
