// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/handler"
)

// fakeVerifier lets a spec make the verifier slow or hostile, which is the
// whole point of moving observation off the settlement path.
type fakeVerifier struct {
	onVerify      func()
	panicOnVerify bool
}

func (f *fakeVerifier) Verify(*http.Request, string, string) handler.AnswererIdentity {
	return f.VerifyValues(handler.Presented{})
}

func (f *fakeVerifier) VerifyValues(_ handler.Presented) handler.AnswererIdentity {
	if f.panicOnVerify {
		panic("boom")
	}
	if f.onVerify != nil {
		f.onVerify()
	}
	return handler.AnswererIdentity{Outcome: handler.AnswererUnverified}
}

// fixedVerifier returns one identity whatever it is asked, so a spec can pin
// what the observer does with an outcome rather than re-testing the verifier.
type fixedVerifier struct {
	identity handler.AnswererIdentity
}

func (f *fixedVerifier) Verify(*http.Request, string, string) handler.AnswererIdentity {
	return f.identity
}

func (f *fixedVerifier) VerifyValues(handler.Presented) handler.AnswererIdentity {
	return f.identity
}

// identityRecorder captures what the observer wrote, so a spec can assert the
// line the production sink would have emitted. Without the port there is
// nothing to assert against — glog's files are not readable from a spec, which
// is why the port exists.
type identityRecorder struct {
	entries []handler.IdentityEntry
}

func (r *identityRecorder) Observed(entry handler.IdentityEntry) {
	r.entries = append(r.entries, entry)
}

// dropCounter records the drops the observer published.
type dropCounter struct {
	calls int
}

func (c *dropCounter) AnswererObservationDroppedTotalCounterInc() {
	c.calls++
}

var _ = Describe("BoardTokenVerifier", func() {
	request := func(boardToken string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/1.0/attention/x/answer", nil)
		if boardToken != "" {
			req.Header.Set(handler.BoardTokenHeader, boardToken)
		}
		return req
	}

	It("leaves a bare operator declaration unverified when no token is configured", func() {
		verifier := &handler.BoardTokenVerifier{}
		got := verifier.Verify(request(""), "operator", "")
		Expect(got.Outcome).To(Equal(handler.AnswererUnavailable))
		Expect(got.Arm).To(Equal("operator"))
	})

	It("verifies the operator channel when the board token matches", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		got := verifier.Verify(request("s3cret"), "operator", "")
		Expect(got.Outcome).To(Equal(handler.AnswererVerified))
		Expect(got.Arm).To(Equal("operator"))
	})

	It("refuses a wrong board token", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		got := verifier.Verify(request("wrong"), "operator", "")
		Expect(got.Outcome).To(Equal(handler.AnswererUnverified))
	})

	It("refuses an explicitly empty header", func() {
		verifier := &handler.BoardTokenVerifier{BoardToken: "s3cret"}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set(handler.BoardTokenHeader, "")
		Expect(verifier.Verify(req, "operator", "").Outcome).To(Equal(handler.AnswererUnverified))
	})

	// ⚠️ The channel must match the claim. A live session proves a session
	// answered; it proves nothing about an operator claim, and treating it as
	// proof would suppress the audit line for exactly the attacker this exists
	// to catch.
	It("does not verify an operator claim from a live session", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		verifier := &handler.BoardTokenVerifier{Liveness: liveness}
		got := verifier.Verify(request(""), "operator", "session-42")
		Expect(got.Outcome).NotTo(Equal(handler.AnswererVerified))
	})

	It("verifies a manager answer whose resolved_by is a live session", func() {
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		verifier := &handler.BoardTokenVerifier{Liveness: liveness}
		got := verifier.Verify(request(""), "supervisor", "session-42")
		Expect(got.Outcome).To(Equal(handler.AnswererVerified))
		Expect(got.Arm).To(Equal("supervisor"))
	})

	It("reports a manager answer without a resolved_by as unverified", func() {
		verifier := &handler.BoardTokenVerifier{}
		got := verifier.Verify(request(""), "supervisor", "")
		Expect(got.Outcome).To(Equal(handler.AnswererUnverified))
	})
})

