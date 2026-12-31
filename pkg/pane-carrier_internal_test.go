// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakePaneWriter is a scripted PaneTextWriter.
type fakePaneWriter struct {
	sessionTTY map[string]string
	// sessionTTYStates scripts SessionTTYLookup's state per session.
	sessionTTYStates map[string]SessionTTYState
	// sessionTTYLookupFn, when set, scripts SessionTTYLookup per call so a
	// spec can model a failing lookup that succeeds on retry.
	sessionTTYLookupFn    func(sessionID string, call int) (string, SessionTTYState)
	sessionTTYLookupCalls map[string]int
	// sessionTTYLookupMu guards the per-call counter; concurrent delivery
	// attempts can look up two sessions at once.
	sessionTTYLookupMu sync.Mutex
	// sessionPanes scripts the wrapper's session→pane resolver.
	sessionPanes map[string]SessionPaneResult
	entries      map[string]SessionEntry
	panes        map[int]Pane
	listErr      error
	composer     map[int]ComposerState
	// composerLine is the text the composer holds when it is busy.
	composerLine map[int]string
	// composerRows, when set for a pane, are the composer rows ObserveComposer
	// returns instead of the single composerLine row (continuation-row layouts).
	composerRows map[int][]string
	// swallowEnter models the TUI dropping the `\r`: the composer keeps the
	// typed line instead of submitting it.
	swallowEnter bool
	// notLive models a composer line that is not drawn at the bottom of the pane
	// — an echoed copy of the carrier's own line further up the transcript.
	notLive bool
	// onEnter, when set, runs after an Enter is sent, so a spec can model the
	// transcript catching up with the submission.
	onEnter func()
	// confirmOnNextObserve models a transcript that catches up after the settle:
	// the observation taken before the NEXT Enter is what sees it.
	confirmOnNextObserve bool
	// confirm func, when set, runs on that observation.
	confirm func()
	// flipAfterSends, when > 0, changes the composer right after that many sends,
	// modelling a pane that changes between the carrier's typed line and the
	// Enter that relies on it.
	flipAfterSends int
	flipState      ComposerState
	flipLine       string
	// drawPolls, when > 0, models a line the TUI draws in stages: the first
	// drawPolls observations after a non-Enter send see only the first half of
	// the typed text; the observation after that sees the whole line.
	drawPolls int
	drawLeft  int
	drawnFull map[int]string
	// flipAfterObs, when > 0, changes the composer right AFTER that many reads,
	// modelling a pane that changes between the guard's read and the typed line.
	// The typed text then lands on whatever the pane holds: appended to a human's
	// draft, or swallowed by a dialog.
	flipAfterObs int
	sends        int
	observations int
	// events records the interleaving of reads and keystrokes, so a spec can
	// assert every keystroke is preceded by its own read.
	events []string
	sent   []sentText
	// sendErr, when set, makes every SendText fail.
	sendErr error
	// enterErrs is how many Enter sends fail before succeeding — a TUI that
	// dropped the carriage return.
	enterErrs int
	// appendOnSend, when set, appends a non-Enter send to the composer's current
	// text instead of replacing it — modelling a carrier that types the missing
	// remainder of a draft the TUI drew short.
	appendOnSend bool
}

type sentText struct {
	pane int
	text string
}

func (f *fakePaneWriter) Activate(_ context.Context, _ string) error { return nil }

func (f *fakePaneWriter) SendText(_ context.Context, pane int, text string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	if text == "\r" && f.enterErrs > 0 {
		f.enterErrs--
		return errors.New("enter send failed")
	}
	if f.composerLine == nil {
		f.composerLine = map[int]string{}
	}
	f.sent = append(f.sent, sentText{pane: pane, text: text})
	f.events = append(f.events, "send")
	f.sends++
	// The real TUI draws the typed text into the composer, so a non-Enter send
	// turns an empty composer busy; Enter submits and clears it — unless the TUI
	// swallowed the Enter, which is the defect this file pins.
	if text == "\r" {
		if f.onEnter != nil {
			f.onEnter()
		}
		if f.swallowEnter {
			f.applyFlip()
			return nil
		}
		f.composer[pane] = ComposerEmpty
		f.composerLine[pane] = ""
		f.applyFlip()
		return nil
	}
	if f.flipAfterObs > 0 && f.observations >= f.flipAfterObs {
		// The pane changed after the guard's read: a dialog takes the keys, a
		// human's draft gets the text appended. Neither is the carrier's line.
		if f.composer[pane] == ComposerBusy {
			f.composerLine[pane] += text
		}
		return nil
	}
	if f.appendOnSend && f.composer[pane] == ComposerBusy {
		f.composerLine[pane] += text
		f.applyFlip()
		return nil
	}
	f.composer[pane] = ComposerBusy
	f.composerLine[pane] = text
	if f.drawPolls > 0 {
		if f.drawnFull == nil {
			f.drawnFull = map[int]string{}
		}
		f.drawnFull[pane] = text
		f.drawLeft = f.drawPolls
		f.composerLine[pane] = text[:len(text)/2]
	}
	f.applyFlip()
	return nil
}

// applyFlip changes the composer once the configured number of sends has gone
// out, so the next read sees a pane the carrier did not type into.
func (f *fakePaneWriter) applyFlip() {
	if f.flipAfterSends == 0 || f.sends != f.flipAfterSends {
		return
	}
	f.composer[7] = f.flipState
	f.composerLine[7] = f.flipLine
}

func (f *fakePaneWriter) ComposerState(_ context.Context, pane int) ComposerState {
	return f.ObserveComposer(context.Background(), pane).State
}

func (f *fakePaneWriter) ObserveComposer(_ context.Context, pane int) ComposerObservation {
	f.observations++
	f.events = append(f.events, "obs")
	if f.confirmOnNextObserve && f.confirm != nil {
		f.confirmOnNextObserve = false
		f.confirm()
	}
	if f.drawLeft > 0 {
		f.drawLeft--
		if f.drawLeft == 0 {
			f.composerLine[pane] = f.drawnFull[pane]
		}
	}
	obs := ComposerObservation{State: f.composer[pane], Live: !f.notLive}
	if obs.State == ComposerBusy {
		obs.Line = f.composerLine[pane]
		if rows, ok := f.composerRows[pane]; ok {
			obs.Rows = rows
		} else {
			obs.Rows = []string{f.composerLine[pane]}
		}
	}
	if f.flipAfterObs > 0 && f.observations == f.flipAfterObs {
		f.composer[pane] = f.flipState
		f.composerLine[pane] = f.flipLine
	}
	return obs
}

