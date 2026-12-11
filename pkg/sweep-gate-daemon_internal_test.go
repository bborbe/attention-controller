// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// serveDaemon starts a stub of the claude-wrapper daemon's sweep routes.
//
// digest is read per request, so a spec can move it between two ticks — the
// change the gate is supposed to report.
func serveDaemon(digest *string, subjects []string) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/1.0/sweep/subjects", func(resp http.ResponseWriter, req *http.Request) {
		resp.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(resp, `{"subjects":%s}`, marshalSubjects(subjects))
	})
	mux.HandleFunc("/api/1.0/sweep/verdict", func(resp http.ResponseWriter, req *http.Request) {
		subject := req.URL.Query().Get("subject")
		if subject == "" {
			resp.WriteHeader(http.StatusBadRequest)
			return
		}
		resp.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(
			resp,
			`{"subject":%q,"digest":%q,"recorded_at":"2026-12-11T08:00:00Z"}`,
			subject,
			*digest,
		)
	})
	return httptest.NewServer(mux)
}

// marshalSubjects renders the subject list as a JSON array.
func marshalSubjects(subjects []string) string {
	if len(subjects) == 0 {
		return "[]"
	}
	out := "["
	for i, subject := range subjects {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprintf("%q", subject)
	}
	return out + "]"
}

var _ = Describe("sweepGateDaemonSubjectLister", func() {
	// ⚠️ The daemon owns the subject set, so the lister must report exactly what
	// the daemon ticks — reporting a wider set here would re-create the duplicate
	// work this port removes.
	It("reports the daemon's subjects under the configured vault", func() {
		digest := "d1"
		server := serveDaemon(&digest, []string{"Topic A", "Topic B"})
		defer server.Close()

		subjects, err := NewSweepGateDaemonSubjectLister(
			server.URL,
			"/vault",
		).List(context.Background())

		Expect(err).To(BeNil())
		Expect(subjects).To(HaveLen(2))
		Expect(subjects[0].Name).To(Equal("Topic A"))
		Expect(subjects[0].Vault).To(Equal("/vault"))
	})

	// An empty list is a real answer; a failed call is not. Folding one into the
	// other would silence every alert at the moment the daemon went away.
	It("returns an error rather than an empty list when the daemon fails", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				resp.WriteHeader(http.StatusInternalServerError)
			}),
		)
		defer server.Close()

		subjects, err := NewSweepGateDaemonSubjectLister(
			server.URL,
			"/vault",
		).List(context.Background())

		Expect(err).NotTo(BeNil())
		Expect(subjects).To(BeNil())
	})
})

var _ = Describe("sweepGateDaemonGate", func() {
	// The gate's verdict is the daemon's digest compared against the last one
	// this job saw: no stored digest is a change, the same digest is quiet, and a
	// moved digest is a change again.
	It("reports change, then empty, then change again as the digest moves", func() {
		digest := "d1"
		server := serveDaemon(&digest, nil)
		defer server.Close()
		stateDir := GinkgoT().TempDir()
		gate := NewSweepGateDaemonGate(server.URL)

		first, err := gate.Tick(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(first.ExitCode).To(Equal(sweepGateTickChangeWakeCode))

		second, err := gate.Tick(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(second.ExitCode).To(Equal(sweepGateTickEmptyCode))

		digest = "d2"
		third, err := gate.Tick(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(third.ExitCode).To(Equal(sweepGateTickChangeWakeCode))
	})

	// Each subject keeps its own digest: a change on one must not silence or
	// fire the other.
	It("tracks each subject's digest separately", func() {
		digest := "d1"
		server := serveDaemon(&digest, nil)
		defer server.Close()
		stateDir := GinkgoT().TempDir()
		gate := NewSweepGateDaemonGate(server.URL)

		_, err := gate.Tick(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())

		other, err := gate.Tick(context.Background(), "Topic B", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(other.ExitCode).To(Equal(sweepGateTickChangeWakeCode))
	})

	// A daemon that cannot answer is a FAILED tick, never a quiet one: folding it
	// into EMPTY reports a healthy subject exactly when nothing is classified.
	It("returns an error when the daemon cannot answer", func() {
		server := httptest.NewServer(
			http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				resp.WriteHeader(http.StatusServiceUnavailable)
				_, _ = resp.Write([]byte(`{"error":"no cached rows yet"}`))
			}),
		)
		defer server.Close()

		_, err := NewSweepGateDaemonGate(server.URL).Tick(
			context.Background(), "Topic A", "/vault", GinkgoT().TempDir(),
		)

		Expect(err).NotTo(BeNil())
	})
})

var _ = Describe("sweepGateDaemonChecker", func() {
	// The check must not consume the change: it answers the same question the
	// tick just answered, so a guard that recorded the digest would make every
	// later tick quiet.
	It("does not record the digest it read", func() {
		digest := "d1"
		server := serveDaemon(&digest, nil)
		defer server.Close()
		stateDir := GinkgoT().TempDir()
		checker := NewSweepGateDaemonChecker(server.URL)

		first, err := checker.Check(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(first.ExitCode).To(Equal(sweepGateTickChangeWakeCode))

		second, err := checker.Check(context.Background(), "Topic A", "/vault", stateDir)
		Expect(err).To(BeNil())
		Expect(second.ExitCode).To(Equal(sweepGateTickChangeWakeCode))
	})
})
