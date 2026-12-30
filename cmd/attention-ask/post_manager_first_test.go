// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-ask post manager-first gate", func() {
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
	writeFile := func(path, content string) {
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
	}
	writePy := func(dir, name, body string) {
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, name),
			[]byte("#!/usr/bin/env python3\n"+body), 0o755)).To(Succeed())
	}
	floatPtr := func(v float64) *float64 { return &v }

	DescribeTable("managerFirstVerdict",
		func(
			isWorker, operatorOnly, declined, answered bool,
			askedAt *float64,
			tier, fleetState string,
			wantAccept bool,
			wantReason string,
		) {
			accept, reason := managerFirstVerdict(
				isWorker, operatorOnly, declined, answered,
				askedAt, 900, 1000, tier, fleetState,
			)
			Expect(accept).To(Equal(wantAccept))
			Expect(reason).To(Equal(wantReason))
		},
		Entry("not a worker", false, false, false, false, nil, "", "", true, "not-a-worker"),
		Entry("operator-only by form", true, true, false, false, nil, "goal", "", true,
			"operator-only-by-form"),
		Entry("manager declined", true, false, true, false, nil, "goal", "", true,
			"manager-declined"),
		Entry("fleet unowned licences", true, false, false, false, nil, "fleet", "UNARMED",
			true, "no-manager-live"),
		Entry("unknown tier refuses", true, false, false, false, nil, "unknown", "", false,
			"manager-unknown"),
		Entry("fleet liveness unknown refuses", true, false, false, false, nil, "fleet", "",
			false, "manager-liveness-unknown"),
		Entry("manager answered refuses", true, false, false, true,
			floatPtr(100), "goal", "", false, "manager-answered"),
		Entry("manager silent one round licences", true, false, false, false,
			floatPtr(100), "goal", "", true, "manager-silent-one-round"),
		Entry("manager asked not yet a round refuses", true, false, false, false,
			floatPtr(900), "goal", "", false, "manager-asked-not-yet-a-round"),
		Entry("manager live refuses", true, false, false, false, nil, "topic", "", false,
			"manager-live:topic"),
	)

	Describe("keeperTag", func() {
		It("renders the auditable stamp", func() {
			Expect(keeperTag("goal", "mgr1", "")).To(Equal("keeper=goal/mgr1/- tier=manager"))
			Expect(keeperTag("fleet", "", "OK")).To(Equal("keeper=fleet/-/OK tier=manager"))
			Expect(keeperTag("", "", "")).To(Equal("keeper=unknown/-/- tier=operator"))
			Expect(keeperTag("unknown", "", "")).To(Equal("keeper=unknown/-/- tier=operator"))
		})
	})

	Describe("managerArm", func() {
		It("identifies the root name, a page name, and the orange colour", func() {
			topics := map[string]string{"sentry agent": "Sentry Agent"}
			goals := map[string]string{}
			Expect(managerArm(map[string]any{"name": "Fleet Manager"}, topics, goals)).
				To(Equal("root"))
			Expect(managerArm(map[string]any{"name": "Sentry Agent Manager"}, topics, goals)).
				To(Equal("name"))
			Expect(
				managerArm(map[string]any{"name": "⚙ Sentry Agent Topic Manager"}, topics, goals),
			).
				To(Equal("name"))
			Expect(managerArm(map[string]any{"name": "worker-1"}, topics, goals)).To(BeEmpty())
		})

		It("identifies the orange colour from the transcript tail", func() {
			projects := GinkgoT().TempDir()
			setEnv("CLAUDE_PROJECTS_DIR", projects)
			writeFile(filepath.Join(projects, "-tmp-proj", "sess9.jsonl"),
				`{"type":"user"}`+"\n"+`{"type":"agent-color","agentColor":"orange"}`+"\n")
			entry := map[string]any{"sessionId": "sess9", "cwd": "/tmp/proj"}
			Expect(managerArm(entry, map[string]string{}, map[string]string{})).To(Equal("colour"))
		})
	})

	Describe("resolveVault", func() {
		It("prefers an explicit directory, then the registration vault, then a goal vault", func() {
			root := GinkgoT().TempDir()
			setEnv("OBSIDIAN_DIR", root)
			vaultA := filepath.Join(root, "vault-a")
			writeFile(filepath.Join(vaultA, "24 Goals", "GoalA.md"), "---\n---\n")
			explicit := GinkgoT().TempDir()
			Expect(resolveVault("sess1", []string{"GoalA"}, explicit)).To(Equal(explicit))
			Expect(resolveVault("sess1", []string{"GoalA"}, "")).To(Equal(vaultA))

			regDir := GinkgoT().TempDir()
			setEnv("SUPERVISOR_WORKER_MANAGER_DIR", regDir)
			vaultB := filepath.Join(root, "vault-b")
			writeFile(filepath.Join(vaultB, "25 Tasks", "x.md"), "---\n---\n")
			writeFile(filepath.Join(regDir, "sess1.json"), `{"vault":"vault-b"}`)
			Expect(resolveVault("sess1", []string{"GoalA"}, "")).To(Equal(vaultB))
		})
	})

	Describe("carriers", func() {
		It("records an asked stamp keyed by dedup key", func() {
			state := GinkgoT().TempDir()
			setEnv("ATTENTION_STATE_DIR", state)
			Expect(recordAsked("sess1", "dk1", "mgr1", 900)).To(BeTrue())
			record := readCarrier("sess1", askedCarrierSuffix)
			Expect(record).NotTo(BeNil())
			questions, ok := record["questions"].(map[string]any)
			Expect(ok).To(BeTrue())
			entry, ok := questions["dk1"].(map[string]any)
			Expect(ok).To(BeTrue())
			Expect(entry["manager_session_id"]).To(Equal("mgr1"))
			Expect(entry["round_seconds"]).To(BeNumerically("==", 900))
			Expect(entry["asked_at"]).To(BeNumerically(">", 0))
		})
	})

	Describe("operatorOnlyByForm", func() {
		It("matches an approve: closer without the classifier", func() {
			Expect(operatorOnlyByForm(postArgs{closer: "approve: deploy prod"}, "hi")).
				To(BeTrue())
		})

		It("fails open when claude-wrapper is missing", func() {
			Expect(operatorOnlyByForm(postArgs{}, "Tool: make apply")).To(BeFalse())
		})

		It("uses claude-wrapper permission-tier for a concrete operator form", func() {
			wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
			argvFile := filepath.Join(GinkgoT().TempDir(), "argv")
			body := fmt.Sprintf(
				"#!/bin/sh\nprintf '%%s\\n' \"$0\" \"$@\" > '%s'\n"+
					"case \"$3\" in\n"+
					"  *make*) echo '{\"tier\":\"operator\",\"form\":\"prod\"}' ;;\n"+
					"  *) echo '{\"tier\":\"operator\",\"form\":\"unverifiable\"}' ;;\n"+
					"esac\n",
				argvFile,
			)
			Expect(os.WriteFile(wrapper, []byte(body), 0o755)).To(Succeed())
			setEnv("CLAUDE_WRAPPER_BIN", wrapper)

			Expect(operatorOnlyByForm(postArgs{}, "Tool: make apply")).To(BeTrue())
			argv, err := os.ReadFile(argvFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Split(strings.TrimSpace(string(argv)), "\n")).To(Equal([]string{
				wrapper,
				"permission-tier",
				"--payload",
				"Tool: make apply",
			}))

			Expect(operatorOnlyByForm(postArgs{}, "hello")).To(BeFalse())
		})
	})

	Describe("managerFirstInputs", func() {
		var (
			scripts  string
			sessions string
			obsidian string
			state    string
		)
		BeforeEach(func() {
			scripts = GinkgoT().TempDir()
			sessions = GinkgoT().TempDir()
			obsidian = GinkgoT().TempDir()
			state = GinkgoT().TempDir()
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			setEnv("CLAUDE_SESSIONS_DIR", sessions)
			setEnv("OBSIDIAN_DIR", obsidian)
			setEnv("ATTENTION_STATE_DIR", state)
			setEnv("SUPERVISOR_WORKER_MANAGER_DIR", GinkgoT().TempDir())
			writeFile(filepath.Join(sessions, "s1.json"),
				`{"sessionId":"sess1","name":"worker-1","cwd":"/tmp"}`)
			writeFile(filepath.Join(obsidian, "vault-a", "24 Goals", "GoalA.md"), "---\n---\n")
			writePy(scripts, "session-scope.py",
				`print('{"self_goals":["GoalA"]}')`)
			writePy(scripts, "owner.py",
				"print('goal')\nprint('\\t'.join(('goal','owner','manager','mgr1','loop')))\n")
		})

		It("refuses a worker post when a manager is live above it", func() {
			accept, reason, sid, round, tag := managerFirstInputs(
				"sess1", "dk1", "", false, false, scripts,
			)
			Expect(accept).To(BeFalse())
			Expect(reason).To(Equal("manager-live:goal"))
			Expect(sid).To(Equal("mgr1"))
			Expect(round).To(Equal(defaultRoundSeconds))
			Expect(tag).To(Equal("keeper=goal/mgr1/- tier=manager"))
		})

		It("accepts an operator-only card from the same worker", func() {
			accept, _, _, _, tag := managerFirstInputs(
				"sess1", "dk1", "", true, false, scripts,
			)
			Expect(accept).To(BeTrue())
			Expect(tag).To(Equal("keeper=goal/mgr1/- tier=manager"))
		})

		It("does not gate a session absent from the registry", func() {
			accept, reason, _, _, tag := managerFirstInputs(
				"unknown-session", "dk1", "", false, false, scripts,
			)
			Expect(accept).To(BeTrue())
			Expect(reason).To(Equal("not-a-worker"))
			Expect(tag).To(BeEmpty())
		})

		It(
			"resolves an unknown keeper tier to the fleet rung and routes to the live fleet manager",
			func() {
				writePy(scripts, "session-scope.py", `print('{"self_goals":[]}')`)
				wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
				body := "#!/bin/sh\n" +
					"if [ \"$1\" = \"manager-liveness\" ]; then echo OK; exit 0; fi\n" +
					"exit 1\n"
				Expect(os.WriteFile(wrapper, []byte(body), 0o755)).To(Succeed())
				setEnv("CLAUDE_WRAPPER_BIN", wrapper)
				prior := resolveVaultForGate
				resolveVaultForGate = func(string, []string, string) string { return "" }
				DeferCleanup(func() { resolveVaultForGate = prior })

				accept, reason, sid, _, tag := managerFirstInputs(
					"sess1", "dk1", "", false, false, scripts,
				)
				Expect(accept).To(BeFalse())
				Expect(reason).To(Equal("manager-live:fleet"))
				Expect(sid).To(BeEmpty())
				Expect(tag).To(Equal("keeper=fleet/-/OK tier=manager"))
			},
		)
	})

	Describe("runPost manager-first integration", func() {
		startStore := func(status int, respBody string) *httptest.Server {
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

		It(
			"refuses and delivers a worker post, records asked-at, and posts on approve: closer",
			func() {
				scripts := GinkgoT().TempDir()
				sessions := GinkgoT().TempDir()
				obsidian := GinkgoT().TempDir()
				state := GinkgoT().TempDir()
				delivered := filepath.Join(GinkgoT().TempDir(), "delivered.txt")
				setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
				setEnv("CLAUDE_SESSIONS_DIR", sessions)
				setEnv("OBSIDIAN_DIR", obsidian)
				setEnv("ATTENTION_STATE_DIR", state)
				setEnv("SUPERVISOR_WORKER_MANAGER_DIR", GinkgoT().TempDir())
				writeFile(filepath.Join(sessions, "s1.json"),
					`{"sessionId":"sess1","name":"worker-1","cwd":"/tmp"}`)
				writeFile(filepath.Join(obsidian, "vault-a", "24 Goals", "GoalA.md"), "---\n---\n")
				writePy(scripts, "session-scope.py", `print('{"self_goals":["GoalA"]}')`)
				writePy(scripts, "owner.py",
					"print('goal')\nprint('\\t'.join(('goal','owner','manager','mgr1','loop')))\n")
				wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
				Expect(os.WriteFile(wrapper,
					[]byte("#!/bin/sh\necho \"$@\" >> '"+delivered+"'\n"), 0o755)).To(Succeed())
				setEnv("CLAUDE_WRAPPER_BIN", wrapper)
				store := startStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
				setEnv("ATTENTION_STORE_URL", store.URL)

				var buf bytes.Buffer
				code := run([]string{
					"post", "--dedup-key", "dk1", "--payload", "hello",
					"--producer-id", "sess1",
				}, &buf)
				Expect(code).To(Equal(2))
				Expect(buf.String()).To(ContainSubstring(
					"REFUSED: manager-live:goal — the question was delivered to the manager"))
				Expect(buf.String()).To(ContainSubstring("one round (900s) has elapsed"))
				body, err := os.ReadFile(delivered)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(body)).To(ContainSubstring("--session-id mgr1"))
				Expect(string(body)).To(ContainSubstring("worker=sess1 dedup=dk1"))
				record := readCarrier("sess1", askedCarrierSuffix)
				Expect(record).NotTo(BeNil())

				buf.Reset()
				code = run([]string{
					"post", "--dedup-key", "dk1", "--payload", "hello",
					"--producer-id", "sess1", "--closer", "approve: deploy",
				}, &buf)
				Expect(code).To(Equal(0))
				Expect(buf.String()).To(ContainSubstring("ITEM_ID: " + itemID))
			},
		)

		startInbox := func(sessionID string, hits *[]string) *httptest.Server {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost &&
						r.URL.Path == "/api/1.0/sessions/"+sessionID+"/inbox" {
						raw, _ := io.ReadAll(r.Body)
						*hits = append(*hits, string(raw))
						w.WriteHeader(http.StatusAccepted)
						_, _ = w.Write(
							[]byte(`{"item":{"id":"i1","state":"accepted"},"deduplicated":false}`),
						)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}),
			)
			DeferCleanup(srv.Close)
			return srv
		}

		It("holds the question instead of posting when delivery is unknown", func() {
			scripts := GinkgoT().TempDir()
			sessions := GinkgoT().TempDir()
			obsidian := GinkgoT().TempDir()
			state := GinkgoT().TempDir()
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			setEnv("CLAUDE_SESSIONS_DIR", sessions)
			setEnv("OBSIDIAN_DIR", obsidian)
			setEnv("ATTENTION_STATE_DIR", state)
			setEnv("SUPERVISOR_WORKER_MANAGER_DIR", GinkgoT().TempDir())
			writeFile(filepath.Join(sessions, "s1.json"),
				`{"sessionId":"sess1","name":"worker-1","cwd":"/tmp"}`)
			writeFile(filepath.Join(obsidian, "vault-a", "24 Goals", "GoalA.md"), "---\n---\n")
			writePy(scripts, "session-scope.py", `print('{"self_goals":["GoalA"]}')`)
			writePy(scripts, "owner.py",
				"print('goal')\nprint('\\t'.join(('goal','owner','manager','mgr1','loop')))\n")
			wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
			Expect(os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 2\n"), 0o755)).To(Succeed())
			setEnv("CLAUDE_WRAPPER_BIN", wrapper)
			var hits []string
			inbox := startInbox("mgr1", &hits)
			setEnv("ATTENTION_WRAPPER_URL", inbox.URL)
			store := startStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
			setEnv("ATTENTION_STORE_URL", store.URL)

			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk1", "--payload", "hello",
				"--producer-id", "sess1",
			}, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring(
				"HELD: refused (manager-live:goal) — no manager accepted delivery (unknown)"))
			Expect(buf.String()).NotTo(ContainSubstring("WARNING"))
			Expect(buf.String()).NotTo(ContainSubstring("ITEM_ID"))
			record := readCarrier("sess1", askedCarrierSuffix)
			Expect(record).NotTo(BeNil())
			questions, ok := record["questions"].(map[string]any)
			Expect(ok).To(BeTrue())
			Expect(questions).To(HaveKey("dk1"))
			Expect(hits).To(HaveLen(1))
			Expect(hits[0]).To(ContainSubstring("dedup=dk1"))
			Expect(hits[0]).To(ContainSubstring("attention-ask:dk1"))
		})

		It("holds a LAPSED fleet-rung refusal for the next round instead of posting", func() {
			scripts := GinkgoT().TempDir()
			sessions := GinkgoT().TempDir()
			obsidian := GinkgoT().TempDir()
			state := GinkgoT().TempDir()
			regDir := GinkgoT().TempDir()
			setEnv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", scripts)
			setEnv("CLAUDE_SESSIONS_DIR", sessions)
			setEnv("OBSIDIAN_DIR", obsidian)
			setEnv("ATTENTION_STATE_DIR", state)
			setEnv("SUPERVISOR_WORKER_MANAGER_DIR", regDir)
			writeFile(filepath.Join(sessions, "s1.json"),
				`{"sessionId":"sess1","name":"worker-1","cwd":"/tmp"}`)
			writeFile(filepath.Join(regDir, "fleetmgr.json"),
				`{"branch":"fleet","resolved_at":"2026-02-01T00:00:00Z"}`)
			writePy(scripts, "session-scope.py", `print('{"self_goals":[]}')`)
			wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
			body := "#!/bin/sh\n" +
				"if [ \"$1\" = \"manager-liveness\" ]; then echo LAPSED; exit 0; fi\n" +
				"if [ \"$1\" = \"liveness-oracle\" ]; then exit 0; fi\n" +
				"if [ \"$1\" = \"deliver-message\" ]; then exit 1; fi\n" +
				"exit 1\n"
			Expect(os.WriteFile(wrapper, []byte(body), 0o755)).To(Succeed())
			setEnv("CLAUDE_WRAPPER_BIN", wrapper)
			var hits []string
			inbox := startInbox("fleetmgr", &hits)
			setEnv("ATTENTION_WRAPPER_URL", inbox.URL)
			store := startStore(http.StatusCreated, fmt.Sprintf(`{"item_id":%q}`, itemID))
			setEnv("ATTENTION_STORE_URL", store.URL)

			var buf bytes.Buffer
			code := run([]string{
				"post", "--dedup-key", "dk2", "--payload", "hello",
				"--producer-id", "sess1",
			}, &buf)
			Expect(code).To(Equal(2))
			Expect(buf.String()).To(ContainSubstring(
				"HELD: refused (manager-live:fleet) — no manager accepted delivery (refused)"))
			Expect(buf.String()).NotTo(ContainSubstring("ITEM_ID"))
			record := readCarrier("sess1", askedCarrierSuffix)
			Expect(record).NotTo(BeNil())
			questions, ok := record["questions"].(map[string]any)
			Expect(ok).To(BeTrue())
			entry, ok := questions["dk2"].(map[string]any)
			Expect(ok).To(BeTrue())
			Expect(entry["manager_session_id"]).To(Equal("fleetmgr"))
			Expect(hits).To(HaveLen(1))
		})
	})
})

