// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-ask remaining post contract", func() {
	setEnv := func(name, value string) {
		prior, had := os.LookupEnv(name)
		Expect(os.Setenv(name, value)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv(name, prior)
			} else {
				_ = os.Unsetenv(name)
			}
		})
	}
	writeGuard := func(body string) string {
		path := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		Expect(os.WriteFile(path, []byte("#!/usr/bin/env python3\n"+body), 0o755)).
			To(Succeed())
		return path
	}
	const fakeGuardBody = `
import json, sys
args = sys.argv[2:]
cmd = args[0]
if cmd == "--registry-entry":
    sid = args[1]
    print(json.dumps({"sessionId": sid}) if sid == "mgr1" else "null")
elif cmd == "--vault-page-names":
    print(json.dumps({"topics": {}, "goals": {}}))
elif cmd == "--manager-arm":
    entry = json.load(sys.stdin)
    print(json.dumps("fleet" if entry.get("sessionId") == "mgr1" else None))
elif cmd == "--check-labels":
    labels = json.load(sys.stdin)
    owned = {"Approve task": "approve", "Run the step": "step"}
    print(json.dumps([owned.get(label) for label in labels]))
`

	Describe("managerSettleableOnly", func() {
		It("is false for an option-less card", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			Expect(managerSettleableOnly(nil, "mgr1")).To(BeFalse())
		})

		It("fails open when the guard binary is missing", func() {
			setEnv("CLAUDE_WRAPPER_BIN", filepath.Join(GinkgoT().TempDir(), "missing"))
			Expect(managerSettleableOnly(
				[]postOption{{Label: "Approve task"}}, "mgr1",
			)).To(BeFalse())
		})

		It("is false for a non-manager producer", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			Expect(managerSettleableOnly(
				[]postOption{{Label: "Approve task"}}, "worker1",
			)).To(BeFalse())
		})

		It("is true when every option is manager-owned and the asker is a manager", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			Expect(managerSettleableOnly([]postOption{
				{Label: "Approve task"}, {Label: "Run the step"},
			}, "mgr1")).To(BeTrue())
		})

		It("is false when any option is not manager-owned", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			Expect(managerSettleableOnly([]postOption{
				{Label: "Approve task"}, {Label: "Open IntelliJ"},
			}, "mgr1")).To(BeFalse())
		})

		It("fails open when the guard check errors", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(`
import sys
args = sys.argv[2:]
if args[0] == "--registry-entry":
    print('{"sessionId":"mgr1"}')
elif args[0] == "--vault-page-names":
    print('{"topics":{},"goals":{}}')
elif args[0] == "--manager-arm":
    print('"fleet"')
else:
    sys.stderr.write("boom")
    sys.exit(1)
`))
			Expect(managerSettleableOnly(
				[]postOption{{Label: "Approve task"}}, "mgr1",
			)).To(BeFalse())
		})
	})

	Describe("producerKindFor", func() {
		// startVaultAPI serves the vault-api list endpoints the page-stamp
		// lookup reads: one vault under root, the goal rows and the topic rows.
		// Every other path (the session ledger) answers 404.
		startVaultAPI := func(root string, goals, topics []map[string]any) *httptest.Server {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					var items any
					switch r.URL.Path {
					case "/api/v1/vaults":
						items = []map[string]any{
							{"name": "vault", "path": filepath.Join(root, "vault")},
						}
					case "/api/v1/goals":
						items = goals
					case "/api/v1/topics":
						items = topics
					default:
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": items, "total": 0, "index_age_seconds": 1,
					})
				}),
			)
			DeferCleanup(server.Close)
			setEnv("VAULT_API_URL", server.URL)
			return server
		}

		It("returns an explicitly declared non-session kind untouched", func() {
			Expect(producerKindFor(config{}, "sess1", "cron")).To(Equal("cron"))
		})

		It("resolves manager from the session ledger role", func() {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/1.0/session-ledger/sess1"))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"session_id":"sess1","role":"manager"}`))
				}),
			)
			DeferCleanup(srv.Close)
			Expect(producerKindFor(config{baseURL: srv.URL}, "sess1", "session")).
				To(Equal("manager"))
		})

		It("resolves manager from a goal page stamp when the ledger has no row", func() {
			root := GinkgoT().TempDir()
			server := startVaultAPI(root, []map[string]any{{
				"title":             "Goal",
				"vault":             "vault",
				"path":              "24 Goals/Goal.md",
				"claude_session_id": "12345678-1234-1234-1234-123456789ABC",
			}}, nil)
			setEnv("OBSIDIAN_DIR", root)
			Expect(producerKindFor(
				config{baseURL: server.URL}, "12345678-1234-1234-1234-123456789abc", "session",
			)).To(Equal("manager"))
		})

		It("resolves manager from a topic page stamp when the ledger has no row", func() {
			root := GinkgoT().TempDir()
			server := startVaultAPI(root, nil, []map[string]any{{
				"title":             "Topic",
				"vault":             "vault",
				"path":              "23 Topics/Topic.md",
				"claude_session_id": "12345678-1234-1234-1234-123456789abc",
			}})
			setEnv("OBSIDIAN_DIR", root)
			Expect(producerKindFor(
				config{baseURL: server.URL}, "12345678-1234-1234-1234-123456789abc", "session",
			)).To(Equal("manager"))
		})

		It("resolves session when every page stamp differs from the session", func() {
			root := GinkgoT().TempDir()
			server := startVaultAPI(root, []map[string]any{{
				"title":             "Goal",
				"vault":             "vault",
				"path":              "24 Goals/Goal.md",
				"claude_session_id": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
			}}, []map[string]any{{
				"title":             "Topic",
				"vault":             "vault",
				"path":              "23 Topics/Topic.md",
				"claude_session_id": "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
			}})
			setEnv("OBSIDIAN_DIR", root)
			Expect(producerKindFor(
				config{baseURL: server.URL}, "12345678-1234-1234-1234-123456789abc", "session",
			)).To(Equal("session"))
		})

		It("ignores a stamped page in a vault outside the obsidian root", func() {
			root := GinkgoT().TempDir()
			server := startVaultAPI(root, []map[string]any{{
				"title":             "Goal",
				"vault":             "vault",
				"path":              "24 Goals/Goal.md",
				"claude_session_id": "12345678-1234-1234-1234-123456789abc",
			}}, nil)
			setEnv("OBSIDIAN_DIR", GinkgoT().TempDir())
			Expect(producerKindFor(
				config{baseURL: server.URL}, "12345678-1234-1234-1234-123456789abc", "session",
			)).To(Equal("session"))
		})

		It("falls back to session when the ledger is unreadable and no page stamps it", func() {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				}),
			)
			DeferCleanup(srv.Close)
			Expect(producerKindFor(config{baseURL: srv.URL}, "sess1", "session")).
				To(Equal("session"))
		})
	})

	Describe("recordPostedCloser", func() {
		It("writes the record under both the producer id and this session id", func() {
			stateDir := GinkgoT().TempDir()
			setEnv("ATTENTION_STATE_DIR", stateDir)
			setEnv("CLAUDE_CODE_SESSION_ID", "caller1")
			recordPostedCloser("producer1", "pick — do it", "dk1", itemID)
			for _, key := range []string{"producer1", "caller1"} {
				data, err := os.ReadFile(filepath.Join(stateDir, key+".posted.json"))
				Expect(err).NotTo(HaveOccurred())
				var rec postedCloserRecord
				Expect(json.Unmarshal(data, &rec)).To(Succeed())
				Expect(rec.Closer).To(Equal("pick — do it"))
				Expect(rec.DedupKey).To(Equal("dk1"))
				Expect(rec.ItemID).To(Equal(itemID))
				Expect(rec.TS).To(BeNumerically(">", 0))
			}
			entries, err := os.ReadDir(stateDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(HaveLen(2))
		})

		It("writes nothing without a closer", func() {
			stateDir := GinkgoT().TempDir()
			setEnv("ATTENTION_STATE_DIR", stateDir)
			setEnv("CLAUDE_CODE_SESSION_ID", "caller1")
			recordPostedCloser("producer1", "", "dk1", itemID)
			entries, err := os.ReadDir(stateDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})

		It("skips path-unsafe producer or session keys", func() {
			stateDir := GinkgoT().TempDir()
			setEnv("ATTENTION_STATE_DIR", stateDir)
			setEnv("CLAUDE_CODE_SESSION_ID", "../caller")
			recordPostedCloser("../producer", "pick — do it", "dk1", itemID)
			entries, err := os.ReadDir(stateDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})
	})

	Describe("sessionRoleLedgerTimeout", func() {
		It("parses the env value and falls back on invalid or non-positive values", func() {
			setEnv("ATTENTION_SESSION_ROLE_TIMEOUT", "2")
			Expect(sessionRoleLedgerTimeout()).To(Equal(2 * time.Second))
			setEnv("ATTENTION_SESSION_ROLE_TIMEOUT", "0")
			Expect(sessionRoleLedgerTimeout()).To(Equal(3 * time.Second))
			setEnv("ATTENTION_SESSION_ROLE_TIMEOUT", "bad")
			Expect(sessionRoleLedgerTimeout()).To(Equal(3 * time.Second))
		})
	})

	Describe("expandHome", func() {
		It("expands a leading tilde and leaves other paths alone", func() {
			home, err := os.UserHomeDir()
			Expect(err).NotTo(HaveOccurred())
			Expect(
				expandHome("~/Documents/Obsidian"),
			).To(Equal(filepath.Join(home, "Documents", "Obsidian")))
			Expect(expandHome("/tmp/x")).To(Equal("/tmp/x"))
			Expect(expandHome("~user/x")).To(Equal("~user/x"))
		})
	})

	Describe("runPost integration", func() {
		startStore := func() *httptest.Server {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = io.ReadAll(r.Body)
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"item_id":%q}`, itemID)
				}),
			)
			DeferCleanup(srv.Close)
			return srv
		}

		It("refuses a manager card whose every option is manager-owned unless --force", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			setEnv("ATTENTION_STORE_URL", startStore().URL)
			args := make([]string, 0, 10)
			args = append(args,
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "mgr1", "--option", "Approve task",
			)
			var buf bytes.Buffer
			code := run(args, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(Equal("REFUSED: " + managerSettleableRefusal + "\n"))

			buf.Reset()
			code = run(append(args, "--force"), &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
		})

		It("posts a manager card carrying a non-manager option", func() {
			setEnv("CLAUDE_WRAPPER_BIN", writeGuard(fakeGuardBody))
			setEnv("ATTENTION_STORE_URL", startStore().URL)
			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "mgr1", "--option", "Approve task",
				"--option", "Open IntelliJ",
			}, &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
		})

		It("records the closer for a posted card", func() {
			stateDir := GinkgoT().TempDir()
			setEnv("ATTENTION_STATE_DIR", stateDir)
			setEnv("ATTENTION_STORE_URL", startStore().URL)
			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "worker1", "--closer", "pick — do it",
			}, &buf)
			Expect(code).To(Equal(0))
			data, err := os.ReadFile(filepath.Join(stateDir, "worker1.posted.json"))
			Expect(err).NotTo(HaveOccurred())
			var rec postedCloserRecord
			Expect(json.Unmarshal(data, &rec)).To(Succeed())
			Expect(rec.Closer).To(Equal("pick — do it"))
			Expect(rec.ItemID).To(Equal(itemID))
		})
	})
})
