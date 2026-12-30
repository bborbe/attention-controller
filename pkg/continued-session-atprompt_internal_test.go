// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// The delivery-path at-prompt check follows the `continued-in` chain to the
// newest transcript: a delivery that targets an old session id reads the
// continued session's transcript instead of the frozen old one, and refuses
// when the chain cannot be followed unambiguously.

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// chainPromptTranscript combines the real continuation-chain reads over a
// transcript root with the scripted fakes for the other transcript reads.
type chainPromptTranscript struct {
	*fakeTranscriptReader
	chain  continuationChainReader
	end    continuationEndReader
	prompt continuationPromptReader
}

func (t *chainPromptTranscript) ContinuationChain(sessionID string) transcriptChain {
	return t.chain.ContinuationChain(sessionID)
}

func (t *chainPromptTranscript) ContinuationEndsAt(sessionID string, nextID string) bool {
	return t.end.ContinuationEndsAt(sessionID, nextID)
}

func (t *chainPromptTranscript) AtPromptAcrossContinuation(sessionID string) bool {
	return t.prompt.AtPromptAcrossContinuation(sessionID)
}

// chainPromptReader is the real transcript reader's chain-aware at-prompt read.
func chainPromptReader(root string) continuationPromptReader {
	reader, ok := NewTranscriptReader(root).(continuationPromptReader)
	if !ok {
		panic("transcript reader does not implement continuationPromptReader")
	}
	return reader
}

