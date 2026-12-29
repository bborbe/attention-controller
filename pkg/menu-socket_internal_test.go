// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeMenuSessions serves the session entry and tty.
type fakeMenuSessions struct {
	pid     int
	tty     string
	hasEntr bool
}

func (f *fakeMenuSessions) SessionEntry(
	_ context.Context,
	_ string,
) (SessionEntry, bool) {
	if !f.hasEntr {
		return SessionEntry{}, false
	}
	return SessionEntry{SessionID: "sid-1", PID: f.pid}, true
}

func (f *fakeMenuSessions) SessionTTY(_ context.Context, _ string) string { return f.tty }

// fakeMenuCapturer returns scripted screens and records captures.
type fakeMenuCapturer struct {
	screens   []MenuScreen
	errOnCall int
	err       error
	calls     int
}

func (f *fakeMenuCapturer) Capture(
	_ context.Context,
	_, _, _ string,
) (MenuScreen, error) {
	f.calls++
	if f.errOnCall > 0 && f.calls == f.errOnCall {
		return MenuScreen{}, f.err
	}
	idx := f.calls - 1
	if idx >= len(f.screens) {
		idx = len(f.screens) - 1
	}
	return f.screens[idx], nil
}

// socketTestItem builds an answered menu card.
func socketTestItem(question string, labels []string, multi bool, answerValues ...string) Item {
	opts := make(AnswerOptions, 0, len(labels))
	for _, l := range labels {
		opts = append(opts, AnswerOption{Label: l})
	}
	card := Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload:         Payload(question),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
	}
	if multi {
		card.AnswerCardinality = MultipleAnswerCardinality
	}
	card.Questions = Questions{{
		Payload:     Payload(question),
		Cardinality: card.AnswerCardinality,
		Options:     opts,
	}}
	if len(answerValues) == 1 {
		card.Answer = &Answer{Kind: OptionAnswerKind, Value: answerValues[0]}
	} else if len(answerValues) > 1 {
		card.Answer = &Answer{Kind: OptionAnswerKind, Values: answerValues}
	}
	return card
}

// singleMenuLines is a clean single-select menu screen.
var singleMenuLines = []string{
	"  Ask · Color",
	"",
	"  Pick a color?",
	"  ❯ 1. red",
	"       Choose red",
	"    2. green",
	"       Choose green",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · enter to select · esc to cancel",
}

// multiMenuLines is a clean multi-select menu screen.
var multiMenuLines = []string{
	"  Ask · Colors",
	"",
	"  Pick colors?",
	"  ❯ 1. [ ] red",
	"       Pick red",
	"    2. [ ] green",
	"       Pick green",
	"    3. [ ] blue",
	"       Pick blue",
	"    4. [ ] Type something else",
	"       Submit",
	"",
	"  ↑/↓ to navigate · space to toggle · esc to cancel",
}

// newSocketDeliverer builds a deliverer with fake seams.
func newSocketDeliverer(
	screens []MenuScreen,
	sent *[]string,
	attached bool,
) *menuSocketDeliverer {
	sessions := &fakeMenuSessions{pid: 42, tty: "/dev/ttys001", hasEntr: true}
	payload := dtachSessionsPayload{
		SocketForPID:       map[string]string{"42": "/tmp/cc-test.sock"},
		ClientTTYForSocket: map[string]string{},
	}
	if attached {
		payload.ClientTTYForSocket["/tmp/cc-test.sock"] = "/dev/ttys002"
	}
	raw, err := json.Marshal(payload)
	Expect(err).ToNot(HaveOccurred())
	return &menuSocketDeliverer{
		writer:   sessions,
		capturer: &fakeMenuCapturer{screens: screens},
		run: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return raw, nil
		},
		send: func(_ context.Context, _ string, text string) error {
			*sent = append(*sent, text)
			return nil
		},
		pause:       time.Second,
		stateDir:    GinkgoT().TempDir(),
		lastAttempt: map[string]time.Time{},
		now:         time.Now,
	}
}

// capturerOf returns the deliverer's fake capturer.
func capturerOf(d *menuSocketDeliverer) *fakeMenuCapturer {
	capturer, ok := d.capturer.(*fakeMenuCapturer)
	Expect(ok).To(BeTrue())
	return capturer
}

func menuQuestionOf(card Item) MenuQuestion {
	questions, ok := MenuQuestionsOf(context.Background(), card)
	Expect(ok).To(BeTrue())
	return questions[0]
}