func (f *fakePaneWriter) Text(_ context.Context, _ int) (string, bool) { return "", false }

func (f *fakePaneWriter) PaneTTY(_ context.Context, pane int) string {
	paneInfo, ok := f.panes[pane]
	if !ok {
		return ""
	}
	return paneInfo.TTYName
}

func (f *fakePaneWriter) ListPanes(_ context.Context) (map[int]Pane, error) {
	return f.panes, f.listErr
}

func (f *fakePaneWriter) SessionTTY(_ context.Context, sessionID string) string {
	return f.sessionTTY[sessionID]
}

// sessionTTYStates scripts SessionTTYLookup's state per session. An absent
// entry derives the state from sessionTTY: a tty is found, empty is no
// terminal.
func (f *fakePaneWriter) SessionTTYLookup(
	_ context.Context,
	sessionID string,
) (string, SessionTTYState) {
	if f.sessionTTYLookupFn != nil {
		f.sessionTTYLookupMu.Lock()
		if f.sessionTTYLookupCalls == nil {
			f.sessionTTYLookupCalls = map[string]int{}
		}
		f.sessionTTYLookupCalls[sessionID]++
		call := f.sessionTTYLookupCalls[sessionID]
		f.sessionTTYLookupMu.Unlock()
		return f.sessionTTYLookupFn(sessionID, call)
	}
	tty := f.sessionTTY[sessionID]
	if state, ok := f.sessionTTYStates[sessionID]; ok {
		return tty, state
	}
	if tty == "" {
		return "", SessionTTYNoTerminal
	}
	return tty, SessionTTYFound
}

// ttyLookupCalls reads the per-session call counter under the same lock the
// lookup increments it with, so a spec polling it while the background retry
// loop runs is race-free.
func (f *fakePaneWriter) ttyLookupCalls(sessionID string) int {
	f.sessionTTYLookupMu.Lock()
	defer f.sessionTTYLookupMu.Unlock()
	return f.sessionTTYLookupCalls[sessionID]
}

func (f *fakePaneWriter) SessionPane(_ context.Context, sessionID string) SessionPaneResult {
	return f.sessionPanes[sessionID]
}

func (f *fakePaneWriter) SessionEntry(_ context.Context, sessionID string) (SessionEntry, bool) {
	entry, ok := f.entries[sessionID]
	return entry, ok
}

// fakeTranscriptReader is a scripted TranscriptReader.
//
// ⚠️ `holds` is consulted only when a byte mark (`since`) is supplied, and
// `holdsAny` regardless. The carrier's submit proof always passes the mark it
// took at typing time; its pre-type duplicate guard passes nil. Keeping the two
// apart is what lets one fake model "nothing delivered yet" before typing and
// "delivered" after it, without a real transcript.
type fakeTranscriptReader struct {
	offsets    map[string]int64
	holds      map[string]bool
	holdsAny   map[string]bool
	turnEnded  map[string]bool
	atPrompt   map[string]bool
	modifiedAt map[string]time.Time
	boundaries map[string]int
	holdCalls  []string
	pathBySess map[string]string

	// pathCalls and pathsCalls count the two path-resolution surfaces, so a
	// spec can prove the gate resolves ONE Paths() snapshot and no Path() call.
	pathCalls  int
	pathsCalls int

	// lastAssistantText and pendingToolCall script the two reads the manager
	// gate computation needs. A session absent from either map answers
	// ("", false), which is the fail-closed direction the real reader takes.
	lastAssistantText map[string]string
	pendingToolCall   map[string]string
	// pendingToolInput scripts the pending call's name and input, keyed by
	// session, for the ack-class park card's prompt text.
	pendingToolInput map[string]PendingToolInput
	// pollAnswered scripts the pointer-poll read: a session absent from the map
	// has no poll ANSWERED result in its transcript.
	pollAnswered map[string]bool
	// markSessionID scripts the newest session in the continuation chain: a
	// session absent from the map is its own newest session.
	markSessionID map[string]string
	// commandTurnCompleted scripts CommandTurnCompleted: session id → command →
	// whether the command's own turn is proven to have finished.
	commandTurnCompleted map[string]map[string]bool
	// unfinishedCommand scripts UnfinishedCommand: session id → the command
	// name whose turn is still unfinished.
	unfinishedCommand map[string]string
}

// PollAnswered reports the scripted pointer-poll read, or false for a session
// absent from the map — the fail-closed direction the real reader takes.
func (f *fakeTranscriptReader) PollAnswered(sessionID string, _ string, _ time.Time) bool {
	return f.pollAnswered[sessionID]
}

// OffsetAcrossContinuation scripts the newest transcript's mark: the session id
// is markSessionID[sessionID] when set (a continued session), else the asker.
func (f *fakeTranscriptReader) OffsetAcrossContinuation(
	sessionID string,
) (transcriptProofMark, bool) {
	offset, ok := f.offsets[sessionID]
	if !ok {
		return transcriptProofMark{}, false
	}
	markSession := sessionID
	if s := f.markSessionID[sessionID]; s != "" {
		markSession = s
	}
	return transcriptProofMark{SessionID: markSession, Offset: offset, HasOffset: true}, true
}

func (f *fakeTranscriptReader) HoldsLineAcrossContinuation(
	sessionID string,
	line string,
	since *int64,
	_ string,
	_ time.Time,
) bool {
	return f.HoldsLine(sessionID, line, since)
}

func (f *fakeTranscriptReader) PollAnsweredAcrossContinuation(
	sessionID string,
	itemID string,
	since time.Time,
) bool {
	return f.PollAnswered(sessionID, itemID, since)
}

func (f *fakeTranscriptReader) Path(sessionID string) string {
	f.pathCalls++
	return f.pathBySess[sessionID]
}

func (f *fakeTranscriptReader) Paths() map[string]string {
	f.pathsCalls++
	out := make(map[string]string, len(f.pathBySess))
	for sessionID, path := range f.pathBySess {
		out[sessionID] = path
	}
	return out
}

func (f *fakeTranscriptReader) Offset(sessionID string) (int64, bool) {
	offset, ok := f.offsets[sessionID]
	return offset, ok
}

func (f *fakeTranscriptReader) HoldsLine(sessionID string, line string, since *int64) bool {
	f.holdCalls = append(f.holdCalls, line)
	if f.holdsAny[sessionID] {
		return true
	}
	return f.holds[sessionID] && since != nil
}

