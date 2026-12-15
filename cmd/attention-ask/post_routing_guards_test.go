// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("attention-ask post routing guards", func() {
	writeScript := func(dir, name, body string) {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env python3\n"+body), 0o755)).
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
		writeTask := func(root, name, body string) {
			dir := filepath.Join(root, "vault", "25 Tasks")
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
		}

		It("allows an option-less card before every failure path", func() {
			Expect(wideReachRefusal(nil, "sess1", "/nonexistent", "/nonexistent")).To(BeEmpty())
		})

		It("allows when the producer has no task", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Other.md", "---\nclaude_session_id: other\nstatus: in_progress\n---\n")
			scripts := GinkgoT().TempDir()
			writeScript(scripts, "task-decision-resolver.py", "import sys\nsys.exit(1)\n")
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})

		It("allows when the machine has no vault root at all", func() {
			scripts := GinkgoT().TempDir()
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts,
				filepath.Join(GinkgoT().TempDir(), "missing"),
			)).To(BeEmpty())
		})

		It("refuses when the resolver is unavailable and a task exists", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md", "---\nclaude_session_id: sess1\nstatus: in_progress\n---\n")
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", GinkgoT().TempDir(), root,
			)
			Expect(refusal).To(ContainSubstring("resolver is unavailable"))
		})

		It("refuses on a pending wide-reach decision", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md", "---\nclaude_session_id: sess1\nstatus: in_progress\n---\n")
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"pending","record":"40 Decisions/TDR X.md","reason":""}`)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring(
				"wide-reach decision pending (40 Decisions/TDR X.md)"))
		})

		It("allows on an accepted decision", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md", "---\nclaude_session_id: sess1\nstatus: in_progress\n---\n")
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"accepted","record":"40 Decisions/TDR X.md"}`)
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})

		It("refuses when the resolver reports scan-failed", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md", "---\nclaude_session_id: sess1\nstatus: in_progress\n---\n")
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"scan-failed","reason":"vault unreadable"}`)
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring("could not run (vault unreadable)"))
		})

		It("refuses when the resolver emits unparseable output", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md", "---\nclaude_session_id: sess1\nstatus: in_progress\n---\n")
			scripts := GinkgoT().TempDir()
			writeScript(scripts, "task-decision-resolver.py", "print('not-json')\n")
			refusal := wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)
			Expect(refusal).To(ContainSubstring("check failed"))
		})

		It("ignores a completed task page for the session", func() {
			root := GinkgoT().TempDir()
			writeTask(root, "Mine.md",
				"---\nclaude_session_id: sess1\nstatus: completed\n---\n")
			scripts := GinkgoT().TempDir()
			writeResolver(scripts, `{"status":"pending","record":"x"}`)
			Expect(wideReachRefusal(
				[]postOption{{Label: "yes"}}, "sess1", scripts, root,
			)).To(BeEmpty())
		})
	})

	Describe("runPost integration", func() {
		startPostStore := func(status int, respBody string) *httptest.Server {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.WriteHeader(status)
				_, _ = w.Write([]byte(respBody))
			}))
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
			taskDir := filepath.Join(root, "vault", "25 Tasks")
			Expect(os.MkdirAll(taskDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(taskDir, "Mine.md"),
				[]byte("---\nclaude_session_id: sess1\nstatus: in_progress\n---\n"),
				0o644)).To(Succeed())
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