var _ = Describe("ParseMenuScreen", func() {
	It("parses a single-select menu screen", func() {
		screen := ParseMenuScreen(singleMenuLines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Header).To(Equal("Ask · Color"))
		Expect(screen.Question).To(Equal("Pick a color?"))
		Expect(screen.Options).To(HaveLen(3))
		Expect(screen.Options[0].Label).To(Equal("red"))
		Expect(screen.Options[1].Label).To(Equal("green"))
		Expect(screen.Options[2].Label).To(Equal("Type something else"))
		Expect(screen.Cursor).To(Equal(0))
		Expect(screen.OnSubmit).To(BeFalse())
		Expect(screen.Footer).To(ContainSubstring("enter to select"))
	})

	It("parses ticked boxes and Other text on a multi-select menu", func() {
		lines := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [✔] hello world",
			"       Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screen := ParseMenuScreen(lines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Options).To(HaveLen(4))
		Expect(screen.Options[0].Ticked).To(BeTrue())
		Expect(screen.Options[1].Ticked).To(BeFalse())
		Expect(screen.Options[2].Ticked).To(BeTrue())
		Expect(screen.Options[3].Label).To(Equal("hello world"))
		Expect(screen.Options[3].Ticked).To(BeTrue())
	})

	It("parses the Submit row cursor", func() {
		lines := append([]string{}, multiMenuLines[:len(multiMenuLines)-2]...)
		lines = append(
			lines,
			"  ❯    Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		)
		screen := ParseMenuScreen(lines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.OnSubmit).To(BeTrue())
	})

	It("reports no open menu when no footer is on screen", func() {
		screen := ParseMenuScreen([]string{"  hello", "  world"})
		Expect(screen.Open).To(BeFalse())
	})

	It("parses a menu whose footer casing changed", func() {
		lines := []string{
			"  Ask · Color",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ TO NAVIGATE · ENTER TO SELECT · ESC TO CANCEL",
		}
		screen := ParseMenuScreen(lines)
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Question).To(Equal("Pick a color?"))
		Expect(screen.Options).To(HaveLen(3))
	})
})

var _ = Describe("winchCapturer live", func() {
	It("captures a live dtach menu when ATTENTION_MENU_LIVE_SOCKET is set", func() {
		socket := os.Getenv("ATTENTION_MENU_LIVE_SOCKET")
		if socket == "" {
			Skip("ATTENTION_MENU_LIVE_SOCKET not set")
		}
		capturer := newWinchCapturer()
		sessionID := os.Getenv("ATTENTION_MENU_LIVE_SESSION")
		if sessionID == "" {
			sessionID = "live-probe"
		}
		screen, err := capturer.Capture(
			context.Background(), sessionID, socket, os.Getenv("ATTENTION_MENU_LIVE_TTY"),
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(screen.Open).To(BeTrue())
		Expect(screen.Question).ToNot(BeEmpty())
		Expect(screen.Options).ToNot(BeEmpty())
	})
})

var _ = Describe("winchCapturer", func() {
	type attachCall struct {
		rows, cols, restoreCols int
	}
	writeMarker := func(dir string, rows, cols int) {
		Expect(os.WriteFile(
			filepath.Join(dir, "sid-1"),
			[]byte(strconv.Itoa(rows)+" "+strconv.Itoa(cols)),
			0o600,
		)).To(Succeed())
	}

	It("restores the original width when the heal attach fails after a killed probe", func() {
		dir := GinkgoT().TempDir()
		writeMarker(dir, 40, 100)
		calls := []attachCall{}
		capturer := &winchCapturer{
			stateDir: dir,
			sizeFn: func(context.Context, string) (int, int) {
				return 40, 99 // the width left shrunk by the killed probe
			},
			attachFn: func(
				_ context.Context,
				_ string,
				rows, cols, restoreCols int,
				_ time.Duration,
			) ([]byte, error) {
				calls = append(calls, attachCall{rows, cols, restoreCols})
				if len(calls) == 1 {
					return nil, errors.New("heal attach failed")
				}
				return []byte("screen"), nil
			},
		}

		_, err := capturer.Capture(context.Background(), "sid-1", "/tmp/cc-test.sock", "")
		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]attachCall{
			{rows: 40, cols: 100, restoreCols: 100},
			{rows: 40, cols: 99, restoreCols: 100},
		}))
		_, statErr := os.Stat(filepath.Join(dir, "sid-1"))
		Expect(os.IsNotExist(statErr)).To(BeTrue())
	})

	It("heals a killed probe width before capturing", func() {
		dir := GinkgoT().TempDir()
		writeMarker(dir, 40, 100)
		calls := []attachCall{}
		capturer := &winchCapturer{
			stateDir: dir,
			sizeFn: func(context.Context, string) (int, int) {
				return 40, 99
			},
			attachFn: func(
				_ context.Context,
				_ string,
				rows, cols, restoreCols int,
				_ time.Duration,
			) ([]byte, error) {
				calls = append(calls, attachCall{rows, cols, restoreCols})
				return []byte("screen"), nil
			},
		}

		_, err := capturer.Capture(context.Background(), "sid-1", "/tmp/cc-test.sock", "")
		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]attachCall{
			{rows: 40, cols: 100, restoreCols: 100},
			{rows: 40, cols: 99, restoreCols: 100},
		}))
	})
})

