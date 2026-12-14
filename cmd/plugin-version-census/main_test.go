// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("plugin-version-census", func() {
	var cacheDir, installedJSON string

	BeforeEach(func() {
		cacheDir = GinkgoT().TempDir()
		installedJSON = filepath.Join(GinkgoT().TempDir(), "installed_plugins.json")
		Expect(os.WriteFile(installedJSON, []byte(
			`{"plugins":{"supervisor@claude-supervisor":[{"installPath":"/x/y/2.0.0"}]}}`),
			0o644)).To(Succeed())
	})

	writeMarker := func(version string, pid int) {
		dir := filepath.Join(cacheDir, "claude-supervisor", "supervisor", version, ".in_use")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)), nil, 0o644)).To(Succeed())
	}

	It("marks stale/current/unknown and renders them", func() {
		writeMarker("1.0.0", 1)
		writeMarker("2.0.0", 2)
		sessions := []session{
			{SessionID: "aaaa1111bbbb", Name: "n1", PID: 1},
			{SessionID: "cccc2222dddd", Name: "n2", PID: 2},
			{SessionID: "eeee3333ffff", Name: "n3", PID: 3},
		}
		installed := installedVersion(installedJSON, "supervisor", "claude-supervisor")
		Expect(installed).To(Equal("2.0.0"))
		rows := census(sessions, installed, cacheDir, "claude-supervisor", "supervisor")
		Expect(rows[0].State).To(Equal("stale"))
		Expect(rows[0].Sid8).To(Equal("aaaa1111"))
		line := render(rows, installed)
		Expect(line).To(ContainSubstring("installed: 2.0.0 · live: 3 · stale: 1 · unknown: 1"))
		Expect(line).To(ContainSubstring("  aaaa1111  loaded 1.0.0  n1  —"))
	})

	It("refuses --reload (lever not yet ported)", func() {
		var out, errOut bytes.Buffer
		Expect(run([]string{"--reload"}, &out, &errOut)).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("--reload is not yet ported"))
	})

	It("errors when there is no live-session source", func() {
		var out, errOut bytes.Buffer
		Expect(run([]string{"--installed-json", installedJSON}, &out, &errOut)).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("no live-session source"))
	})

	It("reads --sessions-json and emits JSON", func() {
		writeMarker("2.0.0", 2)
		sessionsJSON := filepath.Join(GinkgoT().TempDir(), "sessions.json")
		Expect(os.WriteFile(sessionsJSON,
			[]byte(`[{"sessionId":"cccc2222dddd","name":"n2","pid":2}]`), 0o644)).To(Succeed())
		var out, errOut bytes.Buffer
		code := run([]string{
			"--json", "--installed-json", installedJSON,
			"--cache-dir", cacheDir, "--sessions-json", sessionsJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
		Expect(out.String()).To(ContainSubstring(`"installed": "2.0.0"`))
		Expect(out.String()).To(ContainSubstring(`"state": "current"`))
	})

	It("newestMarker picks the newest marker by mtime for one pid", func() {
		writeMarker("0.9.0", 7)
		writeMarker("0.114.1", 7)
		oldPath := filepath.Join(
			cacheDir,
			"claude-supervisor",
			"supervisor",
			"0.9.0",
			".in_use",
			"7",
		)
		newPath := filepath.Join(
			cacheDir,
			"claude-supervisor",
			"supervisor",
			"0.114.1",
			".in_use",
			"7",
		)
		// Force distinct mtimes: 0.9.0 older, 0.114.1 newer — the reading must follow
		// mtime, not the lexicographically-larger version string.
		Expect(os.Chtimes(oldPath, mustTime(1000), mustTime(1000))).To(Succeed())
		Expect(os.Chtimes(newPath, mustTime(2000), mustTime(2000))).To(Succeed())
		m := newestMarker(cacheDir, "claude-supervisor", "supervisor", 7)
		Expect(m).NotTo(BeNil())
		Expect(m.Version).To(Equal("0.114.1"))
	})

	It("errors with exit 2 when the liveness probe is missing", func() {
		var out, errOut bytes.Buffer
		code := run([]string{
			"--installed-json", installedJSON, "--cache-dir", cacheDir,
			"--liveness", "/nonexistent/session-liveness.py",
		}, &out, &errOut)
		Expect(code).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("session-liveness.py not found"))
	})
})

// mustTime builds a fixed time for os.Chtimes in the multi-marker test.
func mustTime(sec int64) time.Time {
	return time.Unix(sec, 0)
}
