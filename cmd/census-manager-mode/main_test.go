// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("census-manager-mode", func() {
	var vault, sessionsDir, liveJSON string

	// vaultFixture is what the fake vault-api serves: the configured vaults and
	// the three typed lists.
	type vaultFixture struct {
		vaults   []map[string]any
		tasks    []map[string]any
		goals    []map[string]any
		topics   []map[string]any
		fail     bool
		failPath string
		indexAge int64
		ages     map[string]int64
	}

	BeforeEach(func() {
		vault = GinkgoT().TempDir()
		sessionsDir = GinkgoT().TempDir()
		liveJSON = filepath.Join(GinkgoT().TempDir(), "live.json")
	})

	write := func(path, content string) {
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
	}
	writeRegistry := func(sid, entrypoint string) {
		write(filepath.Join(sessionsDir, sid+".json"),
			`{"sessionId":"`+sid+`","entrypoint":"`+entrypoint+`"}`)
	}
	startVaultAPI := func(f *vaultFixture) *httptest.Server {
		if f.vaults == nil {
			f.vaults = []map[string]any{{"name": "vault", "path": vault}}
		}
		indexAge := f.indexAge
		if indexAge == 0 {
			indexAge = 1
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if f.fail || r.URL.Path == f.failPath {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"unavailable"}`))
				return
			}
			var items any
			switch r.URL.Path {
			case "/api/v1/vaults":
				items = f.vaults
			case "/api/v1/tasks":
				items = f.tasks
			case "/api/v1/goals":
				items = f.goals
			case "/api/v1/topics":
				items = f.topics
			default:
				w.WriteHeader(http.StatusNotFound)
				return
			}
			age := indexAge
			if pathAge, ok := f.ages[r.URL.Path]; ok {
				age = pathAge
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": items, "total": 0, "index_age_seconds": age,
			})
		}))
		DeferCleanup(server.Close)
		return server
	}
	runCensus := func(server *httptest.Server, extra ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		args := make([]string, 0, 8+len(extra))
		args = append(args,
			"--vault", vault,
			"--sessions-dir", sessionsDir,
			"--live-json", liveJSON,
			"--vault-api-url", server.URL,
		)
		args = append(args, extra...)
		code := run(args, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	It("reports a defect when a live sdk-cli session owns a topic page", func() {
		server := startVaultAPI(&vaultFixture{topics: []map[string]any{
			{
				"title":             "My Topic",
				"vault":             "vault",
				"status":            "in_progress",
				"claude_session_id": "s1",
			},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, out, _ := runCensus(server)
		Expect(code).To(Equal(1))
		Expect(out).To(Equal("s1 My Topic DEFECT manager-running-headless\n"))
	})

	It("is clean when the sdk-cli session owns only a task page", func() {
		server := startVaultAPI(&vaultFixture{tasks: []map[string]any{
			{
				"title":             "A Task",
				"vault":             "vault",
				"status":            "in_progress",
				"claude_session_id": "s1",
			},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, out, _ := runCensus(server)
		Expect(code).To(Equal(0))
		Expect(
			out,
		).To(Equal("manager-mode census ok: 1 live session(s), none a headless manager\n"))
	})

	It("is clean when a tab (cli) session owns a topic page", func() {
		server := startVaultAPI(&vaultFixture{topics: []map[string]any{
			{
				"title":             "My Topic",
				"vault":             "vault",
				"status":            "in_progress",
				"claude_session_id": "s1",
			},
		}})
		writeRegistry("s1", "cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, _, _ := runCensus(server)
		Expect(code).To(Equal(0))
	})

	It("joins a session id recorded only in metrics_sessions", func() {
		server := startVaultAPI(&vaultFixture{goals: []map[string]any{
			{
				"title":            "A Goal",
				"vault":            "vault",
				"status":           "in_progress",
				"metrics_sessions": []string{"s9"},
			},
		}})
		writeRegistry("s9", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s9"}]`)
		code, out, _ := runCensus(server)
		Expect(code).To(Equal(1))
		Expect(out).To(Equal("s9 A Goal DEFECT manager-running-headless\n"))
	})

	It("stays clean for a task page whose session is joined via metrics_sessions", func() {
		// A task page's session is a worker — headless by design — so joining it
		// through the typed metrics_sessions list must not report a defect.
		server := startVaultAPI(&vaultFixture{tasks: []map[string]any{
			{
				"title":            "U",
				"vault":            "vault",
				"status":           "in_progress",
				"metrics_sessions": []string{"s5"},
			},
		}})
		writeRegistry("s5", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s5"}]`)
		code, out, _ := runCensus(server)
		Expect(code).To(Equal(0))
		Expect(
			out,
		).To(Equal("manager-mode census ok: 1 live session(s), none a headless manager\n"))
	})

	It("is clean when the sdk-cli session owns only a completed topic page", func() {
		server := startVaultAPI(&vaultFixture{topics: []map[string]any{
			{"title": "Done", "vault": "vault", "status": "completed", "claude_session_id": "s1"},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, _, _ := runCensus(server)
		Expect(code).To(Equal(0))
	})

	It("refuses (exit 2) when the vault is missing", func() {
		server := startVaultAPI(&vaultFixture{})
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		Expect(run([]string{
			"--vault", "/nonexistent/vault", "--vault-api-url", server.URL,
		}, &out, &errOut)).To(Equal(2))
	})

	It("refuses (exit 2) when the vault is not served by vault-api", func() {
		server := startVaultAPI(&vaultFixture{vaults: []map[string]any{
			{"name": "other", "path": "/elsewhere/other"},
		}})
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("not served by vault-api"))
	})

	It("ignores a topic page that belongs to another vault", func() {
		server := startVaultAPI(&vaultFixture{topics: []map[string]any{
			{
				"title":             "Other Vault Topic",
				"vault":             "other-vault",
				"status":            "in_progress",
				"claude_session_id": "s1",
			},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, _, _ := runCensus(server)
		Expect(code).To(Equal(0))
	})

	It("ignores a null-spelled session id on a page", func() {
		server := startVaultAPI(&vaultFixture{goals: []map[string]any{
			{
				"title":             "Null Session Goal",
				"vault":             "vault",
				"status":            "in_progress",
				"claude_session_id": "null",
				"metrics_sessions":  []string{"", "~"},
			},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, _, _ := runCensus(server)
		Expect(code).To(Equal(0))
	})

	It("refuses (exit 2) when the vault-api index is stale", func() {
		server := startVaultAPI(&vaultFixture{indexAge: 600})
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("vault-api index is stale"))
	})

	It("refuses (exit 2) when a topics list is stale even if tasks are fresh", func() {
		server := startVaultAPI(&vaultFixture{ages: map[string]int64{
			"/api/v1/topics": 600,
			"/api/v1/goals":  1,
			"/api/v1/tasks":  1,
		}})
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("vault-api index is stale"))
	})

	It("refuses (exit 2) when the vault-api list read fails", func() {
		server := startVaultAPI(&vaultFixture{fail: true})
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("vault-api vault list unreadable"))
	})

	It("refuses (exit 2) when a vault-api typed list fails", func() {
		server := startVaultAPI(&vaultFixture{
			topics:   []map[string]any{},
			failPath: "/api/v1/topics",
		})
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("reading vault-api topics failed"))
	})

	It("joins a session id vault-api carries quoted", func() {
		server := startVaultAPI(&vaultFixture{topics: []map[string]any{
			{
				"title":             "Quoted Topic",
				"vault":             "vault",
				"status":            "in_progress",
				"claude_session_id": `"s1"`,
			},
		}})
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		code, out, _ := runCensus(server)
		Expect(code).To(Equal(1))
		Expect(out).To(Equal("s1 Quoted Topic DEFECT manager-running-headless\n"))
	})

	It("refuses (exit 2) when the registry is unreadable", func() {
		server := startVaultAPI(&vaultFixture{})
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", "/nonexistent/sessions",
			"--live-json", liveJSON, "--vault-api-url", server.URL,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when a registry file cannot be read", func() {
		server := startVaultAPI(&vaultFixture{})
		regPath := filepath.Join(sessionsDir, "bad.json")
		Expect(os.WriteFile(regPath, []byte(`{"sessionId":"s1"}`), 0o644)).To(Succeed())
		Expect(os.Chmod(regPath, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(regPath, 0o644) })
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when the registry directory is unreadable", func() {
		server := startVaultAPI(&vaultFixture{})
		Expect(os.Chmod(sessionsDir, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(sessionsDir, 0o755) })
		write(liveJSON, `[]`)
		code, _, errOut := runCensus(server)
		Expect(code).To(Equal(2))
		Expect(errOut).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when the liveness probe is missing", func() {
		server := startVaultAPI(&vaultFixture{})
		writeRegistry("s1", "cli")
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir,
			"--liveness", "/nonexistent/probe.py", "--vault-api-url", server.URL,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("liveness probe not found"))
	})
})