func (f *fakeTranscriptReader) TurnEnded(sessionID string) bool { return f.turnEnded[sessionID] }

func (f *fakeTranscriptReader) AtPrompt(sessionID string) bool { return f.atPrompt[sessionID] }

func (f *fakeTranscriptReader) CommandTurnCompleted(
	sessionID string,
	command string,
	_ *int64,
) bool {
	return f.commandTurnCompleted[sessionID][command]
}

func (f *fakeTranscriptReader) UnfinishedCommand(
	sessionID string,
	_ []string,
) (string, bool) {
	return f.unfinishedCommand[sessionID], f.unfinishedCommand[sessionID] != ""
}

func (f *fakeTranscriptReader) ModifiedAt(sessionID string) (time.Time, bool) {
	modified, ok := f.modifiedAt[sessionID]
	return modified, ok
}

func (f *fakeTranscriptReader) CompactionBoundaries(sessionID string) (int, bool) {
	boundaries, ok := f.boundaries[sessionID]
	return boundaries, ok
}

func (f *fakeTranscriptReader) LastAssistantText(sessionID string) (string, bool) {
	text, ok := f.lastAssistantText[sessionID]
	return text, ok
}

func (f *fakeTranscriptReader) PendingToolCall(sessionID string) (string, bool) {
	name, ok := f.pendingToolCall[sessionID]
	return name, ok
}

func (f *fakeTranscriptReader) PendingToolInput(path string) (PendingToolInput, bool) {
	for id, sessionPath := range f.pathBySess {
		if sessionPath == path {
			input, ok := f.pendingToolInput[id]
			return input, ok
		}
	}
	return PendingToolInput{}, false
}

// GateEvidence answers from the same scripted maps as the sessionID methods,
// reverse-resolving the path the caller got from Paths(). The two tails are read
// from the path exactly as the real reader reads them, so a spec that writes a
// temp transcript keeps the same behaviour it had when gateState called
// transcriptTails. A path matching no session yields the zero value — the
// fail-closed direction the real reader takes for an empty path.
func (f *fakeTranscriptReader) GateEvidence(path string) TranscriptGateEvidence {
	var evidence TranscriptGateEvidence
	sessionID := ""
	for id, sessionPath := range f.pathBySess {
		if sessionPath == path {
			sessionID = id
			break
		}
	}
	if sessionID == "" {
		return evidence
	}
	evidence.LastAssistantText, evidence.AssistantTextKnown = f.LastAssistantText(sessionID)
	evidence.PendingToolCall, evidence.PendingToolKnown = f.PendingToolCall(sessionID)
	evidence.ModifiedAt, evidence.ModifiedAtKnown = f.ModifiedAt(sessionID)
	evidence.CloserTail, _ = readTranscriptWindow(path, nil)
	wideTail, _ := readRecentTail(path, managerStuckPermChannelWindow)
	evidence.ChannelFacts, _ = managerScanChannelAborts(
		managerChannelAbortFacts{},
		wideTail,
		managerStuckPermChannelWindow,
	)
	return evidence
}