var _ = Describe("repaintBytes", func() {
	It("returns an error when no repaint data arrived", func() {
		_, err := repaintBytes(context.Background(), "", false, 2*time.Second, 2*time.Second)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no repaint data"))
	})

	It("returns an error when the repaint did not settle within the window", func() {
		_, err := repaintBytes(context.Background(), "partial", true, 2*time.Second, 2*time.Second)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("did not settle"))
	})

	It("returns the bytes for a settled repaint", func() {
		raw, err := repaintBytes(
			context.Background(),
			"screen",
			true,
			200*time.Millisecond,
			2*time.Second,
		)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(raw)).To(Equal("screen"))
	})
})

var _ = Describe("VTLines", func() {
	It("reconstructs positioned text from a raw ANSI stream", func() {
		raw := "\x1b[H\x1b[2J\x1b[3G\x1b[1mAsk\x1b[22m\x1b[9GColor\r\r\n\r\r\n\x1b[3GPick\x1b[8Ga\x1b[10Gcolor?\r\r\n"
		lines := VTLines([]byte(raw), 10, 40)
		Expect(strings.TrimSpace(lines[0])).To(Equal("Ask   Color"))
		Expect(strings.TrimSpace(lines[2])).To(Equal("Pick a color?"))
	})

	It("extracts the composer text from the last prompt line", func() {
		lines := []string{"  hello", "❯ 2", ""}
		Expect(ComposerText(lines)).To(Equal("2"))
	})

	It("clears the whole screen for CSI 2J from the middle", func() {
		lines := VTLines([]byte("top\x1b[2;3Hmid\x1b[2Jafter"), 5, 20)
		Expect(strings.TrimSpace(lines[0])).To(BeEmpty())
		Expect(strings.TrimSpace(lines[1])).To(Equal("after"))
	})

	It("erases the start of the line to the cursor for CSI 1K", func() {
		lines := VTLines([]byte("abcdef\x1b[1;3H\x1b[1K"), 3, 20)
		Expect(strings.TrimSpace(lines[0])).To(Equal("def"))
	})

	It("places the cursor with a one-parameter CSI H", func() {
		lines := VTLines([]byte("\x1b[3Hx"), 5, 20)
		Expect(strings.TrimSpace(lines[2])).To(Equal("x"))
	})

	It("applies backspace and ignores other control bytes", func() {
		lines := VTLines([]byte("ab\bc\x00d\x07"), 3, 20)
		Expect(strings.TrimSpace(lines[0])).To(Equal("acd"))
	})

	It("advances to the next tab stop", func() {
		lines := VTLines([]byte("a\tb"), 3, 20)
		Expect(lines[0]).To(Equal("a       b"))
	})

	It("does not let an unknown escape skip to a later CSI sequence", func() {
		lines := VTLines([]byte("\x1bZfoo\x1b[31m"), 3, 20)
		Expect(strings.TrimSpace(lines[0])).To(Equal("Zfoo"))
	})
})

