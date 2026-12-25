// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The recognition fault: a dtach capture holds the answer line alone and
// complete in the composer, yet composerHoldsLine answers false and the carrier
// refuses Enter with "composer holds other text". The line is 109 characters and
// fits one row at 200 columns; the capture pty falls back to 50x200 because
// TIOCGWINSZ on the session's tty reads 0x0.
//
// Each spec reproduces a recognition shape from an INVENTED screen: the live
// capture is not available, so the shapes are the candidates the goal manager
// named — trailing non-breaking-space padding and an indented hint row absorbed
// into the draft.
var _ = Describe("pane carrier dtach composer recognition", func() {
	const (
		rule   = "\x1b[38;2;62;99;221m────────────────────────\x1b[m\r\r\n"
		status = "  Haiku 5.5 [░░░] 8% · 77k · 📁 tmp\r\r\n" +
			"  ⏵⏵ auto mode on (shift+tab to cycle)\r\r\n"
		prefix = "\x1b[H\x1b[J\r\r\n"
	)
	// The 109-character answer line: deliverPrefix + answer + marker.
	line := "Operator answer, via attention board: TEST Option A [" +
		"abcdef0123456789abcdef0123456789 @ 2026-12-24T14:47:08Z]"

	It("is the 109-character one-row answer line the live screen showed", func() {
		Expect(len(line)).To(Equal(109))
	})

	It("recognises the answer line in one row (control)", func() {
		screen := prefix + "❯\u00a0" + line + "\r\r\n" + rule + status
		obs := observeComposerText(screen)
		Expect(obs.State).To(Equal(ComposerBusy))
		Expect(obs.Live).To(BeTrue())
		Expect(composerHoldsLine(obs, line)).To(BeTrue())
	})

	It("recognises the answer line padded with non-breaking spaces", func() {
		screen := prefix + "❯\u00a0" + line + "\u00a0\u00a0\u00a0\r\r\n" + rule + status
		obs := observeComposerText(screen)
		Expect(obs.State).To(Equal(ComposerBusy))
		Expect(obs.Live).To(BeTrue())
		Expect(composerHoldsLine(obs, line)).To(BeTrue(),
			"non-breaking-space padding is the TUI's own padding, not a draft")
	})

	It("recognises the answer line with an indented hint row under it", func() {
		screen := prefix + "❯\u00a0" + line + "\r\r\n" +
			"  ⏵⏵ auto mode on (shift+tab to cycle)\r\r\n" + rule + status
		obs := observeComposerText(screen)
		Expect(obs.State).To(Equal(ComposerBusy))
		Expect(obs.Live).To(BeTrue())
		Expect(composerHoldsLine(obs, line)).To(BeTrue(),
			"a hint row is not a continuation of the draft")
	})
})
