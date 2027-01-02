// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"
)

var _ = Describe("dtach delivery", func() {
	Describe("parseDtachSnapshot", func() {
		const lstart = "Wed Dec 23 23:50:08 2026"
		It("reads pid, ppid, tty, start time and args from a ps snapshot", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -n /tmp/cc-detach-501/cc-100.sock -r winch -z env CC_DETACHED=1 claude\n" +
					" 101   100 ttys042 " + lstart + " claude --model opus\n" +
					" 102    50 ttys007 " + lstart + " dtach -a /tmp/cc-detach-501/cc-100.sock -r winch -E\n",
			)
			Expect(snap).To(HaveLen(3))
			Expect(snap[100].TTY).To(BeEmpty(), "a daemonized server has no controlling terminal")
			Expect(snap[101].TTY).To(Equal("/dev/ttys042"))
			Expect(snap[102].TTY).To(Equal("/dev/ttys007"))
			Expect(snap[100].PPID).To(Equal(1))
			Expect(snap[101].Started).To(Equal(time.Date(2026, 12, 23, 23, 50, 8, 0, time.UTC)))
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
		const lstart = "Wed Dec 23 23:50:08 2026"
		It("walks the parent chain from the claude pid to its dtach server", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -n /tmp/cc-detach-501/cc-100.sock -r winch claude\n" +
					" 101   100 ttys042 " + lstart + " claude --model opus\n",
			)
			Expect(snap.socketForPID(101)).To(Equal("/tmp/cc-detach-501/cc-100.sock"))
		})

		It("returns empty for a session that is not dtach-wrapped", func() {
			snap := parseDtachSnapshot(
				" 200   100 ttys010 " + lstart + " claude --model opus\n",
			)
			Expect(snap.socketForPID(200)).To(BeEmpty())
		})
	})

	Describe("terminalForSocket", func() {
		const lstart = "Wed Dec 23 23:50:08 2026"
		It("names WezTerm when the attach client's ancestor is wezterm-gui", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007 " + lstart + " dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007 " + lstart + " -zsh\n" +
					" 103    50 ttys007 " + lstart + " /Applications/WezTerm.app/Contents/MacOS/wezterm-gui\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("wezterm"))
		})

		It("names Ghostty when the attach client's ancestor is ghostty", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007 " + lstart + " dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007 " + lstart + " /bin/zsh\n" +
					" 103    50 ttys007 " + lstart + " /Applications/Ghostty.app/Contents/MacOS/ghostty\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("ghostty"))
		})

		It("reports none when no client is attached", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -n /tmp/a.sock -r winch claude\n" +
					" 101   100 ttys042 " + lstart + " claude --model opus\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("none"))
		})

		It("reports unknown when no terminal ancestor is in the chain", func() {
			snap := parseDtachSnapshot(
				" 100     1 ??      " + lstart + " dtach -A /tmp/a.sock -r winch claude\n" +
					" 101   102 ttys007 " + lstart + " dtach -a /tmp/a.sock -r winch -E\n" +
					" 102   103 ttys007 " + lstart + " -zsh\n" +
					" 103    50 ttys007 " + lstart + " launchd\n",
			)
			Expect(snap.terminalForSocket("/tmp/a.sock")).To(Equal("unknown"))
		})
	})

	// newTestUnixSocket creates a real unix-domain socket file and returns its path.
	newTestUnixSocket := func() string {
		path := filepath.Join(GinkgoT().TempDir(), "cc-test.sock")
		ln, err := net.Listen("unix", path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = ln.Close() })
		return path
	}

	// writeSessionRegistryProcStart writes one session registry entry carrying a
	// procStart (the UTC start time the lookup compares against).
	writeSessionRegistryProcStart := func(sessionID string, pid int, procStart string) {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "sessions")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		body := `{"sessionId":"` + sessionID + `","pid":` + strconv.Itoa(pid) +
			`,"entrypoint":"cli","cwd":"/tmp","procStart":"` + procStart + `"}`
		Expect(os.WriteFile(
			filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(body), 0o600,
		)).To(Succeed())
	}

	Describe("parseDtachProc", func() {
		It("parses pid, ppid, tty, UTC start time and args from one ps row", func() {
			row, err := parseDtachProc(
				context.Background(),
				" 101 100 ttys042 Wed Dec 23 23:50:08 2026 claude --model opus\n", 101,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.PID).To(Equal(101))
			Expect(row.PPID).To(Equal(100))
			Expect(row.TTY).To(Equal("/dev/ttys042"))
			Expect(row.Started).To(Equal(time.Date(2026, 12, 23, 23, 50, 8, 0, time.UTC)))
			Expect(row.Started.Location()).To(Equal(time.UTC))
			Expect(row.Args).To(Equal("claude --model opus"))
		})

		It("names only the pid when a row cannot be parsed and never echoes the argv", func() {
			_, err := parseDtachProc(
				context.Background(),
				" 100 1 ?? not a date secret-argv-token x y\n", 100,
			)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pid 100"))
			Expect(err.Error()).NotTo(ContainSubstring("secret-argv-token"))
		})

		It("names only the pid when ps returns no row for it", func() {
			_, err := parseDtachProc(context.Background(), "", 100)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pid 100"))
		})
	})

	Describe("dtachProcEnv", func() {
		It("forces UTC and the C locale for the single-pid ps reads", func() {
			env := dtachProcEnv()
			Expect(env).To(ContainElement("TZ=UTC"))
			Expect(env).To(ContainElement("LC_ALL=C"))
		})
	})

	Describe("DtachSocketLookup", func() {
		const sessionID = "11111111-2222-3333-4444-555555555555"

		It("resolves the socket with the full process snapshot killed (SC1)", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			snapshotCalls := 0
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{PID: pid, PPID: 100, Started: time.Now().UTC()}, nil
					}
					return dtachProcRow{
						PID: 100, PPID: 1, Started: time.Now().UTC(),
						Args: "dtach -A " + socketPath + " -r winch -z env CC_DETACHED=1 claude",
					}, nil
				},
				dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
					snapshotCalls++
					return nil, errors.New("ps snapshot failed: signal: killed")
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(socket).To(Equal(socketPath))
			Expect(snapshotCalls).To(BeZero(), "the full snapshot is never the first attempt")
		})

		It(
			"returns a retry on a single-pid ps timeout and does not start the full snapshot",
			func() {
				writeSessionRegistry(sessionID, os.Getpid())
				snapshotCalls := 0
				writer := &wrapperPaneTextWriter{
					dtachProcFunc: func(ctx context.Context, _ int) (dtachProcRow, error) {
						<-ctx.Done()
						return dtachProcRow{}, ctx.Err()
					},
					dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
						snapshotCalls++
						return nil, errors.New("snapshot must not run on an overloaded host")
					},
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				socket, state := writer.DtachSocketLookup(ctx, sessionID)
				Expect(state).To(Equal(DtachSocketLookupFailed))
				Expect(socket).To(BeEmpty())
				Expect(snapshotCalls).To(BeZero())
			},
		)

		It(
			"falls back to the full snapshot only for a structural ps failure on a live process",
			func() {
				socketPath := newTestUnixSocket()
				writeSessionRegistry(sessionID, os.Getpid())
				pid := strconv.Itoa(os.Getpid())
				writer := &wrapperPaneTextWriter{
					dtachProcFunc: func(context.Context, int) (dtachProcRow, error) {
						return dtachProcRow{}, errors.New("ps -p failed")
					},
					dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
						return parseDtachSnapshot(
							" 100 1 ?? Wed Dec 23 23:50:08 2026 dtach -n " + socketPath +
								" -r winch claude\n" +
								" " + pid + " 100 ttys010 Wed Dec 23 23:50:08 2026 claude --model opus\n",
						), nil
					},
				}
				socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
				Expect(state).To(Equal(DtachSocketFound))
				Expect(socket).To(Equal(socketPath))
			},
		)

		It("verifies a socket resolved through the structural snapshot fallback", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			pid := strconv.Itoa(os.Getpid())
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(context.Context, int) (dtachProcRow, error) {
					return dtachProcRow{}, errors.New("ps -p failed")
				},
				dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
					return parseDtachSnapshot(
						" 100 1 ?? Wed Dec 23 23:50:08 2026 dtach -n " + socketPath +
							" -r winch claude\n" +
							" " + pid + " 100 ttys010 Wed Dec 23 23:50:08 2026 claude --model opus\n",
					), nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(writer.DtachSocketVerify(
				context.Background(), sessionID, socket,
			)).To(BeTrue(), "the fallback path must verify too")
		})

		It("reports a failed lookup when the fallback snapshot errors too", func() {
			writeSessionRegistry(sessionID, os.Getpid())
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(context.Context, int) (dtachProcRow, error) {
					return dtachProcRow{}, errors.New("ps -p failed")
				},
				dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
					return nil, errors.New("ps snapshot failed: signal: killed")
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketLookupFailed))
			Expect(socket).To(BeEmpty())
		})

		It("reports not-wrapped when the parent chain has no dtach server", func() {
			writeSessionRegistry(sessionID, os.Getpid())
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					return dtachProcRow{PID: pid, PPID: 1, Started: time.Now().UTC()}, nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketNotWrapped))
			Expect(socket).To(BeEmpty())
		})

		It("reports not-wrapped when the registry pid was reused by another process", func() {
			writeSessionRegistryProcStart(sessionID, os.Getpid(), "Wed Dec 23 23:50:08 2026")
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					return dtachProcRow{
						PID: pid, PPID: 100,
						Started: time.Date(2026, 12, 24, 0, 50, 8, 0, time.UTC),
					}, nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketNotWrapped))
			Expect(socket).To(BeEmpty())
		})

		It("matches the registry procStart as UTC when the record and the ps row agree", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistryProcStart(sessionID, os.Getpid(), "Wed Dec 23 23:50:08 2026")
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{
							PID: pid, PPID: 100,
							Started: time.Date(2026, 12, 23, 23, 50, 8, 0, time.UTC),
						}, nil
					}
					return dtachProcRow{
						PID: 100, PPID: 1, Started: time.Now().UTC(),
						Args: "dtach -A " + socketPath + " -r winch claude",
					}, nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(socket).To(Equal(socketPath))
		})

		It("parses the ps start time as UTC whatever the local zone is", func() {
			original := time.Local
			time.Local = time.FixedZone("TEST+01", 3600)
			DeferCleanup(func() { time.Local = original })
			row, err := parseDtachProc(
				context.Background(),
				" 101 100 ttys042 Wed Dec 23 23:50:08 2026 claude --model opus\n", 101,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.Started).To(Equal(time.Date(2026, 12, 23, 23, 50, 8, 0, time.UTC)))
			Expect(row.Started.Location()).To(Equal(time.UTC))
		})

		It("falls back to the snapshot when the ancestor hop bound is reached", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			snapshotCalls := 0
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					// A parent chain deeper than dtachAncestorHops with no dtach
					// ancestor inside the bound.
					return dtachProcRow{
						PID: pid, PPID: pid + 1, Started: time.Now().UTC(),
					}, nil
				},
				dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
					snapshotCalls++
					return parseDtachSnapshot(
						" 100 1 ?? Wed Dec 23 23:50:08 2026 dtach -n " + socketPath +
							" -r winch claude\n",
					), nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(snapshotCalls).To(Equal(1), "the snapshot is consulted once on the hop bound")
			Expect(state).To(Equal(DtachSocketNotWrapped),
				"the snapshot uses the same hop bound, so it finds no dtach ancestor either")
			Expect(socket).To(BeEmpty())
		})

		It("reports a failed lookup when the parsed socket does not exist", func() {
			writeSessionRegistry(sessionID, os.Getpid())
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{PID: pid, PPID: 100, Started: time.Now().UTC()}, nil
					}
					return dtachProcRow{
						PID: 100, PPID: 1, Started: time.Now().UTC(),
						Args: "dtach -A /nonexistent/cc-test.sock -r winch claude",
					}, nil
				},
			}
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketLookupFailed))
			Expect(socket).To(BeEmpty())
		})
	})

	Describe("DtachSocketVerify", func() {
		const sessionID = "11111111-2222-3333-4444-555555555555"

		It(
			"is true while the resolved identity holds and false once the process start changes",
			func() {
				socketPath := newTestUnixSocket()
				writeSessionRegistryProcStart(sessionID, os.Getpid(), "Wed Dec 23 23:50:08 2026")
				started := time.Date(2026, 12, 23, 23, 50, 8, 0, time.UTC)
				writer := &wrapperPaneTextWriter{
					dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
						if pid == os.Getpid() {
							return dtachProcRow{PID: pid, PPID: 100, Started: started}, nil
						}
						return dtachProcRow{
							PID: 100, PPID: 1, Started: started,
							Args: "dtach -A " + socketPath + " -r winch claude",
						}, nil
					},
				}
				_, state := writer.DtachSocketLookup(context.Background(), sessionID)
				Expect(state).To(Equal(DtachSocketFound))
				Expect(
					writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
				).To(BeTrue())

				started = started.Add(time.Second)
				Expect(
					writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
				).To(BeFalse(),
					"a reused pid with a new start time must not receive the write")
			},
		)

		It("is false when the dtach server is replaced by another pid", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			started := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			serverPID := 100
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{PID: pid, PPID: serverPID, Started: started}, nil
					}
					return dtachProcRow{
						PID: serverPID, PPID: 1, Started: started,
						Args: "dtach -A " + socketPath + " -r winch claude",
					}, nil
				},
			}
			_, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(
				writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
			).To(BeTrue())

			serverPID = 101
			Expect(
				writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
			).To(BeFalse(), "a replaced dtach server pid must not receive the write")
		})

		It("is false when the dtach server's start time changes", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			started := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			serverStarted := started
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{PID: pid, PPID: 100, Started: started}, nil
					}
					return dtachProcRow{
						PID: 100, PPID: 1, Started: serverStarted,
						Args: "dtach -A " + socketPath + " -r winch claude",
					}, nil
				},
			}
			_, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(
				writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
			).To(BeTrue())

			serverStarted = serverStarted.Add(time.Second)
			Expect(
				writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
			).To(BeFalse(), "a remembered identity with a new server start must not receive the write")
		})

		It("is false when the socket no longer matches the session's resolved socket", func() {
			socketPath := newTestUnixSocket()
			writeSessionRegistry(sessionID, os.Getpid())
			started := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					if pid == os.Getpid() {
						return dtachProcRow{PID: pid, PPID: 100, Started: started}, nil
					}
					return dtachProcRow{
						PID: 100, PPID: 1, Started: started,
						Args: "dtach -A " + socketPath + " -r winch claude",
					}, nil
				},
			}
			_, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketFound))
			Expect(
				writer.DtachSocketVerify(context.Background(), sessionID, socketPath),
			).To(BeTrue())
			Expect(writer.DtachSocketVerify(
				context.Background(), sessionID, "/tmp/other.sock",
			)).To(BeFalse())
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

		It(
			"classifies a draft on the continuation row below an empty prompt row as holding that line",
			func() {
				screen := prefix +
					"\x1b[m\r\r\n❯\u00a0\r\r\n  one line draft\r\r\n" +
					rule + status
				obs := observeComposerText(screen)
				Expect(obs.State).To(Equal(ComposerBusy))
				Expect(obs.Live).To(BeTrue())
				Expect(composerHoldsLine(obs, "one line draft")).To(BeTrue())
				Expect(composerHoldsLine(obs, "one line")).To(BeFalse(),
					"a prefix of the line is not the line")
				Expect(composerHoldsLine(obs, "one line draft plus extra words")).To(BeFalse(),
					"the composer holds less than the wanted line")
			},
		)

		It("matches a line below several leading empty rows", func() {
			obs := ComposerObservation{
				State: ComposerBusy, Live: true, Rows: []string{"", "", "one line draft"},
			}
			Expect(composerHoldsLine(obs, "one line draft")).To(BeTrue())
		})

		It("never matches when every row is empty", func() {
			obs := ComposerObservation{
				State: ComposerBusy, Live: true, Rows: []string{"", ""},
			}
			Expect(composerHoldsLine(obs, "one line draft")).To(BeFalse())
		})

		It("never matches a line with an empty row in the middle", func() {
			obs := ComposerObservation{
				State: ComposerBusy, Live: true, Rows: []string{"", "one line", "", "draft"},
			}
			Expect(composerHoldsLine(obs, "one line draft")).To(BeFalse())
		})

		It("never matches a line the continuation row holds with extra words", func() {
			screen := prefix +
				"\x1b[m\r\r\n❯\u00a0\r\r\n  one line draft plus extra words\r\r\n" +
				rule + status
			obs := observeComposerText(screen)
			Expect(obs.State).To(Equal(ComposerBusy))
			Expect(composerHoldsLine(obs, "one line draft")).To(BeFalse(),
				"someone can add words to the stranded line — exact equality only")
		})
	})
})
