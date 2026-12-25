// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"strings"
	"testing"
)

// nbsp is the padding character the live composer draws after the glyph.
// ⚠️ Written as a rune rather than a literal: an invisible U+00A0 in source is
// the exact defect this file exists to pin.
var nbsp = string(rune(0x00a0))

type observeComposerCase struct {
	name  string
	text  string
	state ComposerState
	line  string
}

var observeComposerCases = []observeComposerCase{
	{
		name:  "an empty composer is empty",
		text:  "some output\n❯ \n",
		state: ComposerEmpty,
	},
	{
		name:  "a space-only draft is BUSY, not empty",
		text:  "some output\n❯  \n",
		state: ComposerBusy,
		line:  " ",
	},
	{
		name:  "typed text is busy with its own content",
		text:  "some output\n❯ hello world\n",
		state: ComposerBusy,
		line:  "hello world",
	},
	{
		name: "an answer containing the menu footer does not self-block",
		text: "some output\n❯ Operator answer, via attention board: press Enter to select [" +
			"abcdef0123456789]\n",
		state: ComposerBusy,
		line: "Operator answer, via attention board: press Enter to select [" +
			"abcdef0123456789]",
	},
	{
		// ⚠️ 2026-12-15, pane 18: the gate line quoted "(no 'space to toggle'
		// footer)" and wrapped across rows. The draft's own continuation rows sit
		// below the glyph, so the dialog-footer scan read the draft's own text as
		// a dialog footer — the carrier refused Enter and the line sat unsubmitted
		// in the composer until the operator pressed Enter by hand.
		name: "a wrapped draft quoting the multi-select footer is busy, not a dialog",
		text: "output\n❯ attention gate: c0d50224194620a8bba33d90202960cc\n" +
			"  (no 'space to toggle' footer) — please run /ask\n" +
			"─────────────────────────────\n" +
			"  model ████\n",
		state: ComposerBusy,
		line:  "attention gate: c0d50224194620a8bba33d90202960cc(no 'space to toggle' footer) — please run /ask",
	},
	{
		name: "a wrapped draft quoting enter to select is busy, not a dialog",
		text: "output\n❯ Operator answer, via attention board: press\n" +
			"  enter to select the option [abcdef0123456789]\n" +
			"─────────────────────────────\n" +
			"  model ████\n",
		state: ComposerBusy,
		line:  "Operator answer, via attention board: pressenter to select the option [abcdef0123456789]",
	},
	{
		name:  "a permission prompt with numbered rows is a dialog",
		text:  "Do you want to proceed?\n❯ 1. Yes\n  2. No\n  3. No, and tell Claude what to do differently\n",
		state: ComposerDialog,
	},
	{
		name:  "a menu with the footer below the selected row is a dialog",
		text:  "Pick one\n❯ 1. Rebase\n  2. Merge\nEnter to select · Esc to cancel\n",
		state: ComposerDialog,
	},
	{
		// Control for the 2026-12-15 fix: a real multi-select dialog's footer sits
		// under its option rows, so skipping the rows composerRows collects must
		// still find the footer below them.
		name:  "a multi-select dialog with the footer below its options is a dialog",
		text:  "Pick one\n❯ 1. Yes\n  2. No\n↑/↓ to navigate · space to toggle · esc to cancel\n",
		state: ComposerDialog,
	},
	{
		// ⚠️ Claude Code 2.1.341 (2026-12-09) lowercased this footer. A verbatim
		// match stopped classifying an open menu as a dialog, so the prose carrier
		// read the menu's selected row as a composer and refused with "composer is
		// not drawn at the bottom of the pane" (2026-12-10).
		name:  "a menu whose footer is lower case is still a dialog",
		text:  "Pick one\n❯ 1. Rebase\n  2. Merge\n↑/↓ to navigate · enter to select · esc to cancel\n",
		state: ComposerDialog,
	},
	{
		name:  "a numbered answer alone is not a dialog",
		text:  "some output\n❯ 1. Rebase\n",
		state: ComposerBusy,
		line:  "1. Rebase",
	},
	{
		name: "a footer in the scrollback, above the composer, is not a dialog",
		text: "menu closed\nEnter to select\n" +
			"output\noutput\noutput\noutput\noutput\noutput\n❯ \n",
		state: ComposerEmpty,
	},
	{
		// ⚠️ The bound is 40 rows, not 8: a prompt a few rows up is the LIVE
		// layout (status panel under the input), so only a prompt buried deeper
		// than the bound is stale.
		name:  "no composer near the bottom is unknown, never an old prompt",
		text:  "❯ an old echoed prompt\n" + strings.Repeat("line\n", 45),
		state: ComposerUnknown,
	},
	{
		name:  "an unreadable pane draws no composer",
		text:  "just some output\n",
		state: ComposerUnknown,
	},
	// ⚠️ Captured on Claude Code v2.1.357: the TUI draws the composer's
	// spaces as cursor-column escapes (`ESC[<n>G`) between words instead of
	// literal spaces. Dropping the escapes concatenated the words, so the draft
	// read `Operatoranswer,viaattentionboard:...` and a detached dtach delivery
	// never matched its own typed line.
	{
		name: "a draft drawn with cursor-column escapes is busy with the spaces restored",
		text: "output\n❯" + nbsp +
			"Operator\x1b[12Ganswer,\x1b[20Gvia\x1b[24Gattention\x1b[34Gboard:\x1b[41Gyes" +
			"\x1b[45G[0f1e2d3c4b5a69788796a5b4c3d2e1f0\x1b[79G@\x1b[81G2026-01-01T00:00:00Z]\n",
		state: ComposerBusy,
		line:  "Operator answer, via attention board: yes [0f1e2d3c4b5a69788796a5b4c3d2e1f0 @ 2026-01-01T00:00:00Z]",
	},
	// ⚠️ Captured on Claude Code v2.1.357: the idle composer's placeholder
	// is drawn with cursor-column escapes too (`Try` + `ESC[7G` + `"edit` …). Read
	// concatenated it is not the placeholder, so a fresh idle session was refused
	// `composer holds text this delivery did not type`.
	{
		name:  "the edit-placeholder drawn with cursor-column escapes is empty",
		text:  "output\n❯" + nbsp + "Try\x1b[7G\"edit\x1b[13G<filepath>\x1b[24Gto…\"\n",
		state: ComposerEmpty,
	},
	{
		name: "a wrapped draft drawn with cursor-column escapes is read whole",
		text: "output\n❯" + nbsp +
			"Operator\x1b[12Ganswer,\x1b[20Gvia\x1b[24Gattention\x1b[34Gboard:\x1b[41Gallow\n" +
			"  \x1b[3G[abcdef\x1b[11G@\n" +
			"  \x1b[3G2026-01-01T00:00:00Z]\n" +
			"─────────────────────────────\n" +
			"  model ████\n",
		state: ComposerBusy,
		line:  "Operator answer, via attention board: allow[abcdef @2026-01-01T00:00:00Z]",
	},
	// A cursor-forward escape (`ESC[<n>C`) skips n cells; the gap is spaces too.
	{
		name:  "a cursor-forward escape pads the cells it skips",
		text:  "output\n❯" + nbsp + "hello\x1b[2Cworld\n",
		state: ComposerBusy,
		line:  "hello  world",
	},
	// An omitted or zero parameter is the ECMA-48 default of one cell; extra
	// parameters after the first are ignored.
	{
		name:  "an omitted or extra cursor-forward parameter moves one cell",
		text:  "output\n❯" + nbsp + "hello\x1b[0Cworld\x1b[1;2Cagain\n",
		state: ComposerBusy,
		line:  "hello world again",
	},
	// A wide rune occupies two cells, so a cursor-column escape after it pads
	// from the display column, not the rune count.
	{
		name:  "a cursor-column escape after a wide rune pads the display cells",
		text:  "output\n❯" + nbsp + "中\x1b[7Gb\n",
		state: ComposerBusy,
		line:  "中  b",
	},
	// A tab advances to the next 8-column stop, so a cursor-column escape after
	// it pads from that stop.
	{
		name:  "a cursor-column escape after a tab pads from the tab stop",
		text:  "output\n❯" + nbsp + "a\t\x1b[10Gb\n",
		state: ComposerBusy,
		line:  "a\t b",
	},
	// ⚠️ Captured 2026-12-04 on pane 729: a busy session shows this hint while a
	// message is queued. It is a PLACEHOLDER, not a draft — reading it as text made
	// every delivery to that pane refuse with "did not type".
	{
		name:  "the queued-message placeholder is not a draft",
		text:  "output\n❯" + nbsp + "Press up to edit queued messages\n",
		state: ComposerEmpty,
	},
	// ⚠️ Negative: a draft that merely STARTS with the hint is a draft. The match
	// is whole-content equality, never a prefix.
	{
		name:  "a draft starting with the hint is still a draft",
		text:  "output\n❯" + nbsp + "Press up to edit queued messages please\n",
		state: ComposerBusy,
		line:  "Press up to edit queued messages please",
	},
	// ⚠️ The same hint drawn with an ASCII space instead of U+00A0 is still the
	// hint: composerContent strips exactly one padding character either way.
	{
		name:  "the ASCII-padded hint is also a placeholder",
		text:  "output\n❯ Press up to edit queued messages\n",
		state: ComposerEmpty,
	},
	// ⚠️ The live padding is a NON-BREAKING SPACE. Measured 2026-12-04 on a
	// deployed board: the composer line's bytes are `e2 9d af c2 a0 0a`.
	{
		name:  "an NBSP-padded empty composer is empty",
		text:  "some output\n❯" + nbsp + "\n",
		state: ComposerEmpty,
	},
	{
		name:  "an NBSP-padded typed line is busy with its content",
		text:  "some output\n❯" + nbsp + "hello world\n",
		state: ComposerBusy,
		line:  "hello world",
	},
	{
		name:  "an NBSP-padded space-only draft is busy",
		text:  "some output\n❯" + nbsp + " \n",
		state: ComposerBusy,
		line:  " ",
	},
	// ⚠️ A row at column 0 is NOT a continuation: the composer's own wrap is
	// indented, while a suggestion, footer or status row starts at column 0.
	{
		name: "a column-0 row below the composer is not part of the draft",
		text: "output\n❯" + nbsp + "hello world\n" +
			"some status row\n",
		state: ComposerBusy,
		line:  "hello world",
	},
	{
		name: "a column-0 row after a continuation is not part of the draft",
		text: "output\n❯" + nbsp + "Operator answer, via attention board: allow [abcdef @\n" +
			"  2026-12-04T10:18:41Z]\n" +
			"some status row\n",
		state: ComposerBusy,
		line:  "Operator answer, via attention board: allow [abcdef @2026-12-04T10:18:41Z]",
	},
	{
		name: "a wrapped draft is read whole, continuation row included",
		text: "output\n❯" + nbsp +
			"Operator answer, via attention board: switched — retrigger both [4ced919662cb7bfd89b20c8a70ffec64 @\n" +
			"  2026-12-04T10:18:41Z]\n" +
			"─────────────────────────────\n" +
			"  model ████\n",
		state: ComposerBusy,
		line: "Operator answer, via attention board: switched — retrigger both [" +
			"4ced919662cb7bfd89b20c8a70ffec64 @2026-12-04T10:18:41Z]",
	},
	// ⚠️ Captured 2026-12-06 with `get-text --escapes` on panes 12, 14 and 5: after
	// idle compaction Claude Code draws a predicted next prompt in the EMPTY
	// composer, faint (SGR 2). Read as plain text it was a "draft", and every board
	// answer to those panes was refused and its card reopened.
	{
		name: "a faint prompt suggestion is not a draft (pane 12)",
		text: "output\n\x1b[39m❯" + nbsp + "\x1b(B\x1b[0;2m/supervisor:goal-drive\x1b(B\x1b[0m\r\n" +
			"\x1b[2m─────────────────────────────\x1b[0m\n",
		state: ComposerEmpty,
	},
	{
		name: "a faint multi-word suggestion is not a draft (pane 14)",
		text: "output\n\x1b[39m❯" + nbsp + "\x1b(B\x1b[0;2mapprove\x1b(B\x1b[0m \x1b(B\x1b[0;2mRecord\x1b(B\x1b[0m " +
			"\x1b(B\x1b[0;2mBoth\x1b(B\x1b[0m \x1b(B\x1b[0;2mSC2\x1b(B\x1b[0m \x1b(B\x1b[0;2mBar\x1b(B\x1b[0m " +
			"\x1b(B\x1b[0;2mReads\x1b(B\x1b[0m\r\n",
		state: ComposerEmpty,
	},
	// ⚠️ Negative: the same escaped capture with NORMAL text is a human's draft and
	// must stay busy — only the faint attribute makes text a suggestion.
	{
		name:  "escaped normal-weight text is still a draft",
		text:  "output\n\x1b[39m❯" + nbsp + "\x1b(B\x1b[0mhello world\x1b(B\x1b[0m\r\n",
		state: ComposerBusy,
		line:  "hello world",
	},
	{
		name:  "typed text followed by a faint completion is the typed text",
		text:  "output\n\x1b[39m❯" + nbsp + "\x1b[0mhel\x1b[2mlo world\x1b[22m\n",
		state: ComposerBusy,
		line:  "hel",
	},
	{
		name:  "a truecolor 2 component is not faint",
		text:  "output\n❯" + nbsp + "\x1b[38;2;2;2;2mhello\x1b[0m\n",
		state: ComposerBusy,
		line:  "hello",
	},
	{
		name:  "an OSC hyperlink around a draft does not hide it",
		text:  "output\n❯" + nbsp + "\x1b]8;;https://x\x1b\\link\x1b]8;;\x07\n",
		state: ComposerBusy,
		line:  "link",
	},
	{
		name: "the composer above a six-line status panel is found",
		text: "output\n❯" + nbsp + "\n" +
			"─────────────────────────────\n" +
			"  deepseek-v4-flash-max[1m] ████\n" +
			"  ●● auto mode on · 5 background tasks\n" +
			"  \n" +
			"  ✻ main\n" +
			"  ◯ supervisor:fleet-sweep-read… waiting on 1 shell\n" +
			"  ◯ supervisor:fleet-round 06:49\n",
		state: ComposerEmpty,
	},
}

