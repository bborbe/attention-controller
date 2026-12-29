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

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeDtachWriter is a scripted PaneTextWriter that also implements
// DtachDelivery: a session with no WezTerm pane but a live dtach socket.
type fakeDtachWriter struct {
	*fakePaneWriter
	sockets   map[string]string
	statuses  map[string]string
	terminals map[string]string
	// screens is a queue of captured repaint texts; the last entry repeats.
	screens []string
	// screenOK, when false, makes every screen capture fail.
	screenOK bool
	sends    []dtachSent
	sendErr  error
	// onSend, when set, runs after every dtach -p write, so a spec can model the
	// screen updating as the text is drawn or the composer clearing on Enter.
	onSend      func(text string)
	screenCalls int
	// socketStates, when set, is a queue of lookup states the resolver returns
	// in order; the last entry repeats. Empty means a found socket whenever
	// sockets[sessionID] is set.
	socketStates []DtachSocketState
	// lookupFn, when set, replaces the scripted lookup so a spec can run the real
	// lookup over a fake `ps` seam.
	lookupFn func(ctx context.Context, sessionID string) (string, DtachSocketState)
	// verifyFn, when set, replaces the default true identity answer, so a spec
	// can model a process replaced between the resolve and the write.
	verifyFn    func(ctx context.Context, sessionID, socket string) bool
	verifyCalls int
	// terminalCalls counts DtachTerminal calls, so a spec can assert the
	// terminal snapshot is skipped on a waiting retry.
	terminalCalls int
}

type dtachSent struct {
	socket string
	text   string
}

func (f *fakeDtachWriter) DtachSocket(_ context.Context, sessionID string) (string, bool) {
	socket, ok := f.sockets[sessionID]
	return socket, ok && socket != ""
}

func (f *fakeDtachWriter) DtachSocketLookup(
	ctx context.Context,
	sessionID string,
) (string, DtachSocketState) {
	if f.lookupFn != nil {
		return f.lookupFn(ctx, sessionID)
	}
	if len(f.socketStates) > 0 {
		state := f.socketStates[0]
		if len(f.socketStates) > 1 {
			f.socketStates = f.socketStates[1:]
		}
		if state == DtachSocketFound {
			return f.sockets[sessionID], state
		}
		return "", state
	}
	socket, ok := f.sockets[sessionID]
	if !ok || socket == "" {
		return "", DtachSocketNotWrapped
	}
	return socket, DtachSocketFound
}

func (f *fakeDtachWriter) SessionStatus(_ context.Context, sessionID string) (string, bool) {
	status, ok := f.statuses[sessionID]
	return status, ok && status != ""
}

func (f *fakeDtachWriter) DtachTerminal(_ context.Context, socket string) string {
	f.terminalCalls++
	terminal, ok := f.terminals[socket]
	if !ok {
		return "none"
	}
	return terminal
}

func (f *fakeDtachWriter) DtachScreen(_ context.Context, _, _ string) (string, bool) {
	f.screenCalls++
	if !f.screenOK {
		return "", false
	}
	if len(f.screens) == 0 {
		return "", false
	}
	screen := f.screens[0]
	if len(f.screens) > 1 {
		f.screens = f.screens[1:]
	}
	return screen, true
}

func (f *fakeDtachWriter) DtachSendText(_ context.Context, socket, text string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sends = append(f.sends, dtachSent{socket: socket, text: text})
	if f.onSend != nil {
		f.onSend(text)
	}
	return nil
}

// DtachSocketVerify implements DtachSocketVerifier: true unless a spec says the
// identity changed before the write.
func (f *fakeDtachWriter) DtachSocketVerify(
	ctx context.Context,
	sessionID, socket string,
) bool {
	f.verifyCalls++
	if f.verifyFn != nil {
		return f.verifyFn(ctx, sessionID, socket)
	}
	return true
}

// dtachScreen renders a minimal Claude Code repaint: a composer line holding
// composerLine, the separator rule, and the status panel below it.
func dtachScreen(composerLine string) string {
	rule := "\x1b[38;2;62;99;221m────────────────────────\x1b[m\r\r\n"
	status := "  Haiku 5.5 [░░░] 8% · 77k\r\r\n" +
		"  ⏵⏵ auto mode on (shift+tab to cycle)\r\r\n"
	return "\x1b[H\x1b[J\r\r\n❯\u00a0" + composerLine + "\r\r\n" + rule + status
}

// dtachContinuationScreen renders the composer the way the TUI drew a stranded
// draft on 2026-12-28: the prompt glyph row is empty and the draft text sits
// on the indented continuation row below it.
func dtachContinuationScreen(composerLine string) string {
	rule := "\x1b[38;2;62;99;221m────────────────────────\x1b[m\r\r\n"
	status := "  Haiku 5.5 [░░░] 8% · 77k\r\r\n" +
		"  ⏵⏵ auto mode on (shift+tab to cycle)\r\r\n"
	return "\x1b[H\x1b[J\r\r\n❯\u00a0\r\r\n  " + composerLine + "\r\r\n" + rule + status
}