var _ = Describe("menuSocketDeliverer", func() {
	It("delivers a single-select pick and records the expected key sequence once", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("picked \"green\""))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It(
		"delivers a multi-select pick: toggles, verifies ticks, navigates to Submit, then Enter",
		func() {
			card := socketTestItem(
				"Pick colors?",
				[]string{"red", "green", "blue"},
				true,
				"red",
				"blue",
			)
			toggled := []string{
				"  Ask · Colors",
				"",
				"  Pick colors?",
				"  ❯ 1. [✔] red",
				"    2. [ ] green",
				"    3. [✔] blue",
				"    4. [ ] Type something else",
				"       Submit",
				"  ↑/↓ to navigate · space to toggle · esc to cancel",
			}
			submit := []string{
				"  Ask · Colors",
				"",
				"  Pick colors?",
				"    1. [✔] red",
				"    2. [ ] green",
				"    3. [✔] blue",
				"    4. [ ] Type something else",
				"  ❯    Submit",
				"  ↑/↓ to navigate · enter to confirm · esc to cancel",
			}
			screens := []MenuScreen{
				ParseMenuScreen(multiMenuLines),
				ParseMenuScreen(toggled),
				ParseMenuScreen(submit),
				{Open: false, Lines: []string{"❯ "}},
			}
			sent := []string{}
			deliverer := newSocketDeliverer(screens, &sent, true)

			handled, verdict, reason := deliverer.Deliver(
				context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
			)
			Expect(handled).To(BeTrue())
			Expect(verdict).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("picked red, blue"))
			Expect(sent).To(Equal([]string{"1", "3", "\x1b[B", "\x1b[B", "\x1b[B", "\x1b[B", "\r"}))
		},
	)

	It("refuses when no menu is showing and sends zero keys", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{{Open: false}}, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no open menu"))
		Expect(sent).To(BeEmpty())
	})

	It("delivers a single-select pick when the menu footer casing is upper-case", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		upperFooter := []string{
			"  Ask · Color",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"       Choose red",
			"    2. green",
			"       Choose green",
			"    3. Type something else",
			"  ↑/↓ TO NAVIGATE · ENTER TO SELECT · ESC TO CANCEL",
		}
		screens := []MenuScreen{
			ParseMenuScreen(upperFooter),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("does not send Enter twice when a retry still sees the Submit row", func() {
		card := socketTestItem(
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
			"red",
			"blue",
		)
		toggled := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		submit := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"    1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ❯    Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(toggled),
			ParseMenuScreen(submit),
			ParseMenuScreen(submit),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 4
		capturer.err = errors.New("capture after submit failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(HaveLen(7))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("Enter already sent"))
		Expect(sent).To(BeEmpty())
	})

	It("retries when a capture returns no data instead of refusing", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(singleMenuLines)}, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 1
		capturer.err = errors.New("no repaint data within 2s")

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("menu capture failed"))
		Expect(sent).To(BeEmpty())
	})

	It("retries when a capture times out without settling", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(singleMenuLines)}, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 1
		capturer.err = errors.New("repaint did not settle within 2s")

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("menu capture failed"))
		Expect(sent).To(BeEmpty())
	})

	It(
		"reports a single-select retry after a lost capture as delivered without a second key",
		func() {
			card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
			screens := []MenuScreen{
				ParseMenuScreen(singleMenuLines),
				{Open: false, Lines: []string{"❯ "}},
			}
			sent := []string{}
			deliverer := newSocketDeliverer(screens, &sent, true)
			capturer := capturerOf(deliverer)
			capturer.errOnCall = 2
			capturer.err = errors.New("capture after key failed")

			_, first, _ := deliverer.Deliver(
				context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
			)
			Expect(first).To(Equal(DeliveryRetry))
			Expect(sent).To(Equal([]string{"2"}))

			deliverer.pause = 0
			_, second, reason := deliverer.Deliver(
				context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
			)
			Expect(second).To(Equal(DeliveryOK))
			Expect(reason).To(ContainSubstring("menu closed after key"))
			Expect(sent).To(Equal([]string{"2"}))
		},
	)

	It("cleans a stray digit on the retry after a lost post-key capture", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		stray := MenuScreen{Open: false, Lines: []string{"❯ 2"}}
		clean := MenuScreen{Open: false, Lines: []string{"❯ "}}
		screens := []MenuScreen{ParseMenuScreen(singleMenuLines), stray, stray, clean}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 2
		capturer.err = errors.New("capture after key failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(first).To(Equal(DeliveryRetry))

		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`stray "2" removed from the prompt`))
		Expect(sent).To(Equal([]string{"2", "\x7f"}))
	})

	It("completes a multi-select retry without re-toggling boxes already ticked", func() {
		card := socketTestItem(
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
			"red",
			"blue",
		)
		toggled := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		submit := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"    1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ❯    Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(toggled),
			ParseMenuScreen(toggled),
			ParseMenuScreen(submit),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 2
		capturer.err = errors.New("capture after toggles failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"1", "3"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("picked red, blue"))
		Expect(sent).To(Equal([]string{"\x1b[B", "\x1b[B", "\x1b[B", "\x1b[B", "\r"}))
	})

	It("finishes a half-toggled multi-select retry by toggling only the missing box", func() {
		card := socketTestItem(
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
			"red",
			"blue",
		)
		redOnly := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		toggled := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		submit := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"    1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ❯    Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(redOnly),
			ParseMenuScreen(toggled),
			ParseMenuScreen(submit),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		origSend := deliverer.send
		sendCalls := 0
		deliverer.send = func(ctx context.Context, socket, text string) error {
			sendCalls++
			if sendCalls == 2 {
				return errors.New("send failed")
			}
			return origSend(ctx, socket, text)
		}

		_, first, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"1"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryOK))
		Expect(sent).To(Equal([]string{"3", "\x1b[B", "\x1b[B", "\x1b[B", "\x1b[B", "\r"}))
	})

	It("reports a multi-select retry after a lost submit capture as delivered", func() {
		card := socketTestItem(
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
			"red",
			"blue",
		)
		toggled := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		submit := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"    1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ❯    Submit",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(toggled),
			ParseMenuScreen(submit),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 4
		capturer.err = errors.New("capture after submit failed")

		_, first, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(HaveLen(7))

		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("menu closed after key"))
	})

	It("refuses a menu showing a different question and sends zero keys", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		lines := []string{
			"  Ask · Color",
			"",
			"  Pick a fruit?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(lines)}, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu shows question"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a menu showing a different option set and sends zero keys", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		lines := []string{
			"  Ask · Color",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. blue",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(lines)}, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu option 2"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a menu that already has a ticked box or Other text and sends zero keys", func() {
		card := socketTestItem("Pick colors?", []string{"red", "green", "blue"}, true, "red")
		ticked := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(ticked)}, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("ticked"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a menu whose cursor moved off its first option and sends zero keys", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		lines := []string{
			"  Ask · Color",
			"",
			"  Pick a color?",
			"    1. red",
			"  ❯ 2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		sent := []string{}
		deliverer := newSocketDeliverer([]MenuScreen{ParseMenuScreen(lines)}, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("cursor is not on its first option"))
		Expect(sent).To(BeEmpty())
	})

	It("sends nothing more when the ticks after toggling are not exactly the wanted set", func() {
		card := socketTestItem(
			"Pick colors?",
			[]string{"red", "green", "blue"},
			true,
			"red",
			"blue",
		)
		wrongTicks := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [✔] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(wrongTicks),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("nothing more sent"))
		Expect(sent).To(Equal([]string{"1", "3"}))
	})

	It("refuses when Submit is not verified and never sends Enter", func() {
		card := socketTestItem("Pick colors?", []string{"red", "green", "blue"}, true, "red")
		toggled := []string{
			"  Ask · Colors",
			"",
			"  Pick colors?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiMenuLines),
			ParseMenuScreen(toggled),
			ParseMenuScreen(toggled),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(sent).ToNot(ContainElement("\r"))
	})

	It("removes exactly the stray digit when the menu closed between capture and key", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
			{Open: false, Lines: []string{"  hello", "❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`stray "2" removed from the prompt`))
		Expect(sent).To(Equal([]string{"2", "\x7f"}))
		_, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeFalse())
	})

	It(
		"removes exactly the stray toggle digits when a multi-select menu closes before them",
		func() {
			card := socketTestItem(
				"Pick colors?",
				[]string{"red", "green", "blue"},
				true,
				"red",
				"blue",
			)
			screens := []MenuScreen{
				ParseMenuScreen(multiMenuLines),
				{Open: false, Lines: []string{"  hello", "❯ 13"}},
				{Open: false, Lines: []string{"  hello", "❯ "}},
			}
			sent := []string{}
			deliverer := newSocketDeliverer(screens, &sent, true)

			handled, verdict, reason := deliverer.Deliver(
				context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
			)
			Expect(handled).To(BeTrue())
			Expect(verdict).To(Equal(DeliveryRefuse))
			Expect(reason).To(ContainSubstring(`stray "13" removed from the prompt`))
			Expect(sent).To(Equal([]string{"1", "3", "\x7f\x7f"}))
			_, ok := deliverer.readStrayRecord("sid-1")
			Expect(ok).To(BeFalse())
		},
	)

	It("never deletes an operator draft that shares the composer with the stray digit", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2x"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not ours to delete"))
		Expect(sent).To(Equal([]string{"2"}))
		record, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeTrue())
		Expect(record.Text).To(Equal("2"))
		Expect(record.SessionID).To(Equal("sid-1"))
	})

	It("refuses when the prompt holds unrelated text after the key", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ hello"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not ours to delete"))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("records the stray text when cleanup cannot confirm an empty prompt", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not removed"))
		Expect(sent).To(Equal([]string{"2", "\x7f"}))
		record, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeTrue())
		Expect(record.Text).To(Equal("2"))
	})

	It("cleans a recorded stray on the next attempt when the composer holds exactly it", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
			{Open: false, Lines: []string{"  hello", "❯ 2"}},
			{Open: false, Lines: []string{"  hello", "❯ "}},
			{Open: false, Lines: []string{"  hello", "❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		deliverer.pause = 0

		_, _, _ = deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		_, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeTrue())

		sent = sent[:0]
		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("no open menu"))
		Expect(sent).To(Equal([]string{"\x7f"}))
		_, ok = deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeFalse())
	})

	It("never touches a recorded stray when the prompt holds other text", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2x"}},
			{Open: false, Lines: []string{"  hello", "❯ 2x"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		deliverer.pause = 0

		_, _, _ = deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		sent = sent[:0]
		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not ours to delete"))
		Expect(sent).To(BeEmpty())
		_, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeTrue())
	})

	It("never touches a recorded stray while a menu is open", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2x"}},
			ParseMenuScreen(singleMenuLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		deliverer.pause = 0

		_, _, _ = deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		sent = sent[:0]
		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu is open — not touched"))
		Expect(sent).To(BeEmpty())
	})

	It("ignores a stray record naming another session", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		path, ok := deliverer.strayPath("sid-1")
		Expect(ok).To(BeTrue())
		Expect(os.WriteFile(
			path,
			[]byte(`{"session_id":"other-session","text":"2","item_id":"item-x"}`),
			0o600,
		)).To(Succeed())

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring(`picked "green"`))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("writes no stray record when built without a state folder", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{
			ParseMenuScreen(singleMenuLines),
			{Open: false, Lines: []string{"  hello", "❯ 2x"}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		deliverer.stateDir = ""
		_, verdict, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		_, ok := deliverer.readStrayRecord("sid-1")
		Expect(ok).To(BeFalse())
	})

	It("refuses a permission card with zero keys", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		card.AnswerMechanism = PermissionAnswerMechanism
		screens := []MenuScreen{ParseMenuScreen(singleMenuLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card,
			[]MenuQuestion{{Labels: []string{"red", "green"}}},
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("permission card"))
		Expect(sent).To(BeEmpty())
	})

	It("handles nothing when the session is not dtach-attached", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		sent := []string{}
		deliverer := newSocketDeliverer(nil, &sent, false)

		handled, _, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(handled).To(BeFalse())
		Expect(sent).To(BeEmpty())
	})

	It("pauses between attempts for the same session", func() {
		card := socketTestItem("Pick a color?", []string{"red", "green"}, false, "green")
		screens := []MenuScreen{ParseMenuScreen(singleMenuLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, _ := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(verdict).To(Equal(DeliveryRetry)) // menu stayed open → retry
		_, second, reason := deliverer.Deliver(
			context.Background(), card, []MenuQuestion{menuQuestionOf(card)},
		)
		Expect(second).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("paused between socket attempts"))
	})
})