// TestObserveComposerText drives the parser with captured pane text rather than
// an injected ComposerState. The injection let a parser defect and its test pass
// together: the dialog state was asserted by the carrier while the parser that
// produces it was never exercised.
func TestObserveComposerText(t *testing.T) {
	for _, tc := range observeComposerCases {
		t.Run(tc.name, func(t *testing.T) {
			got := observeComposerText(tc.text)
			if got.State != tc.state {
				t.Fatalf("state = %q, want %q", got.State, tc.state)
			}
			if got.Line != tc.line {
				t.Fatalf("line = %q, want %q", got.Line, tc.line)
			}
		})
	}
}

// TestObserveComposerCursorColumn pins the cursor-column-escape defect: the Claude Code
// v2.1.357 TUI draws the composer's spaces as cursor-column escapes (`ESC[<n>G`)
// between words. Dropping the escapes concatenated the words, so a detached
// dtach delivery's own typed line never matched the composer it just typed.
func TestObserveComposerCursorColumn(t *testing.T) {
	const line = "Operator answer, via attention board: yes " +
		"[0f1e2d3c4b5a69788796a5b4c3d2e1f0 @ 2026-01-01T00:00:00Z]"
	obs := observeComposerText("output\n❯" + nbsp +
		"Operator\x1b[12Ganswer,\x1b[20Gvia\x1b[24Gattention\x1b[34Gboard:\x1b[41Gyes" +
		"\x1b[45G[0f1e2d3c4b5a69788796a5b4c3d2e1f0\x1b[79G@\x1b[81G2026-01-01T00:00:00Z]\n")
	if obs.State != ComposerBusy {
		t.Fatalf("state = %q, want %q", obs.State, ComposerBusy)
	}
	if obs.Line != line {
		t.Fatalf("line = %q, want %q", obs.Line, line)
	}
	if !composerHoldsLine(obs, line) {
		t.Fatalf("composerHoldsLine = false, want true — the delivery must recognise its own line")
	}
}

