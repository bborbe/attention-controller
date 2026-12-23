// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// recordingFullPayloadTierer implements both tierer interfaces so a spec can
// tell which path the store chose.
type recordingFullPayloadTierer struct {
	tier        string
	cappedCalls int
	fullCalls   int
}

func (r *recordingFullPayloadTierer) ClassifyPayload(context.Context, string) (string, error) {
	r.cappedCalls++
	return r.tier, nil
}

func (r *recordingFullPayloadTierer) ClassifyFullPayload(
	context.Context,
	string,
) (string, error) {
	r.fullCalls++
	return r.tier, nil
}

var _ FullPayloadPermissionTierer = (*recordingFullPayloadTierer)(nil)

var _ = Describe("permission-tier full-text payload selection", func() {
	cutPayload := func() Payload {
		return Payload("Bash: " + strings.Repeat("a", 2000))
	}

	DescribeTable("chooses the text the classifier rates",
		func(request PushRequest, wantPayload Payload, wantFull bool, wantOK bool) {
			payload, full, ok := permissionTierPayload(request)
			Expect(ok).To(Equal(wantOK))
			Expect(full).To(Equal(wantFull))
			if wantOK {
				Expect(payload).To(Equal(wantPayload))
			}
		},
		Entry("no full payload keeps today's capped call",
			PushRequest{Payload: cutPayload()}, cutPayload(), false, true),
		Entry("a short payload keeps today's capped call even with a full payload",
			PushRequest{Payload: "Bash: git status", fullPayload: Payload("Bash: git status")},
			Payload("Bash: git status"), false, true),
		Entry(
			"a cut payload with a matching full payload takes the full-text path",
			PushRequest{
				Payload:     cutPayload(),
				fullPayload: Payload("Bash: " + strings.Repeat("a", 2400)),
			},
			Payload("Bash: "+strings.Repeat("a", 2400)),
			true,
			true,
		),
		Entry(
			"a full payload that does not start with the stored payload fails closed",
			PushRequest{
				Payload:     cutPayload(),
				fullPayload: Payload("Bash: " + strings.Repeat("b", 2400)),
			},
			Payload(""),
			false,
			false,
		),
		Entry(
			"a full payload already at the producer's 4,000-rune cut fails closed",
			PushRequest{
				Payload:     cutPayload(),
				fullPayload: Payload("Bash: " + strings.Repeat("a", 3994)),
			},
			Payload(""),
			false,
			false,
		),
	)

	It("sends a stored payload that is not the start of the full text to the operator", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		tierer := &recordingFullPayloadTierer{tier: RoutineBashTierManager}
		store := NewAttentionStore(
			db,
			NewItemIDGenerator(),
			alwaysLiveChecker{},
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			WithOwnerTier(goalOwner{
				target: "goal:Some Goal",
				ok:     true,
				reason: RoutingReasonResolved,
			}),
			WithPermissionTier(tierer),
		)

		item, err := store.Push(ctx, PushRequest{
			ProducerID:      "worker-1",
			ProducerKind:    SessionProducerKind,
			LivenessRef:     LivenessRef("owner:worker-1"),
			DedupKey:        DedupKey("full-text-mismatch"),
			InterruptClass:  ApproveInterruptClass,
			Payload:         cutPayload(),
			AnswerMechanism: PermissionAnswerMechanism,
			fullPayload:     Payload("Bash: " + strings.Repeat("b", 2400)),
		})
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(OperatorTarget),
			"a full text that does not start with the stored payload must keep the operator")
		Expect(item.RoutingReason).To(Equal(RoutingReasonPermissionTierNotManager))
		Expect(tierer.fullCalls).To(Equal(0), "the mismatched full text must not be classified")
		Expect(tierer.cappedCalls).To(Equal(0), "the cut payload must not be classified either")
	})
})
