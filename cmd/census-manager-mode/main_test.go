// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("census-manager-mode", func() {
	var vault, sessionsDir, liveJSON string

	BeforeEach(func() {
		vault = GinkgoT().TempDir()
		sessionsDir = GinkgoT().TempDir()
		liveJSON = filepath.Join(GinkgoT().TempDir(), "live.json")
	})

	write := func(path, content string) {
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
	}
	writePage := func(dir, name, content string) {
		write(filepath.Join(vault, dir, name), content)
	}
	writeRegistry := func(sid, entrypoint string) {
		write(filepath.Join(sessionsDir, sid+".json"),
			`{"sessionId":"`+sid+`","entrypoint":"`+entrypoint+`"}`)
	}

	It("reports a defect when a live sdk-cli session owns a topic page", func() {
		writePage(
			"23 Topics",
			"My Topic.md",
			"---\nstatus: in_progress\nclaude_session_id: s1\n---\nbody\n",
		)
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(1))
		Expect(out.String()).To(Equal("s1 My Topic DEFECT manager-running-headless\n"))
	})

	It("is clean when the sdk-cli session owns only a task page", func() {
		writePage("25 Tasks", "A Task.md", "---\nstatus: in_progress\nclaude_session_id: s1\n---\n")
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
		Expect(
			out.String(),
		).To(Equal("manager-mode census ok: 1 live session(s), none a headless manager\n"))
	})

	It("is clean when a tab (cli) session owns a topic page", func() {
		writePage(
			"23 Topics",
			"My Topic.md",
			"---\nstatus: in_progress\nclaude_session_id: s1\n---\n",
		)
		writeRegistry("s1", "cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
	})

	It("joins a session id recorded only in metrics_sessions", func() {
		writePage(
			"24 Goals",
			"A Goal.md",
			"---\nstatus: in_progress\nmetrics_sessions:\n    - session_id: s9\n      started_at: x\n---\n",
		)
		writeRegistry("s9", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s9"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(1))
		Expect(out.String()).To(Equal("s9 A Goal DEFECT manager-running-headless\n"))
	})

	It("refuses (exit 2) when the vault is missing", func() {
		var out, errOut bytes.Buffer
		Expect(run([]string{"--vault", "/nonexistent/vault"}, &out, &errOut)).To(Equal(2))
	})

	It("refuses (exit 2) when the registry is unreadable", func() {
		writePage("23 Topics", "T.md", "---\nstatus: in_progress\n---\n")
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", "/nonexistent/sessions", "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when a vault page cannot be read", func() {
		writePage("23 Topics", "secret.md", "---\nstatus: in_progress\n---\n")
		pagePath := filepath.Join(vault, "23 Topics", "secret.md")
		Expect(os.Chmod(pagePath, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(pagePath, 0o644) })
		writeRegistry("s1", "cli")
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("reading page"))
	})

	It("refuses (exit 2) when a registry file cannot be read", func() {
		writePage("23 Topics", "T.md", "---\nstatus: in_progress\n---\n")
		regPath := filepath.Join(sessionsDir, "bad.json")
		Expect(os.WriteFile(regPath, []byte(`{"sessionId":"s1"}`), 0o644)).To(Succeed())
		Expect(os.Chmod(regPath, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(regPath, 0o644) })
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when the registry directory is unreadable", func() {
		writePage("23 Topics", "T.md", "---\nstatus: in_progress\n---\n")
		Expect(os.Chmod(sessionsDir, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(sessionsDir, 0o755) })
		write(liveJSON, `[]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("identity registry is unreadable"))
	})

	It("refuses (exit 2) when the liveness probe is missing", func() {
		writePage("23 Topics", "T.md", "---\nstatus: in_progress\n---\n")
		writeRegistry("s1", "cli")
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--liveness", "/nonexistent/probe.py",
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("liveness probe not found"))
	})

	It("joins an unindented metrics_sessions list item", func() {
		writePage(
			"24 Goals",
			"U.md",
			"---\nstatus: in_progress\nmetrics_sessions:\n- session_id: s5\n  started_at: x\n---\n",
		)
		writeRegistry("s5", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s5"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(1))
		Expect(out.String()).To(Equal("s5 U DEFECT manager-running-headless\n"))
	})

	It("is clean when the sdk-cli session owns only a completed topic page", func() {
		writePage("23 Topics", "Done.md", "---\nstatus: completed\nclaude_session_id: s1\n---\n")
		writeRegistry("s1", "sdk-cli")
		write(liveJSON, `[{"sessionId":"s1"}]`)
		var out, errOut bytes.Buffer
		code := run([]string{
			"--vault", vault, "--sessions-dir", sessionsDir, "--live-json", liveJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
	})
})