// TestObserveComposerLiveBound pins the keystroke gate. The state scan reaches 40
// rows, so a classification alone cannot authorise Enter: an echo of the
// carrier's own line further up the transcript would otherwise look like the
// live composer.
func TestObserveComposerLiveBound(t *testing.T) {
	panel := "─────────────────────────────\n" +
		"  model ████\n" +
		"  auto mode on · 5 background tasks\n" +
		"  ✻ main\n" +
		"  ◯ task one\n" +
		"  ◯ task two\n"

	t.Run("a composer above a six-row panel is live", func(t *testing.T) {
		obs := observeComposerText("output\n❯" + nbsp + "\n" + panel)
		if !obs.Live {
			t.Fatalf("live = false, want true")
		}
	})

	t.Run("a composer whose panel runs past the bound is not live", func(t *testing.T) {
		obs := observeComposerText("output\n❯" + nbsp + "\n" + panel +
			"  ◯ t3\n  ◯ t4\n  ◯ t5\n  ◯ t6\n  ◯ t7\n  ◯ t8\n  ◯ t9\n  ◯ t10\n  ◯ t11\n")
		if obs.Live {
			t.Fatalf("live = true, want false")
		}
	})

	t.Run("a composer with no rule under it is an echo, not live", func(t *testing.T) {
		obs := observeComposerText("output\n❯" + nbsp + "\n  transcript row\n  another row\n")
		if obs.Live {
			t.Fatalf("live = true, want false")
		}
	})

	t.Run("a composer with nothing drawn under it is not live either", func(t *testing.T) {
		// ⚠️ Fail-closed on purpose: a pane with no rule has not drawn its input
		// box, and a keystroke into it is refused rather than guessed at.
		obs := observeComposerText("output\n❯" + nbsp + "\n")
		if obs.Live {
			t.Fatalf("live = true, want false")
		}
	})

	t.Run("an echo of our own line twenty rows up is not live", func(t *testing.T) {
		echo := "output\n❯ Operator answer, via attention board: allow [abcdef]\n"
		obs := observeComposerText(echo + strings.Repeat("  transcript row\n", 20))
		if obs.State != ComposerBusy {
			t.Fatalf("state = %q, want busy", obs.State)
		}
		if obs.Live {
			t.Fatalf("live = true, want false")
		}
	})
}