var _ = Describe("the delivery at-prompt check across a continuation", func() {
	const (
		parkedID = "cccccccc-1111-4222-8333-444444444444"
		oldID    = "aaaaaaaa-1111-4222-8333-444444444444"
		newID    = "bbbbbbbb-1111-4222-8333-444444444444"
		storeID  = "abcdef0123456789"
		oldTTY   = "/dev/ttys096"
		socket   = "/tmp/cc-detach-501/cc-100.sock"
	)

	var (
		ctx  context.Context
		root string
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
	})

	writeTranscript := func(sessionID, content string) {
		dir := filepath.Join(root, "project")
		Expect(os.MkdirAll(dir, 0o750)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, sessionID+".jsonl"), []byte(content), 0o600,
		)).To(Succeed())
	}
	continuedIn := func(at, from, to string) string {
		return `{"type":"continued-in","timestamp":"` + at + `","sessionId":"` + from +
			`","continuedInSessionId":"` + to + `"}` + "\n"
	}
	// The old session continued while a turn was open: its own transcript's
	// last turn-boundary record is turn activity, so the single-transcript
	// AtPrompt reads mid-turn.
	midTurn := `{"type":"user","timestamp":"2026-01-02T10:00:00Z","message":{"role":"user","content":"working"}}` + "\n"
	// The newest session sits at its prompt.
	atPrompt := `{"type":"assistant","timestamp":"2026-01-02T10:00:30Z"}` + "\n" +
		`{"type":"system","subtype":"turn_duration","timestamp":"2026-01-02T10:01:00Z"}` + "\n"

	Describe("dtachStateGuard", func() {
		newCarrier := func(oldAtPrompt bool) (*paneCarrier, *fakeDtachWriter) {
			base := &fakePaneWriter{
				sessionTTY: map[string]string{oldID: oldTTY},
				entries: map[string]SessionEntry{
					oldID: {SessionID: oldID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
				},
				panes:        map[int]Pane{},
				composer:     map[int]ComposerState{},
				composerLine: map[int]string{},
				sessionPanes: map[string]SessionPaneResult{
					oldID: {Found: false, Reason: "no-pane"},
				},
			}
			writer := &fakeDtachWriter{
				fakePaneWriter: base,
				sockets:        map[string]string{oldID: socket},
				statuses:       map[string]string{oldID: "shell"},
				terminals:      map[string]string{socket: "none"},
				screens:        []string{dtachScreen("")},
				screenOK:       true,
			}
			fake := &fakeTranscriptReader{
				offsets:      map[string]int64{oldID: 100, newID: 100},
				holds:        map[string]bool{},
				holdsAny:     map[string]bool{},
				turnEnded:    map[string]bool{},
				atPrompt:     map[string]bool{oldID: oldAtPrompt},
				pollAnswered: map[string]bool{},
			}
			carrier := &paneCarrier{
				writer: writer,
				transcripts: &chainPromptTranscript{
					fakeTranscriptReader: fake,
					chain:                chainReader(root),
					end:                  endReader(root),
					prompt:               chainPromptReader(root),
				},
				submitPollInterval: 0,
				submitWaitPolls:    3,
				submitAttempts:     2,
			}
			return carrier, writer
		}

		It(
			"accepts a delivery to the old session id when the newest transcript is at its prompt",
			func() {
				writeTranscript(oldID, midTurn+continuedIn("2026-01-02T10:00:10Z", oldID, newID))
				writeTranscript(newID, atPrompt)
				carrier, _ := newCarrier(false)

				verdict, why := carrier.dtachStateGuard(ctx, oldID)

				Expect(
					verdict,
				).To(BeEmpty(), "the at-prompt read follows the chain to the newest transcript: %s", why)
				Expect(why).To(BeEmpty())
			},
		)

		It(
			"refuses a delivery to the old session id when the newest transcript is mid-turn",
			func() {
				writeTranscript(oldID, atPrompt+continuedIn("2026-01-02T10:00:10Z", oldID, newID))
				writeTranscript(newID, midTurn)
				carrier, _ := newCarrier(true)

				verdict, why := carrier.dtachStateGuard(ctx, oldID)

				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(why).To(ContainSubstring("mid-turn"))
			},
		)

		It(
			"refuses a delivery to the old session id when the continuation chain is unclear",
			func() {
				writeTranscript(
					oldID,
					midTurn+continuedIn("2026-01-02T10:00:10Z", oldID, newID)+
						continuedIn("2026-01-02T10:00:11Z", oldID, parkedID),
				)
				writeTranscript(newID, atPrompt)
				writeTranscript(parkedID, atPrompt)
				carrier, _ := newCarrier(true)

				verdict, why := carrier.dtachStateGuard(ctx, oldID)

				Expect(verdict).To(Equal(DeliveryRetry),
					"an unclear chain must refuse, never fall back to the old transcript")
				Expect(why).To(ContainSubstring("mid-turn"))
			},
		)
	})

	Describe("parkedDeliveryPane", func() {
		// The parked interactive session is parkedID; it continued directly
		// into newID. The delivery targets newID, the newest session of the
		// parked chain — parkedSessionFor proves the chain ends at the
		// delivery's session id before this check runs, so a delivery to an
		// old id is refused there, not here.
		newCarrier := func(newestAtPrompt bool) (*paneCarrier, *fakePaneWriter) {
			base := &fakePaneWriter{
				sessionTTY: map[string]string{parkedID: oldTTY},
				entries: map[string]SessionEntry{
					parkedID: {SessionID: parkedID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
				},
				panes:        map[int]Pane{12: {PaneID: 12, TTYName: oldTTY}},
				composer:     map[int]ComposerState{12: ComposerEmpty},
				composerLine: map[int]string{},
			}
			fake := &fakeTranscriptReader{
				offsets:      map[string]int64{parkedID: 100, newID: 100},
				holds:        map[string]bool{},
				holdsAny:     map[string]bool{},
				turnEnded:    map[string]bool{},
				atPrompt:     map[string]bool{newID: newestAtPrompt},
				pollAnswered: map[string]bool{},
			}
			carrier := &paneCarrier{
				writer: &parkedPaneWriter{
					fakePaneWriter: base,
					parked: map[string]SessionEntry{
						newID: {SessionID: parkedID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
					},
				},
				transcripts: &chainPromptTranscript{
					fakeTranscriptReader: fake,
					chain:                chainReader(root),
					end:                  endReader(root),
					prompt:               chainPromptReader(root),
				},
				submitWaitPolls: 3,
				submitAttempts:  2,
			}
			return carrier, base
		}

		It(
			"accepts a delivery to the continued session when the newest transcript is at its prompt",
			func() {
				writeTranscript(
					parkedID,
					midTurn+continuedIn("2026-01-02T09:59:00Z", parkedID, newID),
				)
				writeTranscript(newID, atPrompt)
				carrier, _ := newCarrier(true)
				delivery := &PaneDelivery{SessionID: newID, StoreItemID: storeID}

				verdict, pane, why, ok := carrier.parkedDeliveryPane(ctx, delivery)

				Expect(ok).To(BeTrue(), "reason: %s", why)
				Expect(verdict).To(Equal(DeliveryOK), "reason: %s", why)
				Expect(pane).To(Equal(12))
			},
		)

		It(
			"refuses a delivery to the continued session when the newest transcript is mid-turn",
			func() {
				writeTranscript(
					parkedID,
					atPrompt+continuedIn("2026-01-02T09:59:00Z", parkedID, newID),
				)
				writeTranscript(newID, midTurn)
				carrier, _ := newCarrier(false)
				delivery := &PaneDelivery{SessionID: newID, StoreItemID: storeID}

				verdict, _, why, ok := carrier.parkedDeliveryPane(ctx, delivery)

				Expect(ok).To(BeTrue(), "reason: %s", why)
				Expect(verdict).To(Equal(DeliveryRetry))
				Expect(why).To(ContainSubstring("mid-turn"))
			},
		)

		It("refuses when the continuation chain is unclear", func() {
			writeTranscript(parkedID, midTurn+continuedIn("2026-01-02T09:59:00Z", parkedID, newID))
			// newID continues back into parkedID: a loop.
			writeTranscript(
				newID,
				atPrompt+continuedIn("2026-01-02T10:00:20Z", newID, parkedID),
			)
			carrier, _ := newCarrier(true)
			delivery := &PaneDelivery{SessionID: newID, StoreItemID: storeID}

			verdict, _, why, ok := carrier.parkedDeliveryPane(ctx, delivery)

			Expect(ok).To(BeFalse(), "an unclear chain must refuse, never resolve a pane: %s", why)
			Expect(verdict).To(BeEmpty())
		})
	})
})