// menuQuestionsOf returns the card's menu question units.
func menuQuestionsOf(card Item) []MenuQuestion {
	questions, ok := MenuQuestionsOf(context.Background(), card)
	Expect(ok).To(BeTrue())
	return questions
}

// socketMultiQuestionItem builds an answered two-question menu card.
func socketMultiQuestionItem() Item {
	card := Item{
		ItemID:          "item-1",
		ProducerID:      "sid-1",
		ProvenanceClass: HookProvenanceClass,
		LivenessRef:     LivenessRef("session:sid-1"),
		Payload:         Payload("Pick a color?\nPick a size?"),
		AnswerMechanism: MessageAnswerMechanism,
		AskTool:         AskUserQuestionTool,
		Questions: Questions{
			{
				Tab:     "Color",
				Payload: "Pick a color?",
				Options: AnswerOptions{{Label: "red"}, {Label: "green"}},
			},
			{
				Tab:     "Size",
				Payload: "Pick a size?",
				Options: AnswerOptions{{Label: "small"}, {Label: "large"}},
			},
		},
	}
	card.Answers = Answers{
		{Question: "Color", Answer: Answer{Kind: OptionAnswerKind, Value: "green"}},
		{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
	}
	return card
}

var multiQuestionColorLines = []string{
	"  ← ☐ Color ☐ Size ✔ Submit →",
	"",
	"  Pick a color?",
	"  ❯ 1. red",
	"       Choose red",
	"    2. green",
	"       Choose green",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · enter to select · esc to cancel",
}

var multiQuestionSizeLines = []string{
	"  ← ✔ Color ☐ Size ✔ Submit →",
	"",
	"  Pick a size?",
	"  ❯ 1. small",
	"    2. large",
	"    3. Type something else",
	"",
	"  ↑/↓ to navigate · enter to select · esc to cancel",
}

var multiQuestionReviewLines = []string{
	"  Review your answers",
	"  1. Color: green",
	"  2. Size: large",
	"  3. Submit answers",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var multiQuestionBareReviewLines = []string{
	"  Review your answers",
	"  1. Color: green",
	"  2. Size: large",
	"  ❯    Submit",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var multiQuestionSkippedReviewLines = []string{
	"  Review your answers",
	"  1. Color: (skipped)",
	"  2. Size: large",
	"  ❯    Submit",
	"  ↑/↓ to navigate · enter to confirm · esc to cancel",
}

var _ = Describe("menuSocketDeliverer multi-question", func() {
	It("delivers every answered tab, submits the review screen once and closes the menu", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		handled, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(handled).To(BeTrue())
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("menu closed"))
		Expect(sent).To(Equal([]string{"2", "2", "3"}))
	})

	It("tabs past a question the operator left unanswered", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionSkippedReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, _ := deliverer.Deliver(context.Background(), card, menuQuestionsOf(card))
		Expect(verdict).To(Equal(DeliveryOK))
		Expect(sent).To(Equal([]string{"\t", "2", "\r"}))
	})

	It("tabs past an explicitly skipped question and submits the bare Submit row", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Color", Answer: Answer{Kind: SkipAnswerKind}},
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionSkippedReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"\t", "2", "\r"}))
	})

	It("refuses a multi-question answer whose every question was left unanswered", func() {
		card := socketMultiQuestionItem()
		card.Answers = nil
		screens := []MenuScreen{ParseMenuScreen(multiQuestionColorLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("every question was skipped or left unanswered"))
		Expect(sent).To(BeEmpty())
	})

	It("toggles a multi-select tab's boxes and tabs out to the next question", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Questions[0].Options = AnswerOptions{
			{Label: "red"}, {Label: "green"}, {Label: "blue"},
		}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"red", "blue"}},
		}
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [ ] red",
			"    2. [ ] green",
			"    3. [ ] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		toggledLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. [✔] red",
			"    2. [ ] green",
			"    3. [✔] blue",
			"    4. [ ] Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		reviewLines := []string{
			"  Review your answers",
			"  1. Color: red, blue",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(toggledLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(reviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"1", "3", "\t", "2", "3"}))
	})

	It("never submits the review screen twice on a retry", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		capturer := capturerOf(deliverer)
		capturer.errOnCall = 4
		capturer.err = errors.New("capture after submit failed")

		_, first, _ := deliverer.Deliver(context.Background(), card, menuQuestionsOf(card))
		Expect(first).To(Equal(DeliveryRetry))
		Expect(sent).To(Equal([]string{"2", "2", "3"}))

		sent = sent[:0]
		deliverer.pause = 0
		_, second, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(second).To(Equal(DeliveryOK))
		Expect(reason).To(ContainSubstring("menu closed after submit"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen showing another question and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a colour?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu shows question"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen showing other options and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. yellow",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu option 2"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen whose tab strip is not the card's tabs and sends zero keys", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Shape ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that does not show the card's answers", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  Review your answers",
			"  1. Color: red",
			"  2. Size: small",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses when no menu is showing and sends zero keys", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{{Open: false, Lines: []string{"❯ "}}}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("shows no open menu"))
		Expect(sent).To(BeEmpty())
	})

	It("stops typing and names the answered tabs when the menu changes halfway", func() {
		card := socketMultiQuestionItem()
		other := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a colour?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(other),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`already answered tabs "Color"`))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("retries when the menu stays on the answered tab instead of advancing", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionColorLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("still on it"))
		Expect(sent).To(Equal([]string{"2"}))
	})

	It("cleans only the current step's stray digit when the menu closes mid-flow", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			{Open: false, Lines: []string{"❯ 2"}},
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring(`stray "2" removed from the prompt`))
		Expect(sent).To(Equal([]string{"2", "2", "\x7f"}))
		_, err := os.Stat(filepath.Join(deliverer.stateDir, "sid-1.stray"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("refuses a tab strip whose tab only contains the card's tab name", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Colorful ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a tab strip carrying an extra tab", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Color ☐ Size ☐ Extra ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("card has tabs"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen whose question text two card questions share", func() {
		card := socketMultiQuestionItem()
		card.Questions[1].Payload = "Pick a color?"
		lines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu shows question"))
		Expect(sent).To(BeEmpty())
	})

	It("sends the digit the verified screen draws, not the option's position", func() {
		card := socketMultiQuestionItem()
		colorLines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 5. red",
			"    6. green",
			"    7. Type something else",
			"  ↑/↓ to navigate · enter to select · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(colorLines),
			ParseMenuScreen(multiQuestionSizeLines),
			ParseMenuScreen(multiQuestionReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryOK), reason)
		Expect(sent).To(Equal([]string{"6", "2", "3"}))
	})

	It("stops before the next tab when the context is cancelled", func() {
		card := socketMultiQuestionItem()
		screens := []MenuScreen{ParseMenuScreen(multiQuestionColorLines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, verdict, reason := deliverer.Deliver(ctx, card, menuQuestionsOf(card))
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("context cancelled"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that only contains the answer label inside another word", func() {
		card := socketMultiQuestionItem()
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "red"},
		}
		other := []string{
			"  Review your answers",
			"  1. Color: colored",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(other)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a single-select question whose footer lacks the select hint", func() {
		card := socketMultiQuestionItem()
		lines := []string{
			"  ← ☐ Color ☐ Size ✔ Submit →",
			"",
			"  Pick a color?",
			"  ❯ 1. red",
			"    2. green",
			"    3. Type something else",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{ParseMenuScreen(lines)}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("menu footer is unexpected"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses an unkeyable answer on a later tab before typing on the first", func() {
		card := socketMultiQuestionItem()
		card.Answers[1] = QuestionAnswer{
			Question: "Size",
			Answer:   Answer{Kind: TextAnswerKind, Value: "huge"},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("Size"))
		Expect(reason).To(ContainSubstring("text"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses an option label a later tab does not offer before typing on the first", func() {
		card := socketMultiQuestionItem()
		card.Answers[1] = QuestionAnswer{
			Question: "Size",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "huge"},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionColorLines),
			ParseMenuScreen(multiQuestionSizeLines),
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("Size"))
		Expect(reason).To(ContainSubstring("huge"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a screen with the review title but a question footer", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Cardinality = MultipleAnswerCardinality
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Values: []string{"green"}},
		}
		lines := []string{
			"  Review your answers",
			"  Pick a color?",
			"  ❯ 1. [ ] red",
			"    2. [✔] green",
			"    3. Size: large",
			"    4. [ ] Type something else",
			"       Submit",
			"  ↑/↓ to navigate · space to toggle · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(lines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("not the review screen's"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen whose answer matches only a footer word", func() {
		card := socketMultiQuestionItem()
		card.Questions[0].Options = AnswerOptions{{Label: "cancel"}, {Label: "green"}}
		card.Answers[0] = QuestionAnswer{
			Question: "Color",
			Answer:   Answer{Kind: OptionAnswerKind, Value: "cancel"},
		}
		lines := []string{
			"  Review your answers",
			"  1. Color: (not shown)",
			"  2. Size: large",
			"  3. Submit answers",
			"  ↑/↓ to navigate · enter to confirm · esc to cancel",
		}
		screens := []MenuScreen{
			ParseMenuScreen(lines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("review screen does not show"))
		Expect(sent).To(BeEmpty())
	})

	It("refuses a review screen that shows an answer for a skipped question", func() {
		card := socketMultiQuestionItem()
		card.Answers = Answers{
			{Question: "Size", Answer: Answer{Kind: OptionAnswerKind, Value: "large"}},
		}
		screens := []MenuScreen{
			ParseMenuScreen(multiQuestionBareReviewLines),
			{Open: false, Lines: []string{"❯ "}},
		}
		sent := []string{}
		deliverer := newSocketDeliverer(screens, &sent, true)

		_, verdict, reason := deliverer.Deliver(
			context.Background(), card, menuQuestionsOf(card),
		)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("skipped"))
		Expect(sent).To(BeEmpty())
	})
})