// TestObserveComposerLiveBoundExcludesTheDraft pins the 2026-12-08 defect: the
// bound counted the composer's OWN wrapped rows as rows below the composer. A
// wake line is a whole Bash command and wraps to several rows, so with the status
// panel already at three to five the sum crossed the bound and the carrier
// refused every keystroke into exactly the panes it exists to type into — 356 of
// 370 refusals measured on the Fleet Manager's pane.
func TestObserveComposerLiveBoundExcludesTheDraft(t *testing.T) {
	// The Fleet Manager's status panel, captured from the live pane 2026-12-08.
	panel := "──────────────────────────────────────────────\n" +
		"  deepseek-v4-flash-max[1m] [███░░] 76% · 760k · 📁 private-personal · 🌿 master\n" +
		"  ⏵⏵ auto mode on · 2 background tasks · esc to interrupt · ← 4 agents\n" +
		"  ⏺ main\n" +
		"  ◯ supervisor:fleet-drive  waiting on 1 shell · since 12:14 AM\n"
	// The gate line the carrier typed into that pane, wrapped to six rows.
	draft := "❯ attention gate: 1130744a587b3e9a7c71ee0abf2915a2 (Every Progress-Stalled\n" +
		"  Flagged Row Runs in a Live Session or Carries a Named Reason) target=\"fleet\"\n" +
		"  class=\"approve\": Bash: cd /workspaces/claude-supervisor\n" +
		"  && for k in 045b8af1 4f0b1f82 7df5cdbf cf9456fb 9f23b011 4ba5b6a8 1d64f08a\n" +
		"  c9ca2af1 0bf2cbc3 85300 6c2b1a7e 3f9d0c14 88a1b2c3 5e6f7a8b 9c0d1e2f\n" +
		"  3a4b5c6d7e8f9012\n"

	t.Run("a six-row draft over a five-row panel is live", func(t *testing.T) {
		obs := observeComposerText("output\n" + draft + "\n" + panel)
		if obs.State != ComposerBusy {
			t.Fatalf("state = %q, want busy", obs.State)
		}
		if len(obs.Rows) != 6 {
			t.Fatalf("rows = %d, want 6", len(obs.Rows))
		}
		if !obs.Live {
			t.Fatalf("live = false, want true — five continuation rows plus a five-row " +
				"panel is ten rows below the glyph, and only the panel may count")
		}
	})

	t.Run("the same draft is still not live when the panel alone overflows", func(t *testing.T) {
		obs := observeComposerText("output\n" + draft + "\n" + panel +
			strings.Repeat("  ◯ another running task\n", 9))
		if obs.Live {
			t.Fatalf("live = true, want false — fourteen panel rows is past the bound")
		}
	})
}
