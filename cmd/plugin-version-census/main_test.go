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

	It("refuses --reload with --no-panes", func() {
		var out, errOut bytes.Buffer
		Expect(run([]string{"--reload", "--no-panes"}, &out, &errOut)).To(Equal(2))
		Expect(errOut.String()).To(ContainSubstring("--reload needs pane resolution"))
	})

	It("renders the jump target once a pane resolves", func() {
		writeMarker("1.0.0", 1)
		rows := census([]session{{SessionID: "aaaa1111bbbb", Name: "n1", PID: 1}},
			"2.0.0", cacheDir, "claude-supervisor", "supervisor")
		attachPanes(staleRows(rows), map[int]string{1: "7"})
		Expect(rows[0].Jump).To(Equal("/supervisor:jump 7"))
		Expect(render(rows, "2.0.0")).
			To(ContainSubstring("  aaaa1111  loaded 1.0.0  n1  /supervisor:jump 7"))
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

	It("runs the --reload lever end to end and reports the delta", func() {
		writeMarker("1.0.0", 7)
		sessionsJSON := filepath.Join(GinkgoT().TempDir(), "sessions.json")
		Expect(os.WriteFile(sessionsJSON,
			[]byte(`[{"sessionId":"aaaa1111bbbb","name":"n1","pid":7}]`), 0o644)).To(Succeed())
		binDir := GinkgoT().TempDir()
		prior, had := os.LookupEnv("PATH")
		Expect(os.Setenv("PATH", binDir+":"+prior)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv("PATH", prior)
			} else {
				_ = os.Unsetenv("PATH")
			}
		})
		newMarker := filepath.Join(
			cacheDir, "claude-supervisor", "supervisor", "2.0.0", ".in_use", "7",
		)
		wezterm := `#!/bin/sh
if [ "$1" = "cli" ] && [ "$2" = "list" ]; then
  echo '[{"pane_id":4,"tty_name":"/dev/ttys003"}]'
  exit 0
fi
if [ "$1" = "cli" ] && [ "$2" = "get-text" ]; then
  printf '❯ \n'
  exit 0
fi
if [ "$1" = "cli" ] && [ "$2" = "send-text" ]; then
  mkdir -p '` + filepath.Dir(newMarker) + `' && touch '` + newMarker + `'
  exit 0
fi
exit 1
`
		Expect(os.WriteFile(filepath.Join(binDir, "wezterm"), []byte(wezterm), 0o755)).
			To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "ps"),
			[]byte("#!/bin/sh\necho '  7 ttys003'\n"), 0o755)).To(Succeed())
		ready, settle, poll := reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval
		reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval =
			2*time.Second, 2*time.Second, 10*time.Millisecond
		DeferCleanup(func() {
			reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval = ready, settle, poll
		})
		var out, errOut bytes.Buffer
		code := run([]string{
			"--reload", "--installed-json", installedJSON,
			"--cache-dir", cacheDir, "--sessions-json", sessionsJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
		Expect(out.String()).To(ContainSubstring(
			"  aaaa1111  pane 4  reloaded  (marker moved 1.0.0 → 2.0.0)"))
		Expect(out.String()).To(ContainSubstring("lever: reached 1 pane(s)"))
		Expect(out.String()).To(ContainSubstring("installed: 2.0.0 · live: 1 · stale: 0"))
	})

	It("reports a failed pane read once and emits no per-row no-resolvable-pane", func() {
		writeMarker("1.0.0", 7)
		sessionsJSON := filepath.Join(GinkgoT().TempDir(), "sessions.json")
		Expect(os.WriteFile(sessionsJSON,
			[]byte(`[{"sessionId":"aaaa1111bbbb","name":"n1","pid":7}]`), 0o644)).To(Succeed())
		binDir := GinkgoT().TempDir()
		prior, had := os.LookupEnv("PATH")
		Expect(os.Setenv("PATH", binDir+":"+prior)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv("PATH", prior)
			} else {
				_ = os.Unsetenv("PATH")
			}
		})
		Expect(os.WriteFile(filepath.Join(binDir, "wezterm"),
			[]byte("#!/bin/sh\nexit 1\n"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "ps"),
			[]byte("#!/bin/sh\necho '  7 ttys003'\n"), 0o755)).To(Succeed())
		var out, errOut bytes.Buffer
		code := run([]string{
			"--reload", "--installed-json", installedJSON,
			"--cache-dir", cacheDir, "--sessions-json", sessionsJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
		Expect(errOut.String()).To(ContainSubstring("pane read failed"))
		Expect(out.String()).NotTo(ContainSubstring("no resolvable pane"))
		Expect(out.String()).To(ContainSubstring("lever: reached 0 pane(s)"))
	})

	It("emits the lever block in --json", func() {
		writeMarker("1.0.0", 7)
		sessionsJSON := filepath.Join(GinkgoT().TempDir(), "sessions.json")
		Expect(os.WriteFile(sessionsJSON,
			[]byte(`[{"sessionId":"aaaa1111bbbb","name":"n1","pid":7}]`), 0o644)).To(Succeed())
		binDir := GinkgoT().TempDir()
		prior, had := os.LookupEnv("PATH")
		Expect(os.Setenv("PATH", binDir+":"+prior)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv("PATH", prior)
			} else {
				_ = os.Unsetenv("PATH")
			}
		})
		newMarker := filepath.Join(
			cacheDir, "claude-supervisor", "supervisor", "2.0.0", ".in_use", "7",
		)
		wezterm := `#!/bin/sh
if [ "$1" = "cli" ] && [ "$2" = "list" ]; then
  echo '[{"pane_id":4,"tty_name":"/dev/ttys003"}]'
  exit 0
fi
if [ "$1" = "cli" ] && [ "$2" = "get-text" ]; then
  printf '❯ \n'
  exit 0
fi
if [ "$1" = "cli" ] && [ "$2" = "send-text" ]; then
  mkdir -p '` + filepath.Dir(newMarker) + `' && touch '` + newMarker + `'
  exit 0
fi
exit 1
`
		Expect(os.WriteFile(filepath.Join(binDir, "wezterm"), []byte(wezterm), 0o755)).
			To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "ps"),
			[]byte("#!/bin/sh\necho '  7 ttys003'\n"), 0o755)).To(Succeed())
		ready, settle, poll := reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval
		reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval =
			2*time.Second, 2*time.Second, 10*time.Millisecond
		DeferCleanup(func() {
			reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval = ready, settle, poll
		})
		var out, errOut bytes.Buffer
		code := run([]string{
			"--json", "--reload", "--installed-json", installedJSON,
			"--cache-dir", cacheDir, "--sessions-json", sessionsJSON,
		}, &out, &errOut)
		Expect(code).To(Equal(0))
		Expect(out.String()).To(ContainSubstring(`"lever"`))
		Expect(out.String()).To(ContainSubstring(`"reached": 1`))
		Expect(out.String()).To(ContainSubstring(`"ok": true`))
		Expect(out.String()).To(ContainSubstring(`"pane": "4"`))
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
