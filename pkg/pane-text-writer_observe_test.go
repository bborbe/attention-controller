// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "testing"

// TestObserveComposerText drives the parser with captured pane text rather than
// an injected ComposerState. The injection let a parser defect and its test pass
// together: the dialog state was asserted by the carrier while the parser that
// produces it was never exercised.
func TestObserveComposerText(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		state ComposerState
		line  string
	}{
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
			name:  "no composer near the bottom is unknown, never an old prompt",
			text:  "❯ an old echoed prompt\nline\nline\nline\nline\nline\nline\nline\nline\nline\n",
			state: ComposerUnknown,
		},
		{
			name:  "an unreadable pane draws no composer",
			text:  "just some output\n",
			state: ComposerUnknown,
		},
	}
	for _, tc := range cases {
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