// dtachDialogScreen renders an open AskUserQuestion menu.
func dtachDialogScreen() string {
	return "\x1b[H\x1b[J\r\r\n" +
		"❯ 1. alpha\r\r\n" +
		"  2. beta\r\r\n" +
		"  Enter to select · ↑/↓ to navigate · Esc to cancel\r\r\n"
}

// fakeAnswerGuard scripts the pre-Enter card re-read: waiting is what
// DeliveryAnswerStillWaiting answers for a delivery that names a card. A
// delivery that names no card is refused (fail closed), like the production
// guard.
type fakeAnswerGuard struct {
	waiting bool
	// requireTie mirrors production's answer-identity check: a delivery with no
	// AnswerID must carry an AnswerStamp to be tied to the card, else it fails
	// closed.
	requireTie bool
	calls      int
	last       *PaneDelivery
}

func (f *fakeAnswerGuard) DeliveryAnswerStillWaiting(
	_ context.Context,
	d *PaneDelivery,
) bool {
	f.calls++
	f.last = d
	if d == nil || d.StoreItemID == "" {
		return false
	}
	if f.requireTie && d.AnswerID == "" && d.AnswerStamp == "" {
		return false
	}
	return f.waiting
}

// wideTailTranscript models a transcript whose line sits further back than the
// narrow tail: HoldsLine answers true only for the wide-tail request (since=0).
type wideTailTranscript struct {
	*fakeTranscriptReader
	wideHolds bool
}

func (f *wideTailTranscript) HoldsLine(sessionID, line string, since *int64) bool {
	if since != nil && *since == 0 && f.wideHolds {
		f.holdCalls = append(f.holdCalls, line)
		return true
	}
	return f.fakeTranscriptReader.HoldsLine(sessionID, line, since)
}

// HoldsLineAcrossContinuation keeps the wide-tail script on the continuation
// path: the embedded fake would otherwise answer from its maps.
func (f *wideTailTranscript) HoldsLineAcrossContinuation(
	sessionID, line string, since *int64, _ string, _ time.Time,
) bool {
	return f.HoldsLine(sessionID, line, since)
}

