// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("plugin-version-census pane lever", func() {
	DescribeTable("plainLine",
		func(line, want string) {
			Expect(plainLine(line)).To(Equal(want))
		},
		Entry("SGR", "\x1b[0;2mghost\x1b[0m", "ghost"),
		Entry("OSC", "\x1b]0;title\x07text", "text"),
		Entry("DCS", "\x1bP1$r0m\x1b\\text", "text"),
	)

	DescribeTable("sgrAttrs",
		func(escape string, want []int) {
			Expect(sgrAttrs(escape)).To(Equal(want))
		},
		Entry("bare reset is 0", "\x1b[m", []int{0}),
		Entry("empty middle parameter is 0", "\x1b[1;;2m", []int{1, 0, 2}),
		Entry("truecolor sub-parameters", "\x1b[38;2;1;2;3m", []int{38, 2, 1, 2, 3}),
		Entry("non-SGR escape", "\x1b[?25h", nil),
	)

	DescribeTable("visibleIsDim",
		func(segment string, want bool) {
			Expect(visibleIsDim(segment)).To(Equal(want))
		},
		Entry("dim placeholder", "\x1b[0;2mTry something\x1b[0m", true),
		Entry("typed text", "draft ok", false),
		Entry("truecolor is not faint", "\x1b[38;2;1;2;3mtext\x1b[0m", false),
		Entry("256-colour index 2 is not faint", "\x1b[38;5;2mtext\x1b[0m", false),
		Entry("reset then typed text", "\x1b[0;2mghost\x1b[0mdraft ok", false),
		Entry("no visible characters", "\x1b[0;2m   \x1b[0m", false),
		Entry("faint cancelled by 22", "\x1b[2mghost\x1b[22mtyped", false),
	)

	DescribeTable("paneIsReady",
		func(text string, want bool) {
			Expect(paneIsReady(text)).To(Equal(want))
		},
		Entry("empty composer", "❯ \n", true),
		Entry("dim placeholder is ready", "❯ \x1b[0;2mTry \"how does … work?\"\x1b[0m\n", true),
		Entry("typed draft is not ready", "❯ draft ok\n", false),
		Entry("no glyph is not ready", "output line\n", false),
		Entry("position rule uses the last prompt line",
			"❯ earlier prompt\noutput\n❯ \n", true),
	)

	Describe("panesForPIDs", func() {
		var binDir string
		BeforeEach(func() {
			binDir = GinkgoT().TempDir()
			prior, had := os.LookupEnv("PATH")
			Expect(os.Setenv("PATH", binDir+":"+prior)).To(Succeed())
			DeferCleanup(func() {
				if had {
					_ = os.Setenv("PATH", prior)
				} else {
					_ = os.Unsetenv("PATH")
				}
			})
		})
		writeScript := func(name, body string) {
			path := filepath.Join(binDir, name)
			Expect(os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755)).To(Succeed())
		}

		It("joins pid to pane by tty", func() {
			writeScript("wezterm", `if [ "$1" = "cli" ] && [ "$2" = "list" ]; then
  echo '[{"pane_id":7,"tty_name":"/dev/ttys003"}]'
  exit 0
fi
exit 1
`)
			writeScript("ps", `echo "  123 ttys003"`)
			panes, ok := panesForPIDs([]int{123})
			Expect(ok).To(BeTrue())
			Expect(panes).To(Equal(map[int]string{123: "7"}))
		})

		It("reports ok=false when wezterm fails", func() {
			writeScript("wezterm", "exit 1\n")
			writeScript("ps", `echo "  123 ttys003"`)
			panes, ok := panesForPIDs([]int{123})
			Expect(ok).To(BeFalse())
			Expect(panes).To(BeNil())
		})
	})

	Describe("reloadPane", func() {
		var cacheDir, binDir string
		BeforeEach(func() {
			cacheDir = GinkgoT().TempDir()
			binDir = GinkgoT().TempDir()
			prior, had := os.LookupEnv("PATH")
			Expect(os.Setenv("PATH", binDir+":"+prior)).To(Succeed())
			DeferCleanup(func() {
				if had {
					_ = os.Setenv("PATH", prior)
				} else {
					_ = os.Unsetenv("PATH")
				}
			})
			ready, settle, poll := reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval
			reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval =
				2*time.Second, 2*time.Second, 10*time.Millisecond
			DeferCleanup(func() {
				reloadReadyTimeout, reloadSettleTimeout, reloadPollInterval =
					ready, settle, poll
			})
		})
		writeMarker := func(version string, pid int) {
			dir := filepath.Join(cacheDir, "claude-supervisor", "supervisor", version, ".in_use")
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)), nil, 0o644)).To(Succeed())
		}
		writeWezterm := func(getText, sendText string) {
			body := `#!/bin/sh
if [ "$1" = "cli" ] && [ "$2" = "get-text" ]; then
  printf '%s' '` + getText + `'
  exit 0
fi
if [ "$1" = "cli" ] && [ "$2" = "send-text" ]; then
  ` + sendText + `
  exit 0
fi
exit 1
`
			Expect(os.WriteFile(filepath.Join(binDir, "wezterm"), []byte(body), 0o755)).
				To(Succeed())
		}

		It("succeeds when the newest marker moves", func() {
			writeMarker("1.0.0", 7)
			newMarker := filepath.Join(
				cacheDir, "claude-supervisor", "supervisor", "2.0.0", ".in_use", "7",
			)
			writeWezterm("❯ \n", "mkdir -p '"+filepath.Dir(newMarker)+"' && touch '"+newMarker+"'")
			result := reloadPane("4", 7, cacheDir, "claude-supervisor", "supervisor")
			Expect(result.OK).To(BeTrue())
			Expect(result.Why).To(Equal("marker moved 1.0.0 → 2.0.0"))
		})

		It("fails when there is no marker before the send", func() {
			writeWezterm("❯ \n", "")
			result := reloadPane("4", 7, cacheDir, "claude-supervisor", "supervisor")
			Expect(result.OK).To(BeFalse())
			Expect(result.Why).To(Equal("no marker before the send — unverified"))
		})

		It("fails when the composer holds a typed draft", func() {
			writeMarker("1.0.0", 7)
			writeWezterm("❯ draft ok\n", "")
			result := reloadPane("4", 7, cacheDir, "claude-supervisor", "supervisor")
			Expect(result.OK).To(BeFalse())
			Expect(result.Why).To(Equal("composer not empty — pane not idle at a prompt"))
		})
	})
})
