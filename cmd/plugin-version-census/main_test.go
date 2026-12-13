// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"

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
})
