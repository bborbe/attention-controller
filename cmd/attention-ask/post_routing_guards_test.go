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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("attention-ask post routing guards", func() {
	writeScript := func(dir, name, body string) {
		Expect(
			os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env python3\n"+body), 0o755),
		).
			To(Succeed())
	}
	writeLiveness := func(dir, rows string) {
		writeScript(dir, "session-liveness.py",
			"print('rows=1 registry_live=1 degraded=0')\nprint('"+rows+"')\n")
	}
	writeResolver := func(dir, result string) {
		writeScript(dir, "task-decision-resolver.py",
			"print('"+result+"')\n")
	}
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

	Describe("obsidianRoot", func() {
		It("defaults to the vaults folder when OBSIDIAN_DIR is unset", func() {
			prior, had := os.LookupEnv("OBSIDIAN_DIR")
			Expect(os.Unsetenv("OBSIDIAN_DIR")).To(Succeed())
			DeferCleanup(func() {
				if had {
					_ = os.Setenv("OBSIDIAN_DIR", prior)
				}
			})
			home, err := os.UserHomeDir()
			Expect(err).NotTo(HaveOccurred())
			Expect(obsidianRoot()).To(Equal(filepath.Join(home, "vaults")))
		})
	})

	Describe("vaultsUnderRoot", func() {
		It("keeps a vault under root and drops a sibling sharing the root prefix", func() {
			root := GinkgoT().TempDir()
			vaults := []vaultapi.VaultInfo{
				{Name: "inside", Path: filepath.Join(root, "inside")},
				{Name: "sibling", Path: root + "-sibling"},
				{Name: "outside", Path: "/elsewhere/outside"},
			}
			got := vaultsUnderRoot(vaults, root)
			Expect(got).To(HaveLen(1))
			Expect(got[0].Name).To(Equal("inside"))
		})

		It("matches the root itself", func() {
			root := GinkgoT().TempDir()
			got := vaultsUnderRoot([]vaultapi.VaultInfo{{Name: "self", Path: root}}, root)
			Expect(got).To(HaveLen(1))
			Expect(got[0].Name).To(Equal("self"))
		})
	})

	Describe("namesReloadRoute", func() {
		It("matches an option label or the payload case-insensitively", func() {
			Expect(namesReloadRoute([]postOption{{Label: "run /reload-plugins"}}, "")).To(BeTrue())
			Expect(namesReloadRoute(nil, "please /RELOAD-PLUGINS the session")).To(BeTrue())
			Expect(namesReloadRoute([]postOption{{Label: "yes"}}, "plain question")).To(BeFalse())
		})
	})

	Describe("reloadRouteVerdict", func() {
		It("is silent when the card does not name /reload-plugins", func() {
			refusal, note := reloadRouteVerdict(
				[]postOption{{Label: "yes"}}, "hello", "", "",
			)
			Expect(refusal).To(BeEmpty())
			Expect(note).To(BeEmpty())
		})

		It("refuses a reload option without --subject", func() {
			refusal, note := reloadRouteVerdict(
				[]postOption{{Label: "/reload-plugins"}}, "hello", "", "",
			)
			Expect(refusal).To(ContainSubstring("--subject is required"))
			Expect(note).To(BeEmpty())
		})

		It("refuses when the subject session is live", func() {
			scripts := GinkgoT().TempDir()
			writeLiveness(scripts, `[{"sessionId":"abcdef123","alive":true}]`)
			refusal, note := reloadRouteVerdict(
				[]postOption{{Label: "/reload-plugins"}}, "hello", "abc", scripts,
			)
			Expect(refusal).To(ContainSubstring("session abc is addressable"))
			Expect(refusal).To(ContainSubstring("/supervisor:restart abc"))
			Expect(note).To(BeEmpty())
		})

		It("accepts with a note when the subject session is absent", func() {
			scripts := GinkgoT().TempDir()
			writeLiveness(scripts, `[{"sessionId":"other","alive":true}]`)
			refusal, note := reloadRouteVerdict(
				[]postOption{{Label: "/reload-plugins"}}, "hello", "abc", scripts,
			)
			Expect(refusal).To(BeEmpty())
			Expect(note).To(Equal(
				"no addressable session for abc — /reload-plugins is the remaining route"))
		})

		It("treats an unreadable liveness probe as unknown, not live", func() {
			scripts := GinkgoT().TempDir()
			writeScript(scripts, "session-liveness.py", "import sys\nsys.exit(2)\n")
			refusal, note := reloadRouteVerdict(
				[]postOption{{Label: "/reload-plugins"}}, "hello", "abc", scripts,
			)
			Expect(refusal).To(BeEmpty())
			Expect(note).To(ContainSubstring("no addressable session for abc"))
		})
	})

	Describe("wideReachRefusal", func() {
		// startVaultAPI serves the vault-api list endpoints the lookup reads:
		// one configured vault under root and the task rows given.
		startVaultAPI := func(root string, tasks []map[string]any) *httptest.Server {
			vaults := []map[string]any{}
			if root != "" {
				vaults = []map[string]any{
					{"name": "vault", "path": filepath.Join(root, "vault")},
				}
			}
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					var items any
					switch r.URL.Path {
					case "/api/v1/vaults":
						items = vaults
					case "/api/v1/tasks":
						items = tasks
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
		taskRow := func(sessionID, status string) map[string]any {
			return map[string]any{
				"title":             "Mine",
				"vault":             "vault",
				"path":              "25 Tasks/Mine.md",
				"status":            status,
				"claude_session_id": sessionID,
			}
		}

		It("allows an option-less card before every failure path", func() {
			Expect(wideReachRefusal(nil, "sess1", "/nonexistent", "/nonexistent")).To(BeEmpty())
		})

		It("allows when the producer has no task", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("other", "in_progress")})
			scripts := GinkgoT().TempDir()
			writeScript(scripts, "task-decision-resolver.py", "import sys\nsys.exit(1)\n")
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})

		It("allows when the machine has no vault root at all", func() {
			startVaultAPI("", nil)
			scripts := GinkgoT().TempDir()
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts,
				filepath.Join(GinkgoT().TempDir(), "missing"),
			)).To(BeEmpty())
		})

		It("refuses when vault-api is unavailable", func() {
			root := GinkgoT().TempDir()
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"unavailable"}`))
				},
			))
			DeferCleanup(server.Close)
			setEnv("VAULT_API_URL", server.URL)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", GinkgoT().TempDir(), root,
			)
			Expect(refusal).To(ContainSubstring("check failed"))
		})

		It("refuses when the vault-api index is stale", func() {
			root := GinkgoT().TempDir()
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/vaults":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"items": []map[string]any{
								{"name": "vault", "path": filepath.Join(root, "vault")},
							},
							"total": 1,
						})
					case "/api/v1/tasks":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"items":             []map[string]any{},
							"total":             0,
							"index_age_seconds": 600,
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
			))
			DeferCleanup(server.Close)
			setEnv("VAULT_API_URL", server.URL)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", GinkgoT().TempDir(), root,
			)
			Expect(refusal).To(ContainSubstring("index is stale"))
		})

		It("refuses when the resolver is unavailable and a task exists", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "in_progress")})
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", GinkgoT().TempDir(), root,
			)
			Expect(refusal).To(ContainSubstring("resolver is unavailable"))
		})

		It("refuses on a pending wide-reach decision", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "in_progress")})
			scripts := GinkgoT().TempDir()
			writeResolver(
				scripts,
				`{"status":"pending","record":"40 Decisions/TDR X.md","reason":""}`,
			)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring(
				"wide-reach decision pending (40 Decisions/TDR X.md)"))
		})

		It("allows on an accepted decision", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "in_progress")})
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"accepted","record":"40 Decisions/TDR X.md"}`)
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})

		It("refuses when the resolver reports scan-failed", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "in_progress")})
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"scan-failed","reason":"vault unreadable"}`)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring("could not run (vault unreadable)"))
		})

		It("refuses when the resolver emits unparseable output", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "in_progress")})
			scripts := GinkgoT().TempDir()
			writeScript(scripts, "task-decision-resolver.py", "print('not-json')\n")
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring("check failed"))
		})

		It("ignores a completed task page for the session", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow("sess1", "completed")})
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"pending","record":"x"}`)
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})

		It("matches a quoted claude_session_id from vault-api", func() {
			root := GinkgoT().TempDir()
			startVaultAPI(root, []map[string]any{taskRow(`"sess1"`, "in_progress")})
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"pending","record":"40 Decisions/TDR X.md"}`)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring(
				"wide-reach decision pending (40 Decisions/TDR X.md)"))
		})
	})

	Describe("runPost integration", func() {
		startPostStore := func(status int, respBody string) *httptest.Server {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.WriteHeader(status)
					_, _ = w.Write([]byte(respBody))
				}),
			)
			DeferCleanup(srv.Close)
			return srv
		}

		It("refuses a reload route to a live subject and posts with --force", func() {
			scripts := GinkgoT().TempDir()
			writeLiveness(scripts, `[{"sessionId":"abc123","alive":true}]`)
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			store := startPostStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
			defer store.Close()
			setEnv("ATTENTION_STORE_URL", store.URL)

			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "sess1", "--option", "/reload-plugins",
				"--subject", "abc",
			}, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring(
				"REFUSED: session abc is addressable"))

			buf.Reset()
			code = run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "sess1", "--option", "/reload-plugins",
				"--subject", "abc", "--force",
			}, &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
		})

		It("refuses a deciding card with a pending wide-reach decision unless --force", func() {
			root := GinkgoT().TempDir()
			vaultAPI := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/vaults":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"items": []map[string]any{
								{"name": "vault", "path": filepath.Join(root, "vault")},
							},
							"total": 1,
						})
					case "/api/v1/tasks":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"items": []map[string]any{{
								"title":             "Mine",
								"vault":             "vault",
								"path":              "25 Tasks/Mine.md",
								"status":            "in_progress",
								"claude_session_id": "sess1",
							}},
							"total":             1,
							"index_age_seconds": 1,
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
			))
			DeferCleanup(vaultAPI.Close)
			setEnv("VAULT_API_URL", vaultAPI.URL)
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"pending","record":"40 Decisions/TDR X.md"}`)
			setEnv("OBSIDIAN_DIR", root)
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			store := startPostStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
			defer store.Close()
			setEnv("ATTENTION_STORE_URL", store.URL)

			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "sess1", "--option", "yes",
			}, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring(
				"REFUSED: this card asks for a decision"))

			buf.Reset()
			code = run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "sess1", "--option", "yes", "--force",
			}, &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
		})

		It("prints the reload-route note before posting", func() {
			scripts := GinkgoT().TempDir()
			writeLiveness(scripts, `[]`)
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			store := startPostStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
			defer store.Close()
			setEnv("ATTENTION_STORE_URL", store.URL)
			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk", "--payload", "hello",
				"--producer-id", "sess1", "--option", "/reload-plugins",
				"--subject", "abc",
			}, &buf)
			Expect(code).To(Equal(0))
			Expect(buf.String()).To(ContainSubstring(
				"no addressable session for abc — /reload-plugins is the remaining route"))
			Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
		})
	})
})
