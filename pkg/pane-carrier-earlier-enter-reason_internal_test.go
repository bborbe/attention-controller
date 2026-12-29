// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ⚠️ "no Enter sent" makes the answer arm treat an attempt as a proven
// non-delivery, so a refusal after an earlier Enter must never carry it.
var _ = Describe("a refusal after an earlier Enter for the same line", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		card      = "aaaaaaaaaaaaaaaa"
		line      = "Operator answer, via attention board: allow [" + card + "]"
		socket    = "/tmp/a.sock"
	)

	refuse := func(pane, enterSent bool, guard *fakeAnswerGuard, enterErr error) string {
		ctx := context.Background()
		box := &sharedComposer{text: line}
		base := &fakePaneWriter{sessionTTY: map[string]string{sessionID: "/dev/ttys004"}}
		carrier := &paneCarrier{
			writer: &sharedPaneWriter{
				fakePaneWriter: base, boxes: map[int]*sharedComposer{7: box},
			},
			transcripts: &sharedTranscript{
				fakeTranscriptReader: &fakeTranscriptReader{},
				boxes:                map[string]*sharedComposer{sessionID: box},
			},
			intents:         &fakeSubmitIntents{enterErr: enterErr},
			submitWaitPolls: 1,
			submitAttempts:  1,
		}
		carrier.SetAnswerGuard(guard)
		delivery := &PaneDelivery{
			SessionID: sessionID, StoreItemID: card, PendingLine: line,
			HasPendingAt: true, PendingEnterSent: enterSent,
		}
		var verdict DeliveryVerdict
		var reason string
		if pane {
			verdict, reason = carrier.submit(ctx, delivery, 7, line, false)
		} else {
			carrier.writer = &sharedDtachWriter{
				fakeDtachWriter: &fakeDtachWriter{
					fakePaneWriter: base,
					sockets:        map[string]string{sessionID: socket},
					statuses:       map[string]string{sessionID: "idle"},
				},
				box: box,
			}
			verdict, reason = carrier.dtachSubmit(ctx, delivery, socket, line, false)
		}
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(box.enters).To(Equal(0))
		return reason
	}

	DescribeTable("names the earlier Enter when the answer no longer waits", func(pane bool) {
		reason := refuse(pane, true, &fakeAnswerGuard{waiting: false}, nil)
		Expect(reason).To(ContainSubstring("answer no longer waits for delivery"))
		Expect(reason).To(ContainSubstring("an earlier Enter was already sent"))
		Expect(reason).NotTo(ContainSubstring("no Enter sent"))
		// The card may hold a newer answer: it must not be marked as possibly sent.
		Expect(isUncertainDelivery(reason)).To(BeFalse())
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("is uncertain when the next Enter could not be recorded", func(pane bool) {
		reason := refuse(pane, true, &fakeAnswerGuard{waiting: true}, errors.New("banana"))
		Expect(reason).To(ContainSubstring("submit intent could not be recorded"))
		Expect(isUncertainDelivery(reason)).To(BeTrue())
	},
		Entry("pane", true),
		Entry("dtach", false),
	)

	DescribeTable("still says that no Enter was sent when there was none", func(pane bool) {
		Expect(refuse(pane, false, &fakeAnswerGuard{waiting: false}, nil)).
			To(ContainSubstring("no Enter sent"))
		Expect(refuse(pane, false, &fakeAnswerGuard{waiting: true}, errors.New("banana"))).
			To(ContainSubstring("no Enter sent"))
	},
		Entry("pane", true),
		Entry("dtach", false),
	)
})