var _ = Describe("fleetManagerSID liveness", func() {
	It("skips a newer fleet registration the liveness oracle reports absent", func() {
		regDir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(regDir, "deadfleet.json"),
			[]byte(`{"branch":"fleet","resolved_at":"2026-02-01T00:00:00Z"}`), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(regDir, "livefleet.json"),
			[]byte(`{"branch":"fleet","resolved_at":"2026-01-01T00:00:00Z"}`), 0o600)).To(Succeed())
		priorReg, hadReg := os.LookupEnv("SUPERVISOR_WORKER_MANAGER_DIR")
		Expect(os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", regDir)).To(Succeed())
		DeferCleanup(func() {
			if hadReg {
				_ = os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", priorReg)
			} else {
				_ = os.Unsetenv("SUPERVISOR_WORKER_MANAGER_DIR")
			}
		})

		delivered := filepath.Join(GinkgoT().TempDir(), "delivered.txt")
		wrapper := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"liveness-oracle\" ]; then\n" +
			"  case \"$3\" in\n" +
			"    deadfleet) exit 1 ;;\n" +
			"    livefleet) exit 0 ;;\n" +
			"    *) exit 2 ;;\n" +
			"  esac\n" +
			"fi\n" +
			"if [ \"$1\" = \"deliver-message\" ]; then\n" +
			"  case \"$3\" in\n" +
			"    deadfleet) exit 1 ;;\n" +
			"    livefleet) echo \"$@\" >> '" + delivered + "'; exit 0 ;;\n" +
			"    *) exit 1 ;;\n" +
			"  esac\n" +
			"fi\n" +
			"exit 0\n"
		Expect(os.WriteFile(wrapper, []byte(body), 0o755)).To(Succeed())
		priorBin, hadBin := os.LookupEnv("CLAUDE_WRAPPER_BIN")
		Expect(os.Setenv("CLAUDE_WRAPPER_BIN", wrapper)).To(Succeed())
		DeferCleanup(func() {
			if hadBin {
				_ = os.Setenv("CLAUDE_WRAPPER_BIN", priorBin)
			} else {
				_ = os.Unsetenv("CLAUDE_WRAPPER_BIN")
			}
		})

		Expect(deliverToManager(
			"", "hello", "manager-live:fleet", "", "worker1", "dk1",
		)).To(Equal("delivered"))
		argv, err := os.ReadFile(delivered)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argv)).To(ContainSubstring("--session-id livefleet"))
	})

	It("keeps the newest candidate when liveness is unknown", func() {
		regDir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(regDir, "newfleet.json"),
			[]byte(`{"branch":"fleet","resolved_at":"2026-02-01T00:00:00Z"}`), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(regDir, "oldfleet.json"),
			[]byte(`{"branch":"fleet","resolved_at":"2026-01-01T00:00:00Z"}`), 0o600)).To(Succeed())
		priorReg, hadReg := os.LookupEnv("SUPERVISOR_WORKER_MANAGER_DIR")
		Expect(os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", regDir)).To(Succeed())
		DeferCleanup(func() {
			if hadReg {
				_ = os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", priorReg)
			} else {
				_ = os.Unsetenv("SUPERVISOR_WORKER_MANAGER_DIR")
			}
		})
		got := fleetManagerSIDLiveWith(context.Background(),
			func(context.Context, string) string { return "unknown" })
		Expect(got).To(Equal("newfleet"))
	})

	It("returns empty when every candidate is absent", func() {
		regDir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(regDir, "newfleet.json"),
			[]byte(`{"branch":"fleet","resolved_at":"2026-02-01T00:00:00Z"}`), 0o600)).To(Succeed())
		priorReg, hadReg := os.LookupEnv("SUPERVISOR_WORKER_MANAGER_DIR")
		Expect(os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", regDir)).To(Succeed())
		DeferCleanup(func() {
			if hadReg {
				_ = os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", priorReg)
			} else {
				_ = os.Unsetenv("SUPERVISOR_WORKER_MANAGER_DIR")
			}
		})
		got := fleetManagerSIDLiveWith(context.Background(),
			func(context.Context, string) string { return "absent" })
		Expect(got).To(BeEmpty())
	})
})