var _ = Describe("pane carrier", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		storeID   = "abcdef0123456789"
		tty       = "/dev/ttys004"
	)

	var (
		ctx        context.Context
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		delivery   *PaneDelivery
	)

	BeforeEach(func() {
		ctx = context.Background()
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: tty},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{
				7: {PaneID: 7, TTYName: tty},
			},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{sessionID: 100},
			holds:     map[string]bool{sessionID: true},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
		}
		delivery = &PaneDelivery{SessionID: sessionID, Pane: 7, StoreItemID: storeID}
	})

	// WezTerm's first pane has id 0 — the Fleet Manager's tab, on this Mac. A
	// zero id is a real pane, not "not found": measured 2026-12-07, two answers
	// to session 1e9dfc74 in pane 0 settled failed with the reason
	// "resolved pane 0 for session 1e9dfc74" — the resolver's own success text.
	Describe("a session whose pane has id 0", func() {
		BeforeEach(func() {
			writer.panes = map[int]Pane{0: {PaneID: 0, TTYName: tty}}
			writer.composer = map[int]ComposerState{0: ComposerEmpty}
			// Pane 0 on the delivery means "no recorded pane": resolve from the tty.
			delivery.Pane = 0
		})

		It("resolves pane 0 as the delivery target", func() {
			verdict, pane, reason := carrier.Locate(ctx, delivery)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(pane).To(Equal(0))
			Expect(reason).To(Equal("resolved pane 0 for session 11111111"))
		})

		It("types the answer into pane 0 and reports delivered", func() {
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent).To(HaveLen(2))
			Expect(writer.sent[0].pane).To(Equal(0))
		})

		It("still refuses when no pane carries the session's tty", func() {
			writer.panes = map[int]Pane{0: {PaneID: 0, TTYName: "/dev/ttys999"}}
			verdict, _, reason := carrier.Locate(ctx, delivery)
			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(reason).To(HavePrefix("no pane on " + tty))
		})
	})

	// Under dtach the claude process tty is the dtach pty while the pane tty is
	// the dtach attach client's tty, so the tty-equality join cannot match. The
	// wrapper's own session→pane resolver knows the attach client.
	Describe("a dtach-held session", func() {
		const (
			claudeTTY = "/dev/ttys040"
			paneTTY   = "/dev/ttys029"
		)
		BeforeEach(func() {
			writer.sessionTTY = map[string]string{sessionID: claudeTTY}
			writer.panes = map[int]Pane{
				5: {PaneID: 5, TTYName: paneTTY},
			}
			writer.composer = map[int]ComposerState{17: ComposerEmpty}
		})

		It(
			"resolves through the wrapper session pane when the claude tty differs from the pane tty",
			func() {
				writer.sessionPanes = map[string]SessionPaneResult{
					sessionID: {PaneID: 17, Found: true},
				}
				verdict, pane, reason := carrier.Locate(ctx, delivery)
				Expect(verdict).To(Equal(DeliveryOK))
				Expect(pane).To(Equal(17))
				Expect(reason).To(ContainSubstring("via the wrapper session pane"))
				Expect(delivery.Pane).To(Equal(17))
			},
		)

		It("refuses on the claude tty when the wrapper resolves no pane", func() {
			writer.sessionPanes = map[string]SessionPaneResult{
				sessionID: {Found: false, Reason: `no-pane: session "x" has no pane`},
			}
			verdict, pane, reason := carrier.Locate(ctx, delivery)
			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(pane).To(Equal(0))
			Expect(reason).To(HavePrefix("no pane on " + claudeTTY))
		})
	})

	// An `owner:` ref carries any producer id; a cron label or a short prefix is
	// not a session and must be refused AS such — never as a dead session.
	Describe("a delivery target that is not a session id", func() {
		DescribeTable("refuses naming the malformed target",
			func(target string) {
				delivery.SessionID = target
				verdict, _, reason := carrier.Locate(ctx, delivery)
				Expect(verdict).To(Equal(DeliveryRefuse))
				Expect(reason).To(ContainSubstring("is not a session id"))
				Expect(reason).To(ContainSubstring(target))
				Expect(reason).NotTo(ContainSubstring("no live process with a tty"))
			},
			Entry("a cron producer label", "keeper-census"),
			Entry("a short session prefix", "aaf410bf"),
		)

		It("still resolves a real session id to its pane", func() {
			verdict, pane, _ := carrier.Locate(ctx, delivery)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(pane).To(Equal(7))
		})
	})

	It("types the prefixed answer, submits it, and reports delivered", func() {
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("submitted"))
		Expect(writer.sent).To(HaveLen(2))
		Expect(writer.sent[0].text).To(Equal(
			"Operator answer, via attention board: allow [" + storeID + "]"))
		Expect(writer.sent[1].text).To(Equal("\r"))
		Expect(delivery.PendingLine).To(BeEmpty())
	})

	It("types a manager answer in the manager's voice, with no operator envelope", func() {
		delivery.Answerer = ManagerAnswerer
		verdict, _ := carrier.TypeIntoPane(
			ctx,
			delivery,
			"Manager answer, via supervisor: Approve",
			false,
		)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sent).To(HaveLen(2))
		Expect(writer.sent[0].text).To(Equal(
			"Manager answer, via supervisor: Approve [" + storeID + "]"))
		Expect(writer.sent[0].text).NotTo(ContainSubstring("Operator answer"))
	})

	It("prefixes a bare manager label exactly once", func() {
		delivery.Answerer = ManagerAnswerer
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "Approve", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sent[0].text).To(Equal(
			"Manager answer, via supervisor: Approve [" + storeID + "]"))
	})

	It("types an explicit operator answer exactly as before", func() {
		delivery.Answerer = OperatorAnswerer
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sent[0].text).To(Equal(
			"Operator answer, via attention board: allow [" + storeID + "]"))
	})

	It("carries the answer's own answered_at so a re-delivery is distinguishable", func() {
		delivery.AnswerStamp = "2026-11-19T16:19:12Z"
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "run it", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sent[0].text).To(Equal(
			"Operator answer, via attention board: run it ["+storeID+
				" @ 2026-11-19T16:19:12Z]"),
			"the stamp belongs to the answer, so two arrivals of one answer render identically")
	})

	It("refuses to type into a busy composer holding text it did not write", func() {
		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "half-typed operator draft"
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("did not type"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("refuses to type into an unreadable composer", func() {
		writer.composer[7] = ComposerUnknown
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(writer.sent).To(BeEmpty())
	})

	It("does not re-type a line the transcript already carries", func() {
		delivery.PendingLine = "Operator answer, via attention board: allow [" + storeID + "]"
		delivery.PendingAt = 50
		delivery.HasPendingAt = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("does not re-type a line the transcript holds with no pending marker", func() {
		transcript.holdsAny[sessionID] = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("keeps the pending marker when the submit is never proven", func() {
		transcript.holds[sessionID] = false
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("delivery uncertain"))
		Expect(delivery.PendingLine).NotTo(BeEmpty())
	})

	It("re-resolves the pane from the session tty when the recorded pane is stale", func() {
		writer.panes = map[int]Pane{9: {PaneID: 9, TTYName: tty}}
		writer.composer[9] = ComposerEmpty
		delivery.Pane = 7
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(delivery.Pane).To(Equal(9))
	})

	It("reports no-pane for a live sdk-cli session with no tty", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: os.Getpid(), Entrypoint: "sdk-cli",
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryNoPane))
		Expect(reason).To(ContainSubstring("pane-less"))
		Expect(writer.sent).To(BeEmpty())
	})

	// ⚠️ The reaped case. `processAlive` used to gate the whole no-pane route, so a
	// headless worker whose process had exited fell through to DeliveryRefuse and
	// its answered card settled `failed` — the headless arm that knows how to
	// resume an exited session was never reached. Measured on a real reap
	// 2026-11-16: session 46e673cf, item 76901296…, `verdict=failed reason="… has
	// no live process with a tty"` with no `action=headless` line.
	It("reports no-pane for a REAPED sdk-cli session, so the headless arm resumes it", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			// Beyond the platform's pid range, so processAlive is reliably false.
			SessionID: sessionID, PID: 999999, Entrypoint: "sdk-cli",
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryNoPane),
			"a reaped headless worker is still a headless worker")
		Expect(reason).To(ContainSubstring("resumable"))
		Expect(writer.sent).To(BeEmpty())
	})

	// The boundary the fix must NOT widen: a dead non-headless session stays a
	// refusal, because there is no resume path that would carry it.
	It("still refuses a reaped session that is not headless", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: 999999, Entrypoint: "cli",
		}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(writer.sent).To(BeEmpty())
	})

	// The turn-end split: a dead session whose transcript proves it finished its
	// turn is refused with a reason that says so, because "no live process with a
	// tty" reads as a crash and sends the operator looking for a fault that is not
	// there. Ported from `test_attention_watcher_turn_ended.py` case (b).
	It("names the turn-end when a reaped session ended its turn before exiting", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: 999999, Entrypoint: "cli",
		}
		transcript.turnEnded[sessionID] = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("ended its turn and its process exited"))
		Expect(reason).To(ContainSubstring("answer not delivered"))
		Expect(reason).NotTo(ContainSubstring("has no live process with a tty"))
		Expect(writer.sent).To(BeEmpty())
	})

	// The discriminating half: the turn-end reason is NOT the default. A session
	// that died mid-turn keeps the plain death refusal — that is the failure the
	// card exists for. An implementation that always said "ended its turn" would
	// pass the spec above and fail this one.
	It("keeps the plain death refusal when a reaped session died mid-turn", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: 999999, Entrypoint: "cli",
		}
		transcript.turnEnded[sessionID] = false
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("has no live process with a tty"))
		Expect(reason).NotTo(ContainSubstring("ended its turn"))
		Expect(writer.sent).To(BeEmpty())
	})

	// ⚠️ The turn-ended permission arm. A permission gate holds its turn open, so
	// a turn-end after it proves the gate closed inside the turn — there is
	// nothing left to answer, and carding it said a live session was dead. The
	// question arm above keeps an honest refusal: its answer really was not
	// delivered. This is the arm the Python watcher had and the Go port dropped.
	It("resolves a permission gate whose session is dead and its turn ended", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: 999999, Entrypoint: "cli",
		}
		transcript.turnEnded[sessionID] = true
		delivery.AnswerMechanism = PermissionAnswerMechanism
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryResolved))
		Expect(reason).To(ContainSubstring("permission gate closed inside the turn"))
		Expect(writer.sent).To(BeEmpty())
	})

	// ⚠️ The record is deleted on exit, so a normally-exited session reaches the
	// verdict with ok=false. The turn-end check must still fire, or the false
	// "has no live process with a tty" card returns for exactly the population
	// this fix serves.
	It("resolves a dead turn-ended permission gate whose registry record is gone", func() {
		delete(writer.sessionTTY, sessionID)
		delete(writer.entries, sessionID)
		transcript.turnEnded[sessionID] = true
		delivery.AnswerMechanism = PermissionAnswerMechanism
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryResolved))
		Expect(reason).To(ContainSubstring("permission gate closed inside the turn"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("keeps the plain refusal for a dead mid-turn permission gate", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: 999999, Entrypoint: "cli",
		}
		delivery.AnswerMechanism = PermissionAnswerMechanism
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("has no live process with a tty"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("keeps the refusal for a live non-headless session with no tty", func() {
		delete(writer.sessionTTY, sessionID)
		writer.entries[sessionID] = SessionEntry{
			SessionID: sessionID, PID: os.Getpid(), Entrypoint: "cli",
		}
		transcript.turnEnded[sessionID] = true
		delivery.AnswerMechanism = PermissionAnswerMechanism
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("has no live process with a tty"))
		Expect(writer.sent).To(BeEmpty())
	})

	It("retries when the pane list could not be read", func() {
		writer.panes = map[int]Pane{}
		writer.listErr = errors.New("wezterm down")
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(writer.sent).To(BeEmpty())
	})

	It("sends a bare command without the prefix or store id", func() {
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "/vault-cli:prepare-compact", true)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.sent[0].text).To(Equal("/vault-cli:prepare-compact"))
	})

	It("keeps the marker when send-text fails, because nothing is proven", func() {
		writer.sendErr = errors.New("pane gone")
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("delivery uncertain"))
		Expect(delivery.PendingLine).NotTo(BeEmpty(),
			"a subprocess error does not prove nothing reached WezTerm")
	})

	// ⚠️ SC7/SC2 — the swallowed Enter. The TUI drops the `\r`, so the answer is
	// typed and never submitted. Before this change the carrier returned a plain
	// `retry` saying "still unsubmitted", left the text in the composer, and had
	// no way to tell its own leftover from a human's draft.
	Describe("a typed-but-unsubmitted answer", func() {
		BeforeEach(func() {
			writer.swallowEnter = true
			transcript.holds[sessionID] = false
		})

		It("reports the delivery uncertain and leaves the text exactly as it is", func() {
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(reason).NotTo(ContainSubstring("still unsubmitted"),
				"the zero the live window counts must not be emptied by a rename alone — "+
					"the reason says what the carrier knows, and the specs pin the string")
			Expect(delivery.PendingLine).NotTo(BeEmpty(),
				"the marker stays so the next pass recognises its own line")
			Expect(writer.composer[7]).To(Equal(ComposerBusy),
				"the text is preserved, never erased")
			Expect(writer.composerLine[7]).To(Equal(
				"Operator answer, via attention board: allow ["+storeID+"]"),
				"the composer holds the carrier's line byte-for-byte")
		})

		// a bare wake line names an item id but is not
		// an answer — the answer guard must not refuse its Enter.
		It("types a bare wake line even when the answer guard refuses its card", func() {
			writer.swallowEnter = false
			carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: false})
			wake := &PaneDelivery{SessionID: sessionID, Pane: 7, StoreItemID: storeID}
			verdict, reason := carrier.TypeIntoPane(ctx, wake, "wake line", true)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
		})

		// The pane submit path waits the bounded window after an Enter already
		// sent for this line before pressing Enter again.
		It("waits inside the window after an Enter was already sent for this line", func() {
			writer.swallowEnter = false
			t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
			carrier.now = func() time.Time { return t0 }
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			delivery.PendingEnterSent = true
			delivery.PendingEnterCount = 1
			delivery.PendingEnterAt = t0
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(
				reason,
			).To(ContainSubstring("Enter was already sent — waiting for the transcript"))
			Expect(writer.sent).To(BeEmpty())
		})

		// The pane route recognises a draft drawn on the continuation row below an
		// empty prompt row, the same layout the dtach route handles.
		It("submits a pane draft on the continuation row below an empty prompt row", func() {
			writer.swallowEnter = false
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.composerRows = map[int][]string{7: {"", line}}
			writer.onEnter = func() { transcript.holds[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent).To(HaveLen(1), "one Enter, never the text again")
			Expect(writer.sent[0].text).To(Equal("\r"))
		})

		// The pane route applies the answer guard to a non-bare delivery too: a
		// card whose answer no longer waits gets no Enter.
		It("sends no Enter when the pane answer no longer waits for delivery", func() {
			writer.swallowEnter = false
			carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: false})
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
			Expect(writer.sent).To(HaveLen(1), "the typed line only; no Enter")
			Expect(writer.sent[0].text).NotTo(Equal("\r"))
		})

		// A stranded pre-change answer (typed record names the card, AnswerID
		// empty) is tied by its answered-at stamp on the pane route too.
		It("submits a stranded pre-change answer tied by its answered-at stamp", func() {
			writer.swallowEnter = false
			oldLine := "Operator answer, via attention board: allow [" + storeID +
				" @ 2026-12-28T21:00:00Z]"
			carrier.rememberTyped(ctx, 7, typedLine{
				sessionID: sessionID, line: oldLine, at: 50, hasAt: true,
				storeItemID: storeID, answerID: "",
			})
			carrier.SetAnswerGuard(&fakeAnswerGuard{waiting: true, requireTie: true})
			delivery.AnswerID = AnswerID("answer-1")
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = oldLine
			writer.composerRows = map[int][]string{7: {"", oldLine}}
			writer.onEnter = func() { transcript.holdsAny[sessionID] = true }
			verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(writer.sent[0].text).To(Equal("\r"), "the stranded line is submitted first")
		})

		// A failed Enter record fails closed: the line is typed, but no Enter is sent.
		It("sends no Enter when the Enter record cannot be written", func() {
			writer.swallowEnter = false
			carrier.intents = &fakeSubmitIntents{enterErr: errors.New("store unavailable")}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(
				reason,
			).To(ContainSubstring("submit intent could not be recorded — no Enter sent"))
			Expect(writer.sent).To(HaveLen(1), "only the typed line; no Enter")
			Expect(writer.sent[0].text).NotTo(Equal("\r"))
		})

		It("sends no keystroke after the last Enter", func() {
			carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(writer.sent).To(HaveLen(1 + carrier.submitAttempts))
			Expect(writer.sent[len(writer.sent)-1].text).To(Equal("\r"))
		})

		// the fixed limit of Enters is enforced inside
		// the submit loop, not only before it.
		It("stops the Enter loop at the fixed limit of Enters inside one submit", func() {
			carrier.submitAttempts = 3
			t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
			carrier.now = func() time.Time { return t0 }
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			delivery.PendingEnterSent = true
			delivery.PendingEnterCount = maxStrandedEnters - 1
			delivery.PendingEnterAt = t0.Add(-time.Hour)
			writer.swallowEnter = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			transcript.holds[sessionID] = false
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("waiting for the transcript"))
			Expect(reason).To(ContainSubstring(strconv.Itoa(maxStrandedEnters) + " Enters"))
			Expect(writer.sent).To(HaveLen(1), "only the last allowed Enter is sent")
		})

		It("recognises its own leftover and submits it without retyping", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.swallowEnter = false
			writer.onEnter = func() { transcript.holds[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent).To(HaveLen(1), "one Enter — never the text again")
			Expect(writer.sent[0].text).To(Equal("\r"))
			Expect(delivery.PendingLine).To(BeEmpty())
		})

		It(
			"does not retype when the composer is empty and the transcript has not confirmed",
			func() {
				line := "Operator answer, via attention board: allow [" + storeID + "]"
				delivery.PendingLine = line
				delivery.PendingAt = 50
				delivery.HasPendingAt = true
				// The Enter may have been accepted and the transcript simply not
				// flushed yet. Retyping here is the second-submission defect.
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("delivery uncertain"))
				Expect(writer.sent).To(BeEmpty(), "no second copy")
				Expect(delivery.PendingLine).NotTo(BeEmpty())
			},
		)

		It(
			"keeps the pane-route answer retryable when no Enter was sent and the line left the composer",
			func() {
				line := "Operator answer, via attention board: allow [" + storeID + "]"
				delivery.PendingLine = line
				delivery.PendingAt = 50
				delivery.HasPendingAt = true
				delivery.PendingEnterProven = true
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("no Enter sent"))
				Expect(isUncertainDelivery(reason)).To(BeFalse())
				Expect(delivery.PendingLine).To(BeEmpty())
				Expect(delivery.PriorAttempt).To(BeTrue(),
					"the next attempt searches the whole transcript before retyping")
				Expect(writer.sent).To(BeEmpty())
			},
		)

		It("does not prove non-delivery when the Enter guard refuses on a later attempt", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			// The first Enter is swallowed and the pane then shows other text:
			// attempt 2's guard refuses, but an Enter was already sent.
			writer.swallowEnter = true
			writer.flipAfterSends = 1
			writer.flipState = ComposerBusy
			writer.flipLine = "other text"
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).NotTo(ContainSubstring("no Enter sent"),
				"an Enter was already sent — never a safe-non-delivery marker")
			Expect(isUncertainDelivery(reason)).To(BeTrue())
			Expect(delivery.PendingEnterProven).To(BeFalse())
			Expect(delivery.PendingLine).NotTo(BeEmpty())
		})

		It("does not prove non-delivery when an earlier submit call already sent an Enter", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			delivery.PendingEnterSent = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = "other text"
			verdict, reason := carrier.submit(ctx, delivery, 7, line, false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).NotTo(ContainSubstring("no Enter sent"))
			Expect(isUncertainDelivery(reason)).To(BeTrue())
			Expect(delivery.PendingEnterProven).To(BeFalse())
		})

		It(
			"does not prove non-delivery when the composer holds a short prefix of the line",
			func() {
				line := "Operator answer, via attention board: allow [" + storeID + "]"
				delivery.PendingLine = line
				delivery.PendingAt = 50
				delivery.HasPendingAt = true
				// A short draft is the line still drawing: clearing and retyping it
				// would duplicate the text.
				writer.composer[7] = ComposerBusy
				writer.composerLine[7] = line[:len(line)/2]
				verdict, reason := carrier.submit(ctx, delivery, 7, line, false)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("no Enter sent"))
				Expect(delivery.PendingEnterProven).To(BeFalse())
			},
		)

		It("stays uncertain when the composer is unreadable at the Enter guard", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			// The composer cannot be read at the Enter guard: no proof the line
			// is not in the pane, so PendingEnterProven must stay false.
			writer.composer[7] = ComposerUnknown
			verdict, reason := carrier.submit(ctx, delivery, 7, line, false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("no Enter sent"))
			Expect(delivery.PendingEnterProven).To(BeFalse())
		})

		It("retries the Enter when the first Enter send fails", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.enterErrs = 1
			writer.onEnter = func() { transcript.holds[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent).To(HaveLen(1), "only the successful Enter is recorded")
			Expect(writer.sent[0].text).To(Equal("\r"))
		})

		It("refuses Enter when the composer holds our line plus one edge space", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line + " "
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("did not type"),
				"an edge-space edit is a human's, not ours")
			Expect(writer.sent).To(BeEmpty())
		})

		It("does not Enter into an echo of its own line that is not the live composer", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			delivery.PendingLine = line
			delivery.PendingAt = 50
			delivery.HasPendingAt = true
			// The line is drawn, but 10–39 rows up the transcript: the live input
			// is not drawn at the bottom, so Enter would land on whatever is.
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.notLive = true
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("not drawn at the bottom"))
			Expect(writer.sent).To(BeEmpty())
		})

		// ⚠️ The live defect measured 2026-12-04 on build `03f7aabf`: attempt 1
		// typed the answer and its Enter was swallowed; attempt 2 recognised its
		// own text and REFUSED, so the answer sat in the composer forever while the
		// card retried. Recognising its own line must lead to a submit.
		It("submits its own stranded line on the next attempt instead of refusing", func() {
			writer.swallowEnter = true
			transcript.holds[sessionID] = false
			t0 := time.Date(2026, 12, 28, 22, 0, 0, 0, time.UTC)
			now := t0
			carrier.now = func() time.Time { return now }
			verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(writer.composer[7]).To(Equal(ComposerBusy))
			sentBefore := len(writer.sent)

			// The Enter now lands; the composer still holds OUR line. Past the
			// bounded wait after the swallowed Enter.
			now = t0.Add(10 * time.Second)
			writer.swallowEnter = false
			writer.onEnter = func() { transcript.holds[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent[sentBefore:]).To(HaveLen(1), "one Enter, no retype")
			Expect(writer.sent[len(writer.sent)-1].text).To(Equal("\r"))
			Expect(delivery.PendingLine).To(BeEmpty())
		})

		// ⚠️ The marker is in-process: a controller restart (three releases on
		// 2026-12-04) loses it. The rendered line carries the card's own item id,
		// so a match still proves the line is ours.
		It("submits its own line after a restart lost the pending marker", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.onEnter = func() { transcript.holdsAny[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(writer.sent).To(HaveLen(1), "one Enter, never the text again")
		})

		It("never presses Enter on a shorter draft that shares the tail", func() {
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = "allow [" + storeID + "]"
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("did not type"))
			Expect(writer.sent).To(BeEmpty())
		})

		// ⚠️ A BUSY session queues the answer instead of taking it as a turn: the
		// transcript gains only a queue-operation enqueue, and the composer is
		// redrawn with the queued-messages hint, which reads as empty. Before the
		// enqueue counted as proof this ended "changed before Enter 2 … delivery
		// uncertain" and the retry typed the answer a second time (2026-12-05).
		It("reports a line queued into a busy session as delivered, without retyping", func() {
			root := GinkgoT().TempDir()
			path := writeTranscript(
				root,
				sessionID,
				`{"type":"user","message":{"content":"earlier"}}`+"\n",
			)
			carrier.transcripts = NewTranscriptReader(root)
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			writer.onEnter = func() {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				Expect(err).NotTo(HaveOccurred())
				_, err = f.WriteString(
					`{"type":"queue-operation","operation":"enqueue","content":"` + line + `"}` + "\n",
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.Close()).To(Succeed())
			}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(reason).NotTo(ContainSubstring("changed before Enter 2"))
			Expect(writer.sent).To(HaveLen(2), "the typed line and ONE Enter — never a second copy")
			Expect(writer.sent[0].text).To(Equal(line))
			Expect(writer.sent[1].text).To(Equal("\r"))
			Expect(delivery.PendingLine).To(BeEmpty())
		})

		It("does not press Enter twice when the first landed but the transcript lags", func() {
			transcript.holds[sessionID] = false
			writer.swallowEnter = false
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("changed before Enter 2"))
			Expect(writer.sent).To(HaveLen(2), "the typed line and ONE Enter")
			Expect(writer.sent[1].text).To(Equal("\r"))
		})

		// ⚠️ The screen lags after an accepted Enter: the composer still shows the
		// line, but the transcript has it. A repeat Enter here would submit twice.
		It("does not press Enter again when the draw is stale but the transcript confirms", func() {
			transcript.holds[sessionID] = false
			writer.swallowEnter = true
			writer.onEnter = func() {
				writer.confirmOnNextObserve = true
				writer.confirm = func() { transcript.holds[sessionID] = true }
			}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("Enter attempt 1"))
			Expect(writer.sent).To(HaveLen(2), "the typed line and ONE Enter")
		})

		It("submits after a restart and confirms once the transcript catches up", func() {
			line := "Operator answer, via attention board: allow [" + storeID + "]"
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = line
			writer.swallowEnter = true
			writer.onEnter = func() {
				writer.confirmOnNextObserve = true
				writer.confirm = func() { transcript.holdsAny[sessionID] = true }
			}
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("Enter attempt 1"))
			Expect(writer.sent).To(HaveLen(1), "one Enter, never the text again")
		})

		// ⚠️ The TUI draws a long line in stages. `waitForDrawn`
		// used to return on ANY busy composer, so Enter 1 landed on a half-drawn
		// line and the submit refused it as "changed before Enter 1", stranding a
		// wake line in the composer (v0.128.0, pane 3, 2026-12-08).
		It("waits for the whole line before Enter 1 when the composer draws it in stages", func() {
			writer.drawPolls = 3
			transcript.holds[sessionID] = false
			writer.onEnter = func() { transcript.holds[sessionID] = true }
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("submitted"))
			Expect(reason).NotTo(ContainSubstring("changed before Enter"))
			Expect(writer.sent).To(HaveLen(2), "the typed line and ONE Enter")
			Expect(writer.sent[0].text).To(Equal(
				"Operator answer, via attention board: allow [" + storeID + "]"))
			Expect(writer.sent[1].text).To(Equal("\r"))
		})

		// ⚠️ A wake line stranded by an earlier delivery. A later
		// pass with a DIFFERENT line used to drop the marker and refuse the leftover
		// as foreign text, blocking the pane for every later send (2026-12-08,
		// pane 3: one stranded `attention gate:` line caused 201 refusals).
		It("submits a wake line stranded by an earlier delivery, then types the new line", func() {
			wake := &PaneDelivery{SessionID: sessionID, Pane: 7}
			// The Enter is never swallowed here: the strand comes from the Enter
			// guard refusing a half-drawn line, so no Enter is sent at all.
			writer.swallowEnter = false
			writer.drawPolls = 5
			transcript.holds[sessionID] = false
			verdict, strand := carrier.TypeIntoPane(ctx, wake, "attention gate: first", true)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(strand).To(ContainSubstring("changed before Enter 1"))
			Expect(writer.sent).To(HaveLen(1), "the wake line, and no Enter")
			// The draw completes after the first attempt returned; the composer now
			// holds the whole stranded line.
			writer.drawPolls = 0
			writer.drawLeft = 0
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = "attention gate: first"

			sentBefore := len(writer.sent)
			next := &PaneDelivery{SessionID: sessionID, Pane: 7}
			verdict, reason := carrier.TypeIntoPane(ctx, next, "attention gate: second", true)
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).NotTo(ContainSubstring("did not type"))
			Expect(writer.sent[sentBefore].text).To(Equal("\r"),
				"the stranded line is submitted first, never retyped")
			Expect(writer.sent[sentBefore+1].text).To(Equal("attention gate: second"))
			Expect(writer.sent[len(writer.sent)-1].text).To(Equal("\r"))
			Expect(writer.composer[7]).To(Equal(ComposerEmpty))
		})
	})

	// ⚠️ SC3 — the composer holds something the delivery did not write.
	Describe("a composer this delivery did not fill", func() {
		It("does not type over a human's half-typed text", func() {
			writer.composer[7] = ComposerBusy
			writer.composerLine[7] = "half-typed operator draft"
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("composer holds text this delivery did not type"))
			Expect(writer.sent).To(BeEmpty())
		})

		It("sends no keystroke while a dialog is showing", func() {
			writer.composer[7] = ComposerDialog
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("shows a dialog — no keystroke sent"))
			Expect(writer.sent).To(BeEmpty())
		})
	})

	// ⚠️ SC9 — every mutation is preceded by its own read.
	It("takes a fresh read immediately before every keystroke", func() {
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(writer.events).NotTo(BeEmpty())
		Expect(writer.events[0]).To(Equal("obs"), "the typed line is guarded")
		for i, event := range writer.events {
			if event != "send" {
				continue
			}
			Expect(i).To(BeNumerically(">", 0))
			Expect(writer.events[i-1]).To(Equal("obs"),
				"keystroke %d was sent on an older read", i)
		}
		// The pre-branch read, the retype guard, the typed-line guard, the draw
		// poll and the Enter guard are FIVE reads. Removing the Enter guard
		// collapses this sequence and the loop above would still pass — which is
		// why the sequence itself is pinned.
		Expect(writer.events).To(Equal(
			[]string{"obs", "obs", "obs", "send", "obs", "obs", "send"}))
	})

	// ⚠️ SC10 — a pane that changes between the observation and the mutation.
	Describe("a pane that changes mid-attempt", func() {
		It("keeps a human's text byte-identical when it appears before the Enter", func() {
			transcript.holds[sessionID] = false
			writer.flipAfterSends = 1
			writer.flipState = ComposerBusy
			writer.flipLine = "human typed this"
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("changed before Enter 1"))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(writer.sent).To(HaveLen(1), "only the typed line; no Enter")
			Expect(writer.composerLine[7]).To(Equal("human typed this"),
				"the human's text is untouched")
		})

		It("sends no Enter when a dialog opens before it", func() {
			transcript.holds[sessionID] = false
			writer.flipAfterSends = 1
			writer.flipState = ComposerDialog
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("dialog"))
			Expect(writer.sent).To(HaveLen(1), "only the typed line; no Enter")
		})

		// The Enter before the change is swallowed, so the line is still in the
		// composer when the pane changes; the NEXT Enter must not go out.
		DescribeTable("sends no further Enter when the pane changes before a repeat Enter",
			func(enter int, state ComposerState, text string, want string) {
				carrier.submitAttempts = 3
				transcript.holds[sessionID] = false
				writer.swallowEnter = true
				writer.flipAfterSends = enter // the typed line + (enter-1) Enters
				writer.flipState = state
				writer.flipLine = text
				verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(reason).To(ContainSubstring("changed before Enter " + strconv.Itoa(enter)))
				Expect(reason).To(ContainSubstring(want), "the verdict names what changed")
				Expect(writer.sent).To(HaveLen(enter), "no keystroke after the change")
				Expect(writer.composerLine[7]).To(Equal(text),
					"what the pane holds is byte-identical afterwards")
			},
			Entry("human text before Enter 2", 2, ComposerBusy, "human typed this", "other text"),
			Entry("a dialog before Enter 2", 2, ComposerDialog, "", "dialog"),
			Entry("human text before Enter 3", 3, ComposerBusy, "human typed this", "other text"),
			Entry("a dialog before Enter 3", 3, ComposerDialog, "", "dialog"),
		)

		// ⚠️ The gap the interface cannot close: a pane that changes between the
		// guard's read and the typed line still receives the typed text (measured
		// ~38 ms on a scratch pane). What is guaranteed is everything after it — no
		// Enter, no clear, and the delivery reported uncertain.
		It("sends no Enter when a human starts typing between the read and the typed line", func() {
			transcript.holds[sessionID] = false
			writer.flipAfterObs = 3 // pre-branch, retype guard, typed-line guard
			writer.flipState = ComposerBusy
			writer.flipLine = "human typed this"
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("changed before Enter 1"))
			Expect(reason).To(ContainSubstring("delivery uncertain"))
			Expect(writer.sent).To(HaveLen(1), "the typed line only; no Enter went out")
			Expect(writer.sent[0].text).NotTo(Equal("\r"))
			Expect(writer.composerLine[7]).To(HavePrefix("human typed this"),
				"the human's text is still there, never cleared")
		})

		It("sends no Enter when a dialog opens between the read and the typed line", func() {
			transcript.holds[sessionID] = false
			writer.flipAfterObs = 3
			writer.flipState = ComposerDialog
			verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			Expect(verdict).To(Equal(DeliveryRetry))
			Expect(reason).To(ContainSubstring("dialog"))
			for _, sent := range writer.sent {
				Expect(sent.text).NotTo(Equal("\r"), "no Enter into the dialog")
			}
		})
	})

	// ⚠️ SC11 — a late transcript confirmation must not cause a second submission.
	It("reports already delivered when the transcript confirms after the attempt", func() {
		transcript.holds[sessionID] = false
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		sentBefore := len(writer.sent)
		transcript.holds[sessionID] = true
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("already delivered"))
		Expect(writer.sent).To(HaveLen(sentBefore), "nothing typed on the second pass")
	})

	// ⚠️ SC6 — the live commands grep these reason strings. Renaming one empties
	// the zero without changing behaviour, so the strings are pinned here.
	It("pins the reason strings the live verdict table greps for", func() {
		writer.swallowEnter = true
		transcript.holds[sessionID] = false
		_, uncertain := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(uncertain).To(ContainSubstring(
			"the answer did not submit after " + strconv.Itoa(carrier.submitAttempts) +
				" Enters — delivery uncertain"))

		writer.swallowEnter = false
		writer.composer[7] = ComposerDialog
		_, dialog := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(dialog).To(ContainSubstring("shows a dialog — no keystroke sent"))

		writer.composer[7] = ComposerBusy
		writer.composerLine[7] = "someone else's text"
		_, foreign := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(foreign).To(ContainSubstring(
			"composer holds text this delivery did not type — no keystroke sent"))
	})
})
