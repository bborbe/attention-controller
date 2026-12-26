// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeParkLiveness is a SessionLivenessChecker with one fixed verdict.
//
// ⚠️ A local fake, not mocks.SessionLivenessChecker: this file is in package
// `pkg`, and the mocks package imports `pkg` — using it here is an import cycle.
type fakeParkLiveness struct{ live bool }

func (f fakeParkLiveness) IsLive(_ context.Context, _ string) bool { return f.live }

func (f fakeParkLiveness) Liveness(ctx context.Context, sessionID string) SessionLiveness {
	if f.IsLive(ctx, sessionID) {
		return LiveSessionLiveness
	}
	return ExitedSessionLiveness
}

// newOrphanParkItem seeds one open `park:<sid8>` card — the shape the wake job's
// re-post mints: a cron producer, an `ack` mechanism, a `park:` dedup key and a
// `session:` liveness ref.
func newOrphanParkItem(
	ctx context.Context,
	store AttentionStore,
	producerID, dedupKey string,
	livenessRef LivenessRef,
) *Item {
	item, err := store.Push(ctx, PushRequest{
		ProducerID:      ProducerID(producerID),
		ProducerKind:    CronProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     livenessRef,
		DedupKey:        DedupKey(dedupKey),
		InterruptClass:  "pick",
		Risk:            DecisionRisk,
		Payload:         "parked on a prompt in its own pane",
		AnswerMechanism: AckAnswerMechanism,
	})
	Expect(err).To(BeNil())
	return item
}

// newOrphanParkJob builds a wake job whose only wired extra is the liveness
// checker the reaper reads. No transcript source is attached, so the store arm
// is the only one that runs — the retract leg, which is what an earlier
// mechanism relied on, is out of the picture entirely.
func newOrphanParkJob(
	store AttentionStore,
	ledger SessionLedgerStore,
	options ...ManagerWakeOption,
) ManagerWakeJob {
	return NewManagerWakeJob(
		store, ledger, fakeProvenance{}, &fakeCarrier{verdict: DeliveryOK},
		fakeNotifier{}, &fakeClock{now: libtime.NewCurrentDateTime().Now()}, &fakeSink{},
		options...,
	)
}

var _ = Describe("manager wake job orphaned park reaper", func() {
	It("closes an open park card whose session is not live (SC1)", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newOrphanParkItem(ctx, store, "dead-1", "park:dead-1", "session:dead-1")

		liveness := fakeParkLiveness{live: false}
		job := newOrphanParkJob(store, ledger, WithManagerWakeLiveness(liveness))

		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
		// The empty arm: this is the producer retract, never an acknowledgement.
		Expect(got.AnsweredBy).To(BeEmpty())
	})

	It("leaves a park card whose session is live open and unanswered (SC3)", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newOrphanParkItem(ctx, store, "live-1", "park:live-1", "session:live-1")

		liveness := fakeParkLiveness{live: true}
		job := newOrphanParkJob(store, ledger, WithManagerWakeLiveness(liveness))

		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})

	It("closes nothing when no liveness checker is wired (SC2a)", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newOrphanParkItem(ctx, store, "dead-2", "park:dead-2", "session:dead-2")

		// No WithManagerWakeLiveness: the reaper is disabled, which is the
		// behaviour every spec built before this change keeps.
		job := newOrphanParkJob(store, ledger)

		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})

	It("leaves a park card whose LivenessRef names no session open (SC2b)", func() {
		ctx := context.Background()
		store, _ := newWakeSpecStore(ctx)
		// The store's Push REJECTS an empty or valueless ref, so the malformed
		// shape cannot be written through it. It is reachable for an item written
		// before that validation, so the guard is exercised at the pass level: a
		// REAL open park card, with its ref cleared in the pass's own snapshot.
		seeded := newOrphanParkItem(ctx, store, "dead-3", "park:dead-3", "session:dead-3")

		cleared := *seeded
		cleared.LivenessRef = ""
		pass := &wakePass{
			job:   &managerWakeJob{store: store, liveness: fakeParkLiveness{live: false}},
			ctx:   ctx,
			items: Items{cleared},
		}
		pass.reapOrphanedParkCards()

		// A guard that read "no session" as "dead" would have closed the real
		// card through CloseIfOpen, and this assertion is what catches it.
		got, err := store.Get(ctx, seeded.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})

	It("closes nothing under the AlwaysLive checker (SC2c)", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newOrphanParkItem(ctx, store, "dead-4", "park:dead-4", "session:dead-4")

		job := newOrphanParkJob(
			store, ledger, WithManagerWakeLiveness(NewAlwaysLiveSessionLivenessChecker()),
		)

		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})

	It("leaves a non-park card whose session is dead open", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)

		liveness := fakeParkLiveness{live: false}
		job := newOrphanParkJob(store, ledger, WithManagerWakeLiveness(liveness))

		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})

	It("retires a held park card whose delivery attempt expired", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "aaaaaaaa-1111-4000-8000-000000000001", ProducerKind: CronProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     "session:aaaaaaaa-1111-4000-8000-000000000001", DedupKey: "park:held-1",
			InterruptClass: "pick", Risk: DecisionRisk,
			Payload: "parked", AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: TextAnswerKind, Value: "y"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttempt(
			ctx,
			item.ItemID,
			"pane-carrier",
			ExpiredOutcome,
			"aaaaaaaa-1111-4000-8000-000000000001",
		)
		Expect(err).To(BeNil())

		job := newOrphanParkJob(store, ledger)
		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(ClosedState))
	})

	It("leaves a held park card open while its delivery attempt is retried", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "bbbbbbbb-2222-4000-8000-000000000002", ProducerKind: CronProducerKind,
			ProvenanceClass: ExplicitProvenanceClass,
			LivenessRef:     "session:bbbbbbbb-2222-4000-8000-000000000002", DedupKey: "park:held-2",
			InterruptClass: "pick", Risk: DecisionRisk,
			Payload: "parked", AnswerMechanism: MessageAnswerMechanism,
		})
		Expect(err).To(BeNil())
		_, err = store.Answer(
			ctx, item.ItemID, "attention-board", "", "",
			&Answer{Kind: TextAnswerKind, Value: "y"}, nil, nil,
		)
		Expect(err).To(BeNil())
		_, err = store.RecordAttempt(
			ctx,
			item.ItemID,
			"pane-carrier",
			RetriedOutcome,
			"bbbbbbbb-2222-4000-8000-000000000002",
		)
		Expect(err).To(BeNil())

		job := newOrphanParkJob(store, ledger)
		Expect(job.WakeOnce(ctx)).To(Succeed())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(OpenState))
	})
})