var _ = Describe("AnswererObserver", func() {
	// A verifier that blocks: the answer path must not wait for it.
	blockingVerifier := func(release chan struct{}) handler.AnswererVerifier {
		return &fakeVerifier{onVerify: func() { <-release }}
	}

	It("does not block the caller when the verifier is slow", func() {
		release := make(chan struct{})
		observer := handler.NewAnswererObserver(blockingVerifier(release), 4)
		observer.Start(context.Background())

		done := make(chan struct{})
		go func() {
			observer.Observe(pkg.ItemID("i1"), handler.Presented{Declared: "operator"})
			close(done)
		}()
		Eventually(done, time.Second).Should(BeClosed())
		close(release)
	})

	It("survives a panicking verifier", func() {
		observer := handler.NewAnswererObserver(&fakeVerifier{panicOnVerify: true}, 4)
		observer.Start(context.Background())
		// A panic inside the worker must not take the process down; if it did,
		// this spec would never reach its assertion.
		observer.Observe(pkg.ItemID("i2"), handler.Presented{Declared: "operator"})
		Consistently(func() bool { return true }, 100*time.Millisecond).Should(BeTrue())
	})

	// ⚠️ The observe build exists to produce a reading, and returning early on a
	// verified identity made that reading impossible: a correct token path wrote
	// no line at all, so "0 verified, ever" was what a working build printed.
	// Both outcomes must reach the same line, under the same prefix.
	It("writes a line for a verified answer, so a correct token path is observable", func() {
		recorder := &identityRecorder{}
		observer := handler.NewAnswererObserver(
			&fixedVerifier{identity: handler.AnswererIdentity{
				Arm:     "operator",
				Outcome: handler.AnswererVerified,
				Reason:  "board token matched",
			}},
			4,
			handler.WithIdentityLogger(recorder),
		)
		observer.Start(context.Background())
		observer.Observe(pkg.ItemID("i-verified"), handler.Presented{Declared: "operator"})

		Eventually(func() int { return len(recorder.entries) }, time.Second).Should(Equal(1))
		entry := recorder.entries[0]
		Expect(entry.Outcome).To(Equal(handler.AnswererVerified))
		Expect(entry.ItemID).To(Equal(pkg.ItemID("i-verified")))
		Expect(entry.Declared).To(Equal("operator"))
		Expect(entry.Derived).To(Equal("operator"))
		Expect(entry.Reason).To(Equal("board token matched"))
	})

	It("writes a line for an unverified answer, on the same path", func() {
		recorder := &identityRecorder{}
		observer := handler.NewAnswererObserver(
			&fixedVerifier{identity: handler.AnswererIdentity{
				Arm:     "operator",
				Outcome: handler.AnswererUnverified,
				Reason:  "operator arm claimed without a matching board token",
			}},
			4,
			handler.WithIdentityLogger(recorder),
		)
		observer.Start(context.Background())
		observer.Observe(pkg.ItemID("i-unverified"), handler.Presented{Declared: "operator"})

		Eventually(func() int { return len(recorder.entries) }, time.Second).Should(Equal(1))
		Expect(recorder.entries[0].Outcome).To(Equal(handler.AnswererUnverified))
	})

	// ⚠️ A full queue drops the observation and writes no line, so without a
	// count a missing line is indistinguishable from a verified one. The drop
	// must also stay off the settlement path: Observe returns regardless.
	It("counts an observation dropped on a full queue and still returns", func() {
		counter := &dropCounter{}
		// Never started: the queue is unread, so the second send finds it full —
		// the same `default:` branch a saturated worker takes, with no race.
		observer := handler.NewAnswererObserver(
			&fakeVerifier{},
			1,
			handler.WithObservationDropCounter(counter),
		)

		done := make(chan struct{})
		go func() {
			observer.Observe(pkg.ItemID("i-first"), handler.Presented{})
			observer.Observe(pkg.ItemID("i-dropped"), handler.Presented{})
			close(done)
		}()
		Eventually(done, time.Second).Should(BeClosed())

		Expect(counter.calls).To(Equal(1))
		Expect(observer.Dropped()).To(Equal(uint64(1)))
	})
})