var _ = Describe("pane carrier dtach socket route", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		storeID   = "abcdef0123456789"
		claudeTTY = "/dev/ttys040"
		socket    = "/tmp/cc-detach-501/cc-100.sock"
	)
	var (
		ctx        context.Context
		base       *fakePaneWriter
		writer     *fakeDtachWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		delivery   *PaneDelivery
		line       string
	)

	BeforeEach(func() {
		ctx = context.Background()
		base = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: claudeTTY},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			// No WezTerm pane carries the session's tty: the no-pane refusal.
			panes:        map[int]Pane{},
			composer:     map[int]ComposerState{},
			composerLine: map[int]string{},
			sessionPanes: map[string]SessionPaneResult{
				sessionID: {Found: false, Reason: "no-pane"},
			},
		}
		writer = &fakeDtachWriter{
			fakePaneWriter: base,
			sockets:        map[string]string{sessionID: socket},
			statuses:       map[string]string{sessionID: "idle"},
			terminals:      map[string]string{socket: "none"},
			screens:        []string{dtachScreen("")},
			screenOK:       true,
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{sessionID: 100},
			holds:     map[string]bool{sessionID: true},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
			atPrompt:  map[string]bool{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		delivery = &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		line = "Operator answer, via attention board: allow [" + storeID + "]"
	})

	It("types the answer through the dtach socket and submits it", func() {
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2))
		Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: line}))
		Expect(writer.sends[1]).To(Equal(dtachSent{socket: socket, text: "\r"}))
		Expect(delivery.PendingLine).To(BeEmpty())
	})

	// SC6: failure to persist the submit intent prevents the keystroke on the
	// dtach socket route too — no socket write is sent and the in-process marker
	// is cleared.
	It("sends no socket write when the submit intent cannot be recorded", func() {
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		carrier.intents = &fakeSubmitIntents{recordErr: errors.New("store unavailable")}

		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("no keystroke sent"))
		Expect(writer.sends).To(BeEmpty(),
			"a failed intent write must not be followed by any socket write")
		Expect(delivery.PendingLine).To(BeEmpty(),
			"nothing was typed, so the in-process marker is cleared")
	})

	// A failed Enter record fails closed: the line is typed, but no Enter is sent.
	It("sends no Enter when the Enter record cannot be written", func() {
		writer.onSend = func(text string) {
			writer.screens = []string{dtachScreen(text)}
		}
		carrier.intents = &fakeSubmitIntents{enterErr: errors.New("store unavailable")}

		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)

		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("submit intent could not be recorded — no Enter sent"))
		Expect(writer.sends).To(HaveLen(1), "only the typed line; no Enter")
		Expect(writer.sends[0].text).NotTo(Equal("\r"))
	})

	// A killed or timed-out `ps` snapshot used to read as "not under dtach" and
	// refuse the answer with `no pane on …`. It retries within the answer's wait
	// and delivers exactly once when the snapshot succeeds.
	It("retries instead of refusing when the dtach snapshot fails once", func() {
		writer.socketStates = []DtachSocketState{DtachSocketLookupFailed, DtachSocketFound}
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("dtach socket lookup failed"))
		Expect(reason).NotTo(ContainSubstring("no pane on"))
		Expect(writer.sends).To(BeEmpty())

		verdict, reason = carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2), "exactly one text and one Enter")
		Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: line}))
		Expect(writer.sends[1]).To(Equal(dtachSent{socket: socket, text: "\r"}))
	})

	// SC1: the lookup resolves the socket with the full process snapshot killed
	// and the answer is delivered once.
	It("delivers once to an idle session while the full process snapshot is killed", func() {
		socketPath := filepath.Join(GinkgoT().TempDir(), "cc-test.sock")
		ln, err := net.Listen("unix", socketPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = ln.Close() })
		writeSessionRegistry(sessionID, os.Getpid())
		started := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		snapshotCalls := 0
		realLookup := &wrapperPaneTextWriter{
			dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
				if pid == os.Getpid() {
					return dtachProcRow{PID: pid, PPID: 100, Started: started}, nil
				}
				return dtachProcRow{
					PID: 100, PPID: 1, Started: started,
					Args: "dtach -A " + socketPath + " -r winch claude",
				}, nil
			},
			dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
				snapshotCalls++
				return nil, errors.New("ps snapshot failed: signal: killed")
			},
		}
		writer.sockets[sessionID] = socketPath
		writer.lookupFn = realLookup.DtachSocketLookup
		writer.verifyFn = realLookup.DtachSocketVerify
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2), "exactly one text and one Enter")
		Expect(snapshotCalls).To(BeZero(), "the full snapshot is never the first attempt")
	})

	// A session whose single-pid `ps` row cannot be read resolves through the
	// structural snapshot fallback; the pre-write check must verify it too, or
	// every write retries with a false "socket identity changed".
	It("delivers once when the socket resolves through the snapshot fallback", func() {
		socketPath := filepath.Join(GinkgoT().TempDir(), "cc-fallback.sock")
		ln, err := net.Listen("unix", socketPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = ln.Close() })
		writeSessionRegistry(sessionID, os.Getpid())
		startedText := "Thu Dec 24 12:00:00 2026"
		realLookup := &wrapperPaneTextWriter{
			dtachProcFunc: func(context.Context, int) (dtachProcRow, error) {
				return dtachProcRow{}, errors.New("ps -p failed")
			},
			dtachSnapshotFunc: func(context.Context) (dtachSnapshot, error) {
				return parseDtachSnapshot(
					" 100 1 ?? " + startedText + " dtach -n " + socketPath +
						" -r winch claude\n" +
						" " + strconv.Itoa(os.Getpid()) + " 100 ttys010 " +
						startedText + " claude --model opus\n",
				), nil
			},
		}
		writer.sockets[sessionID] = socketPath
		writer.lookupFn = realLookup.DtachSocketLookup
		writer.verifyFn = realLookup.DtachSocketVerify
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2))
	})

	// SC2: a process replaced between the resolve and the write (a reused pid,
	// a re-created socket) leads to a retry and zero bytes written.
	It("writes nothing and retries when the identity changes between resolve and write", func() {
		writer.verifyFn = func(context.Context, string, string) bool { return false }
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("socket identity changed before the write"))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
		Expect(writer.verifyCalls).To(BeNumerically(">=", 1))
		Expect(delivery.PendingLine).To(BeEmpty())
	})

	It("sends no Enter when the identity changes before the Enter", func() {
		writer.screens = []string{
			dtachScreen(""),   // initial guard
			dtachScreen(""),   // re-check before the text
			dtachScreen(line), // waitForDrawn sees our line
			dtachScreen(line), // composer check before Enter
		}
		calls := 0
		writer.verifyFn = func(context.Context, string, string) bool {
			calls++
			return calls == 1
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("socket identity changed before the write"))
		Expect(writer.sends).To(HaveLen(1), "the text was sent, the Enter was not")
		Expect(writer.sends[0].text).To(Equal(line))
	})

	It("still refuses a session genuinely not under dtach with the no-pane verdict", func() {
		writer.sockets = map[string]string{}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(Equal("no pane on " + claudeTTY + " for session 11111111"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never types into a busy session", func() {
		writer.statuses[sessionID] = "busy"
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("session busy"))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	// SC1: a session at its prompt with a background shell running reads
	// `status: shell`; the answer is delivered exactly once.
	It("delivers once to a session at its prompt with status shell", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2), "one typed line and one Enter")
		Expect(writer.sends[0]).To(Equal(dtachSent{socket: socket, text: line}))

		// The transcript now holds the line: a retry delivers nothing a second time.
		transcript.holdsAny[sessionID] = true
		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason = carrier.TypeIntoPane(ctx, second, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sends).To(HaveLen(2), "exactly one delivery")
	})

	// SC2: status shell never widens the gate into a running turn — the
	// transcript still shows the turn open, and the refusal names the turn,
	// not the status word.
	It("never types into a mid-turn session whose status reads shell", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = false
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("mid-turn"))
		Expect(reason).NotTo(ContainSubstring("status shell"))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	// SC2: an open menu whose status reads shell is refused for the menu, not
	// the status word.
	It("never types into an open menu whose status reads shell", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.screens = []string{dtachDialogScreen()}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("dialog"))
		Expect(reason).NotTo(ContainSubstring("status shell"))
		Expect(writer.sends).To(BeEmpty())
	})

	// SC2: an unsent draft whose status reads shell is refused for the draft,
	// not the status word.
	It("never types over an unsent draft whose status reads shell", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.screens = []string{dtachScreen("half-typed operator draft")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(reason).NotTo(ContainSubstring("status shell"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never types while an AskUserQuestion menu is open", func() {
		writer.statuses[sessionID] = "waiting"
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("open menu or prompt"))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never types over unsent operator text in the composer", func() {
		writer.screens = []string{dtachScreen("half-typed operator draft")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never types into an open dialog", func() {
		writer.screens = []string{dtachDialogScreen()}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("dialog"))
		Expect(writer.sends).To(BeEmpty())
	})

	// While an AskUserQuestion menu is open a ctrl_l attach emits only the
	// clear-screen and terminal-mode bytes (34 bytes, no frame). That is not a
	// composer: it must read as unreadable and send nothing.
	It("sends nothing when the capture carries no repaint", func() {
		writer.screens = []string{"\x1b[H\x1b[J\x1b(B\x0f\x1b[?2004h\x1b[<u\x1b[>5u\x1b[>4;2m"}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("unreadable"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("refuses when the screen cannot be captured", func() {
		writer.screenOK = false
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("unreadable"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("delivers once when the draft clears", func() {
		writer.screens = []string{dtachScreen("operator draft")}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(writer.sends).To(BeEmpty())

		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		writer.screens = []string{dtachScreen("")}
		verdict, _ = carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sends).To(HaveLen(2))
	})

	// The operator can start typing between the guard read and the text write.
	It("sends no text when the composer changes before the write", func() {
		writer.screens = []string{dtachScreen(""), dtachScreen("operator started typing")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(writer.sends).To(BeEmpty())
	})

	// The operator can start typing between the text write and the Enter.
	It("sends no Enter when the composer no longer holds exactly our line", func() {
		writer.screens = []string{
			dtachScreen(""),               // initial guard
			dtachScreen(""),               // re-check before the text
			dtachScreen(line),             // waitForDrawn sees our line
			dtachScreen("operator draft"), // re-check before Enter: changed
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("changed before Enter"))
		Expect(writer.sends).To(HaveLen(1), "the text was sent, the Enter was not")
		Expect(writer.sends[0].text).To(Equal(line))
	})

	It("does not send Enter when the state becomes busy before the Enter", func() {
		writer.screens = []string{
			dtachScreen(""),
			dtachScreen(""),
			dtachScreen(line),
		}
		writer.onSend = func(text string) {
			if text == line {
				writer.statuses[sessionID] = "busy"
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("session busy"))
		Expect(writer.sends).To(HaveLen(1))
	})

	It("delivers at most once across the socket and pane routes", func() {
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sends).To(HaveLen(2))
		sendsAfterFirst := len(writer.sends)

		// The session regains a WezTerm pane and a new delivery entry is built
		// (as after a restart or reattach); the transcript already holds the line.
		transcript.holdsAny[sessionID] = true
		base.panes = map[int]Pane{7: {PaneID: 7, TTYName: claudeTTY}}
		base.composer[7] = ComposerEmpty
		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, second, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sends).To(HaveLen(sendsAfterFirst), "nothing is sent a second time")
		Expect(base.sent).To(BeEmpty(), "the pane route does not type the same answer again")
	})

	It("submits its own stranded line without retyping", func() {
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		transcript.holds[sessionID] = false
		writer.screens = []string{dtachScreen(line)}
		writer.onSend = func(text string) {
			if text == "\r" {
				transcript.holdsAny[sessionID] = true
				writer.screens = []string{dtachScreen("")}
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(1), "only the Enter is sent")
		Expect(writer.sends[0].text).To(Equal("\r"))
	})

	// The pane route widens the transcript search to the wide tail when a
	// previous attempt may have landed (a restart dropped the in-process marker).
	It("does not re-type a line the wide transcript tail already holds after a restart", func() {
		carrier.transcripts = &wideTailTranscript{
			fakeTranscriptReader: transcript,
			wideHolds:            true,
		}
		transcript.holds[sessionID] = false
		delivery.PriorAttempt = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sends).To(BeEmpty())
	})

	// A bare line is retypeable once the transcript is past the lag window: a
	// pending bare marker whose line is no longer in the composer must not
	// dead-end every later attempt in dtachSubmit's "changed before Enter".
	It("retypes a bare pending line that is no longer in the composer", func() {
		delivery.PendingLine = "wake line"
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		transcript.holds[sessionID] = false
		transcript.offsets[sessionID] = 50 + transcriptLagBytes + 1
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "wake line", true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2))
		Expect(writer.sends[0].text).To(Equal("wake line"))
		Expect(writer.sends[1].text).To(Equal("\r"))
	})

	It("keeps a non-bare pending line uncertain when the composer no longer holds it", func() {
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		transcript.holds[sessionID] = false
		writer.screens = []string{dtachScreen("")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("delivery uncertain"))
		Expect(writer.sends).To(BeEmpty())
	})

	// An earlier delivery typed a line whose Enter never went out; the composer
	// still holds it. A later delivery must submit that stranded line first, not
	// refuse it as text it did not type.
	It("submits its own stranded earlier line before sending the new one", func() {
		const earlier = "earlier carrier line"
		transcript.holds[sessionID] = false
		swallow := true
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				if swallow {
					return
				}
				if len(writer.screens) > 0 && strings.Contains(writer.screens[0], earlier) {
					transcript.holds[sessionID] = true
				}
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		now := t0
		carrier.now = func() time.Time { return now }
		first := &PaneDelivery{SessionID: sessionID, StoreItemID: "first-item"}
		verdict, _ := carrier.TypeIntoPane(ctx, first, earlier, false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(writer.screens[0]).To(ContainSubstring(earlier))
		sendsAfterFirst := len(writer.sends)

		now = t0.Add(10 * time.Second)
		swallow = false
		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, second, "new answer", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends[sendsAfterFirst:]).To(HaveLen(3))
		Expect(writer.sends[sendsAfterFirst].text).To(Equal("\r"),
			"the stranded line is submitted first")
		Expect(writer.sends[sendsAfterFirst+1].text).To(ContainSubstring("new answer"))
		Expect(writer.sends[sendsAfterFirst+2].text).To(Equal("\r"))
	})

	// the pre-Enter card re-read must not kill
	// stranded-line recovery. The stranded line belongs to an earlier delivery's
	// card; the guard reads that card's own item id, never an empty one.
	It("submits a stranded answer line when its card still waits with the guard wired", func() {
		const earlier = "earlier carrier line"
		transcript.holds[sessionID] = false
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true})
		swallow := true
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				if swallow {
					return
				}
				if len(writer.screens) > 0 && strings.Contains(writer.screens[0], earlier) {
					transcript.holds[sessionID] = true
				}
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		now := t0
		carrier.now = func() time.Time { return now }
		first := &PaneDelivery{SessionID: sessionID, StoreItemID: "first-item"}
		verdict, _ := carrier.TypeIntoPane(ctx, first, earlier, false)
		Expect(verdict).To(Equal(DeliveryRetry))
		sendsAfterFirst := len(writer.sends)

		now = t0.Add(10 * time.Second)
		swallow = false
		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, second, "new answer", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends[sendsAfterFirst].text).To(Equal("\r"),
			"the stranded line is submitted first")
	})

	// Safety control: the stranded line's card no longer waits, so no Enter.
	It("never presses Enter on a stranded answer line whose card no longer waits", func() {
		const earlier = "earlier carrier line"
		transcript.holds[sessionID] = false
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: false})
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		first := &PaneDelivery{SessionID: sessionID, StoreItemID: "first-item"}
		verdict, _ := carrier.TypeIntoPane(ctx, first, earlier, false)
		Expect(verdict).To(Equal(DeliveryRetry))
		sendsAfterFirst := len(writer.sends)

		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, second, "new answer", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
		Expect(writer.sends).To(HaveLen(sendsAfterFirst), "no Enter for the stranded line")
	})

	// the fixed limit of Enters is enforced inside
	// dtachSubmit's attempt loop, not only before the call.
	It("stops the Enter loop at the fixed limit of Enters inside one submit", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		carrier.submitAttempts = 3
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		delivery.PendingEnterSent = true
		delivery.PendingEnterCount = maxStrandedEnters - 1
		delivery.PendingEnterAt = t0.Add(-time.Hour)
		writer.screens = []string{dtachContinuationScreen(line)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("waiting for the transcript"))
		Expect(reason).To(ContainSubstring(strconv.Itoa(maxStrandedEnters) + " Enters"))
		Expect(writer.sends).To(HaveLen(1), "only the last allowed Enter is sent")
	})

	// The Enter count of a stranded earlier line survives its retries, so the
	// fixed limit holds across attempts too.
	It("stops retrying a stranded earlier line after the fixed limit of Enters", func() {
		const earlier = "earlier carrier line"
		transcript.holds[sessionID] = false
		carrier.submitAttempts = maxStrandedEnters
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		first := &PaneDelivery{SessionID: sessionID, StoreItemID: "first-item"}
		verdict, _ := carrier.TypeIntoPane(ctx, first, earlier, false)
		Expect(verdict).To(Equal(DeliveryRetry))
		sendsAfterFirst := len(writer.sends)
		Expect(sendsAfterFirst).To(Equal(1+maxStrandedEnters),
			"the typed line plus the limit of Enters")

		second := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, second, "new answer", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("waiting for the transcript"))
		Expect(writer.sends).To(HaveLen(sendsAfterFirst), "no further Enter")
	})

	It("stops the Enter loop when the context is cancelled", func() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		writer.screens = []string{dtachScreen(line)}
		verdict, reason := carrier.dtachSubmit(cancelled, delivery, socket, line, false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("cancel"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("reports the delivery target for the refusal log", func() {
		writer.terminals[socket] = "ghostty"
		dtach, terminal := carrier.DeliveryTarget(ctx, sessionID, DeliveryRefuse)
		Expect(dtach).To(BeTrue())
		Expect(terminal).To(Equal("ghostty"))
		Expect(writer.terminalCalls).To(Equal(1))
	})

	// The terminal needs a full `ps` snapshot (3 s bound) and this runs inside
	// the delivery loop on every non-ok attempt. A waiting retry must not pay
	// for it.
	It("skips the terminal snapshot on a waiting retry", func() {
		writer.terminals[socket] = "ghostty"
		dtach, terminal := carrier.DeliveryTarget(ctx, sessionID, DeliveryRetry)
		Expect(dtach).To(BeTrue())
		Expect(terminal).To(Equal("skipped"))
		Expect(writer.terminalCalls).To(BeZero())
	})

	// SC1 recovery: a stranded answer line drawn on the continuation row below
	// an empty prompt row is submitted with one Enter and never retyped.
	It("submits a stranded answer line on the continuation row below an empty prompt row", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.screens = []string{dtachContinuationScreen(line)}
		writer.onSend = func(text string) {
			if text == "\r" {
				transcript.holdsAny[sessionID] = true
				writer.screens = []string{dtachScreen("")}
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(1), "only the Enter is sent — never a retype")
		Expect(writer.sends[0].text).To(Equal("\r"))
	})

	// SC1 safety: someone can add words to the stranded line — an exact match
	// only, never a prefix or an item-id containment match.
	It("never presses Enter when the stranded line carries extra text", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.screens = []string{dtachContinuationScreen(line + " extra words")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never presses Enter when the continuation row holds other text", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		writer.screens = []string{dtachContinuationScreen("operator draft")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("no socket write sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	// A stranded line from an earlier delivery of the same card, whose card no
	// longer waits for delivery, is never Entered.
	It("never presses Enter for a superseded answer's stranded line", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		oldLine := "Operator answer, via attention board: allow [" + storeID +
			" @ 2026-12-28T21:00:00Z]"
		carrier.rememberTyped(ctx, dtachTypedKey(sessionID), typedLine{
			sessionID: sessionID, line: oldLine, at: 50, hasAt: true,
		})
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: false})
		writer.screens = []string{dtachContinuationScreen(oldLine)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
		Expect(writer.sends).To(BeEmpty())
	})

	// A pre-change answer carries an empty AnswerID even when its typed record
	// names the card; the line's answered-at stamp must reach the guard so the
	// delivery is tied to the card instead of failing closed forever.
	It("submits a stranded pre-change answer tied by its answered-at stamp", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		oldLine := "Operator answer, via attention board: allow [" + storeID +
			" @ 2026-12-28T21:00:00Z]"
		carrier.rememberTyped(ctx, dtachTypedKey(sessionID), typedLine{
			sessionID: sessionID, line: oldLine, at: 50, hasAt: true,
			storeItemID: storeID, answerID: "",
		})
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true, requireTie: true})
		delivery.AnswerID = AnswerID("answer-1")
		writer.screens = []string{dtachContinuationScreen(oldLine)}
		writer.onSend = func(text string) {
			if text == "\r" {
				if len(writer.screens) > 0 && strings.Contains(writer.screens[0], oldLine) {
					transcript.holdsAny[sessionID] = true
				}
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends[0].text).To(Equal("\r"), "the stranded line is submitted first")
	})

	// A legacy stranded answer line (typed record written before the card id
	// was stored) is tied to its card by the line's own marker and submitted
	// when that card still waits.
	It("submits a legacy stranded answer line tied by its rendered marker", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		oldLine := "Operator answer, via attention board: allow [" + storeID +
			" @ 2026-12-28T21:00:00Z]"
		carrier.rememberTyped(ctx, dtachTypedKey(sessionID), typedLine{
			sessionID: sessionID, line: oldLine, at: 50, hasAt: true,
		})
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true})
		writer.screens = []string{dtachContinuationScreen(oldLine)}
		writer.onSend = func(text string) {
			if text == "\r" {
				if len(writer.screens) > 0 && strings.Contains(writer.screens[0], oldLine) {
					transcript.holdsAny[sessionID] = true
				}
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends[0].text).To(Equal("\r"), "the stranded line is submitted first")
	})

	// Stranded text that carries no card marker cannot be tied to a card: it is
	// never Entered and the carrier drops its claim so it is treated as foreign
	// composer text instead of wedging the session.
	It("never presses Enter on stranded text that cannot be tied to a card", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		carrier.rememberTyped(ctx, dtachTypedKey(sessionID), typedLine{
			sessionID: sessionID, line: "untied old text", at: 50, hasAt: true,
		})
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true})
		writer.screens = []string{dtachContinuationScreen("untied old text")}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("composer holds text this delivery did not type"))
		Expect(writer.sends).To(BeEmpty())
		Expect(
			carrier.typedHere(dtachTypedKey(sessionID), sessionID, "untied old text"),
		).To(BeFalse(),
			"the untied record is dropped so it is foreign text")
	})

	// The bounded wait after an Enter already sent applies to a stranded line's
	// retry too, not only to the delivery's own line.
	It("waits on a stranded line whose Enter was already sent inside the window", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		oldLine := "Operator answer, via attention board: allow [" + storeID +
			" @ 2026-12-28T21:00:00Z]"
		carrier.rememberTyped(ctx, dtachTypedKey(sessionID), typedLine{
			sessionID: sessionID, line: oldLine, at: 50, hasAt: true,
			enterSent: true, enterCount: 1, enterAt: libtime.DateTime(t0),
		})
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true})
		writer.screens = []string{dtachContinuationScreen(oldLine)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("Enter was already sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	It("never presses Enter when the transcript already holds the line", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holdsAny[sessionID] = true
		writer.screens = []string{dtachContinuationScreen(line)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sends).To(BeEmpty())
	})

	// Two retries in a row submit once: after the first Enter is sent and the
	// transcript has not confirmed yet, a second attempt waits instead of
	// pressing Enter again.
	It("submits a stranded line once across two retries", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false // the transcript does not confirm yet
		carrier.submitAttempts = 1
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		writer.screens = []string{dtachContinuationScreen(line)}
		first, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(writer.sends).To(HaveLen(1), "the first retry presses Enter once")
		second, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(second).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("Enter was already sent"))
		Expect(writer.sends).To(HaveLen(1), "the second retry presses no Enter")
	})

	// the answer guard is for answer deliveries only.
	// A bare wake line (a manager wake for one item, a compact-trio command)
	// names an item id but is not an answer — it must still be typed and Entered
	// when the guard would refuse that card as an answer.
	It("types a bare wake line even when the answer guard refuses its card", func() {
		guard := &fakeAnswerGuard{waiting: false}
		carrier.SetAnswerGuard(guard)
		writer.screens = []string{dtachScreen("")}
		writer.onSend = func(text string) {
			if text == "\r" {
				writer.screens = []string{dtachScreen("")}
				return
			}
			writer.screens = []string{dtachScreen(text)}
		}
		wake := &PaneDelivery{SessionID: sessionID, StoreItemID: storeID}
		verdict, reason := carrier.TypeIntoPane(ctx, wake, "wake line", true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(2), "the wake line and its Enter")
	})

	// SC1 safety: the card is re-read directly before the Enter, so an answer
	// taken by the Stop-hook pointer poll, withdrawn or superseded is never
	// pressed into the session.
	It("never presses Enter when the answer no longer waits for delivery", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		guard := &fakeAnswerGuard{waiting: false}
		carrier.SetAnswerGuard(guard)
		writer.screens = []string{dtachContinuationScreen(line)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
		Expect(reason).To(ContainSubstring("no Enter sent"))
		Expect(writer.sends).To(BeEmpty())
		Expect(guard.calls).To(BeNumerically(">=", 1))
	})

	It(
		"never presses Enter when the pointer poll takes the answer between typing and the Enter",
		func() {
			writer.statuses[sessionID] = "shell"
			transcript.atPrompt[sessionID] = true
			guard := &fakeAnswerGuard{waiting: false}
			carrier.SetAnswerGuard(guard)
			writer.screens = []string{dtachScreen("")}
			writer.onSend = func(text string) {
				if text == line {
					writer.screens = []string{dtachScreen(text)}
				}
			}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
			Expect(writer.sends).To(HaveLen(1), "the text was typed, the Enter was not sent")
			Expect(writer.sends[0].text).To(Equal(line))
		},
	)

	It("presses Enter when the answer still waits for delivery", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true})
		writer.screens = []string{dtachContinuationScreen(line)}
		writer.onSend = func(text string) {
			if text == "\r" {
				transcript.holdsAny[sessionID] = true
				writer.screens = []string{dtachScreen("")}
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(1))
		Expect(writer.sends[0].text).To(Equal("\r"))
	})

	// "typed" and "Enter sent" are kept apart. A line
	// typed before a controller restart — including an old stored record that has
	// no enter_sent field at all — is submitted with one Enter when the input
	// holds exactly the line, the transcript lacks it and the card still waits.
	It("submits a line from an old stored record with no enter_sent field with one Enter", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		intents := &fakeSubmitIntents{
			intent: &SubmitIntent{Line: line, Offset: 50, HasOffset: true},
		}
		carrier.intents = intents
		writer.screens = []string{dtachContinuationScreen(line)}
		writer.onSend = func(text string) {
			if text == "\r" {
				transcript.holdsAny[sessionID] = true
				writer.screens = []string{dtachScreen("")}
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(1), "only the Enter is sent")
		Expect(writer.sends[0].text).To(Equal("\r"))
		Expect(intents.enters).To(HaveLen(1), "the Enter is recorded in the durable intent")
	})

	// A restored marker whose stored Enter WAS sent waits instead of pressing
	// again right away.
	It("waits on a restored marker whose Enter was already sent", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		last := libtime.DateTime(t0)
		intents := &fakeSubmitIntents{
			intent: &SubmitIntent{
				Line: line, Offset: 50, HasOffset: true,
				EnterSent: true, EntersSent: 1, LastEnterAt: &last,
			},
		}
		carrier.intents = intents
		writer.screens = []string{dtachContinuationScreen(line)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("Enter was already sent"))
		Expect(writer.sends).To(BeEmpty())
	})

	// An Enter swallowed (line still there after the bounded wait, no transcript
	// line, card still waiting) gets one more Enter.
	It("sends one more Enter when the previous Enter was swallowed after the bounded wait", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		carrier.submitAttempts = 1
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		delivery.PendingEnterSent = true
		delivery.PendingEnterCount = 1
		delivery.PendingEnterAt = t0.Add(-10 * time.Second)
		writer.screens = []string{dtachContinuationScreen(line)}
		writer.onSend = func(text string) {
			if text == "\r" {
				transcript.holdsAny[sessionID] = true
				writer.screens = []string{dtachScreen("")}
			}
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sends).To(HaveLen(1), "one more Enter")
	})

	// Past the fixed upper limit of Enters the carrier waits for the transcript.
	It("never sends another Enter once the fixed limit of Enters is spent", func() {
		writer.statuses[sessionID] = "shell"
		transcript.atPrompt[sessionID] = true
		transcript.holds[sessionID] = false
		t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
		carrier.now = func() time.Time { return t0 }
		delivery.PendingLine = line
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		delivery.PendingEnterSent = true
		delivery.PendingEnterCount = maxStrandedEnters
		delivery.PendingEnterAt = t0.Add(-time.Hour)
		writer.screens = []string{dtachContinuationScreen(line)}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("waiting for the transcript"))
		Expect(writer.sends).To(BeEmpty())
	})

	Describe("DtachFallbackSocket", func() {
		It("returns the socket for a tty-present session with no pane", func() {
			got, ok, failed := carrier.DtachFallbackSocket(
				ctx,
				DeliveryRefuse,
				"no pane on "+claudeTTY+" for session "+sessionID,
				sessionID,
			)
			Expect(ok).To(BeTrue())
			Expect(failed).To(BeFalse())
			Expect(got).To(Equal(socket))
		})

		It("leaves a malformed target refusal as not-wrapped", func() {
			_, ok, failed := carrier.DtachFallbackSocket(
				ctx,
				DeliveryRefuse,
				`target "keeper-census" is not a session id — no pane to deliver to`,
				"keeper-census",
			)
			Expect(ok).To(BeFalse())
			Expect(failed).To(BeFalse())
		})

		It("leaves a session not under dtach as not-wrapped", func() {
			writer.sockets = map[string]string{}
			_, ok, failed := carrier.DtachFallbackSocket(
				ctx,
				DeliveryRefuse,
				"no pane on "+claudeTTY+" for session "+sessionID,
				sessionID,
			)
			Expect(ok).To(BeFalse())
			Expect(failed).To(BeFalse())
		})

		It("reports a failed dtach lookup so the caller retries", func() {
			writer.socketStates = []DtachSocketState{DtachSocketLookupFailed}
			_, ok, failed := carrier.DtachFallbackSocket(
				ctx,
				DeliveryRefuse,
				"no pane on "+claudeTTY+" for session "+sessionID,
				sessionID,
			)
			Expect(ok).To(BeFalse())
			Expect(failed).To(BeTrue())
		})
	})
})
