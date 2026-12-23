// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"
)

var _ = Describe("dtach delivery", func() {
	Describe("parseDtachSnapshot", func() {
		It("reads pid, ppid, tty and args from a ps snapshot", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -n /tmp/cc-detach-501/cc-100.sock -r winch -z env CC_DETACHED=1 claude\n" +
					" 101   100 ttys042  claude --model opus\n" +
					" 102    50 ttys007  dtach -a /tmp/cc-detach-501/cc-100.sock -r winch -E\n",
			)
			Expect(snap).To(HaveLen(3))
			Expect(snap[100].TTY).To(BeEmpty(), "a daemonized server has no controlling terminal")
			Expect(snap[101].TTY).To(Equal("/dev/ttys042"))
			Expect(snap[102].TTY).To(Equal("/dev/ttys007"))
			Expect(snap[100].PPID).To(Equal(1))
		})
	})

	Describe("dtachSocketFromArgs", func() {
		DescribeTable(
			"reads the socket after the mode flag",
			func(args, want string) {
				Expect(dtachSocketFromArgs(args)).To(Equal(want))
			},
			Entry(
				"server -A",
				"dtach -A /tmp/a.sock -r winch -z env CC_DETACHED=1 claude",
				"/tmp/a.sock",
			),
			Entry("server -n", "dtach -n /tmp/b.sock -r winch claude", "/tmp/b.sock"),
			Entry("attach -a", "dtach -a /tmp/c.sock -r ctrl_l -E", "/tmp/c.sock"),
			Entry("not dtach", "claude --model opus", ""),
			Entry("too short", "dtach -a", ""),
		)
	})

	Describe("socketForPID", func() {
		It("walks the parent chain from the claude pid to its dtach server", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -n /tmp/cc-detach-501/cc-100.sock -r winch claude\n" +
					" 101   100 ttys042  claude --model opus\n",
			)
			Expect(snap.socketForPID(101)).To(Equal("/tmp/cc-detach-501/cc-100.sock"))
		})

		It("returns empty for a session that is not dtach-wrapped", func() {
			snap := parseDtachSnapshot(" 200   100 ttys010  claude --model opus\n")
			Expect(snap.socketForPID(200)).To(BeEmpty())
		})
	})

	Describe("terminalForSocket", func() {
		It("names WezTerm when the attach client's ancestor is wezterm-gui", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007  dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007  -zsh\n" +
					" 103    50 ttys007  /Applications/WezTerm.app/Contents/MacOS/wezterm-gui\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("wezterm"))
		})

		It("names Ghostty when the attach client's ancestor is ghostty", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007  dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007  /bin/zsh\n" +
					" 103    50 ttys007  /Applications/Ghostty.app/Contents/MacOS/ghostty\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("ghostty"))
		})

		It("reports none when no client is attached", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -n /tmp/a.sock -r winch claude\n" +
					" 101   100 ttys042  claude --model opus\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("none"))
		})

		It("reports unknown when no terminal ancestor is in the chain", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??       dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007  dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007  -zsh\n" +
					" 103    50 ttys007  launchd\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("unknown"))
		})
	})

	Describe("OpenPTY", func() {
		It("opens a pty at the requested size and resizes it", func() {
			master, slave, err := OpenPTY(context.Background(), 24, 80)
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				_ = master.Close()
				_ = slave.Close()
			}()
			ws, err := unix.IoctlGetWinsize(int(master.Fd()), unix.TIOCGWINSZ)
			Expect(err).NotTo(HaveOccurred())
			Expect(int(ws.Row)).To(Equal(24))
			Expect(int(ws.Col)).To(Equal(80))
			Expect(SetPTYSize(context.Background(), master, 30, 100)).To(Succeed())
			ws, err = unix.IoctlGetWinsize(int(master.Fd()), unix.TIOCGWINSZ)
			Expect(err).NotTo(HaveOccurred())
			Expect(int(ws.Row)).To(Equal(30))
			Expect(int(ws.Col)).To(Equal(100))
		})
	})

	// The screen read captures the raw repaint Claude Code emits after a Ctrl-L:
	// clear-screen, rows separated by \r\r\n, SGR escapes and column moves. The
	// existing observeComposerText must classify it exactly as it classifies a
	// WezTerm get-text capture.
	Describe("a dtach Ctrl-L repaint", func() {
		const rule = "\x1b[38;2;62;99;221m────────────────────────\x1b[m\r\r\n"
		const status = "  Haiku 5.5 [░░░] 8% · 77k · 📁 tmp\r\r\n" +
			"  ⏵⏵ auto mode on (shift+tab to cycle)\r\r\n"
		prefix := "\x1b[H\x1b[J\x1b[?2026h\x1b[?25l\x1b[H\x1b[2K" +
			"\x1b[H \x1b[38;2;215;119;87m▐\x1b[12G\x1b[0;1mClaude Code \x1b[0;38;2;168;168;168mv2.1.357\x1b[m\r\r\n" +
			"\x1b[m\r\r\n"

		It("classifies an empty composer with a faint placeholder as empty", func() {
			screen := prefix +
				"\x1b[m\r\r\n❯\u00a0\x1b[2mTry \"how does <filepath> work?\"\x1b[m\r\r\n" +
				rule + status
			obs := observeComposerText(screen)
			Expect(obs.State).To(Equal(ComposerEmpty))
			Expect(obs.Live).To(BeTrue())
		})

		It("classifies a one-line draft as busy holding that line", func() {
			screen := prefix +
				"\x1b[m\r\r\n❯\u00a0\x1b[38;2;255;255;255mone line draft\x1b[39m   \x1b[m\r\r\n" +
				rule + status
			obs := observeComposerText(screen)
			Expect(obs.State).To(Equal(ComposerBusy))
			Expect(obs.Live).To(BeTrue())
			Expect(composerHoldsLine(obs, "one line draft")).To(BeTrue())
		})

		It("classifies a wrapped multi-line draft as busy with both rows", func() {
			screen := prefix +
				"\x1b[m\r\r\n❯\u00a0\x1b[38;2;255;255;255mfirst line\x1b[39m   \x1b[m\r\r\n" +
				"  second line\r\r\n" +
				rule + status
			obs := observeComposerText(screen)
			Expect(obs.State).To(Equal(ComposerBusy))
			Expect(obs.Live).To(BeTrue())
			Expect(obs.Rows).To(HaveLen(2))
			Expect(strings.Join(obs.Rows, "")).To(Equal("first linesecond line"))
		})

		It("classifies a draft the TUI drew short as not holding the whole line", func() {
			screen := prefix +
				"\x1b[m\r\r\n❯\u00a0short\r\r\n" + rule + status
			obs := observeComposerText(screen)
			Expect(obs.State).To(Equal(ComposerBusy))
			Expect(composerHoldsLine(obs, "short draft")).To(BeFalse())
		})
	})
})
