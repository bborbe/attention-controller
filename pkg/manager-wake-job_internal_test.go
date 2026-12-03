// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// An INTERNAL test, deliberately: the claim is that a deferred wake survives the
// in-memory batch, and clearing that batch means reaching `wakePass.pending`,
// which is unexported. An external `pkg_test` spec cannot, and building a fresh
// job proves nothing — it re-derives the wake from `Store.Read`.

import (
	"context"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fakeLiveness struct{}

func (fakeLiveness) IsLive(ctx context.Context, sessionID string) bool { return true }

type fakeProvenance struct{}

// ⚠️ make(), not Provenances{} — the latter is a NIL map, and the pass writes
// into what this returns, so a nil one panics.
func (fakeProvenance) Resolve(ctx context.Context, items Items) Provenances {
	return make(Provenances)
}

type fakeNotifier struct{}

func (fakeNotifier) Notify() {}

func (fakeNotifier) Generation() uint64 { return 0 }

func (fakeNotifier) Subscribe() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}

type fakeSink struct{ emissions []ManagerWakeEmission }

func (f *fakeSink) Append(ctx context.Context, emission ManagerWakeEmission) error {
	f.emissions = append(f.emissions, emission)
	return nil
}

// fakeSubjectScope resolves one manager to a goal, so the structural owner of
// its worker's card is that manager. Every other session resolves nothing and
// falls through to the spawn edge.
type fakeSubjectScope struct{}

func (fakeSubjectScope) Subject(session string) (string, string, bool) {
	if session == "mgr-1" {
		return "Goal mgr-1", "", true
	}
	return "", "", false
}

func (fakeSubjectScope) Foreign(_, _ string) (string, bool, bool) {
	return "", false, false
}

func (fakeSubjectScope) SessionResolved(_ string) bool { return true }

func (fakeSubjectScope) GoalOwner(_ string) (string, bool) { return "", false }

func (fakeSubjectScope) TopicOf(_ string) (string, bool) { return "", false }

type fakeLedger struct{ entries SessionLedgerEntries }

func (f *fakeLedger) Post(ctx context.Context, entry SessionLedgerEntry) error { return nil }

func (f *fakeLedger) Import(ctx context.Context, e SessionLedgerEntries) (int, error) {
	return len(e), nil
}

func (f *fakeLedger) Patch(
	ctx context.Context,
	sessionID string,
	patch SessionLedgerPatch,
) (SessionLedgerEntry, bool, error) {
	return SessionLedgerEntry{}, false, nil
}

func (f *fakeLedger) Get(
	ctx context.Context,
	sessionID string,
) (SessionLedgerEntry, bool, error) {
	return SessionLedgerEntry{}, false, nil
}

func (f *fakeLedger) List(ctx context.Context) (SessionLedgerEntries, error) {
	return f.entries, nil
}

func (f *fakeLedger) ListJSON(ctx context.Context) ([]byte, error) { return nil, nil }

type fakeCarrier struct{ verdict DeliveryVerdict }

func (f *fakeCarrier) TypeIntoPane(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	return f.verdict, "spec"
}

type fakeClock struct{ now libtime.DateTime }

func (f *fakeClock) Now() libtime.DateTime { return f.now }

func (f *fakeClock) advance(d stdtime.Duration) { f.now = f.now.Add(libtime.Duration(d)) }

var _ = Describe("manager wake job pending record", func() {
	It("keeps a deferred wake in the store, so it survives the in-memory batch", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		// ⚠️ The store carries an owner resolver and the item is a PERMISSION gate:
		// the wake job now routes on the item's stored `target`, so an item pushed
		// without a resolver stores `operator` (the fail-open default) and is
		// correctly typed to no manager at all — which would make this spec pass for
		// the wrong reason. With the resolver attached the target is the goal, and
		// the spec still exercises what it exists for: the deferred wake survives
		// the in-memory batch.
		ledger := &fakeLedger{entries: SessionLedgerEntries{
			{SessionID: "mgr-1", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-1"},
		}}
		store := NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			libtime.NewCurrentDateTime(), libtime.Duration(15*60*1e9),
			WithOwnerTier(NewOwnerTier(ledger, fakeSubjectScope{})),
		)
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "w-1", ProducerKind: SessionProducerKind,
			LivenessRef: "session:w-1", DedupKey: "gate-1",
			InterruptClass: "permission", Payload: "Bash: deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(Target("goal:Goal mgr-1")))

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryRetry}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		Expect(job.WakeOnce(ctx)).To(Succeed())
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(sink.emissions).To(BeEmpty())

		owed, err := store.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(owed).To(HaveLen(1))
		Expect(owed[0].ItemID).To(Equal(item.ItemID))

		// Clear the in-memory batch — what a controller restart does. An EMPTY
		// map, not nil: `enqueue` writes into it, and a nil one panics.
		concrete, ok := job.(*managerWakeJob)
		Expect(ok).To(BeTrue())
		concrete.pending = map[string]map[string]*managerWakeBatch{}
		carrier.verdict = DeliveryOK
		Expect(job.WakeOnce(ctx)).To(Succeed())

		drained, err := store.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(drained).To(HaveLen(1))
		Expect(drained[0].ItemID).To(Equal(item.ItemID))
	})
})

// managerAwareScope is the vault for the own-tier wake specs: it resolves the
// goal manager's subject and answers IsManagerOf, so a manager's own card is
// lifted while a worker's card is not.
type managerAwareScope struct{}

func (managerAwareScope) Subject(session string) (string, string, bool) {
	if session == "mgr-1" {
		return "Goal mgr-1", "", true
	}
	return "", "", false
}

func (managerAwareScope) Foreign(_, _ string) (string, bool, bool) { return "", false, false }

func (managerAwareScope) SessionResolved(_ string) bool { return true }

func (managerAwareScope) GoalOwner(_ string) (string, bool) { return "", false }

func (managerAwareScope) TopicOf(_ string) (string, bool) { return "", false }

func (managerAwareScope) IsManagerOf(session string, target Target) bool {
	return session == "mgr-1" && target == Target("goal:Goal mgr-1")
}

var _ = Describe("manager wake pass and the own-tier lift", func() {
	newJob := func(
		store AttentionStore,
		ledger *fakeLedger,
		clock *fakeClock,
		sink *fakeSink,
	) ManagerWakeJob {
		return NewManagerWakeJob(
			store, ledger, fakeProvenance{},
			&fakeCarrier{verdict: DeliveryOK},
			fakeNotifier{},
			clock,
			sink,
			WithManagerWakeGoalScope(managerAwareScope{}),
		)
	}

	It("keeps a worker's card for the goal manager through a real wake pass", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		ledger := &fakeLedger{entries: SessionLedgerEntries{
			{SessionID: "mgr-1", Role: "manager"},
			{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-1"},
		}}
		sink := &fakeSink{}
		store := NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			libtime.NewCurrentDateTime(), libtime.Duration(15*60*1e9),
			WithOwnerTier(NewOwnerTier(ledger, managerAwareScope{})),
		)
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "w-1", ProducerKind: SessionProducerKind,
			LivenessRef: "session:w-1", DedupKey: "gate-1",
			InterruptClass: "permission", Payload: "Bash: deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		Expect(item.Target).To(Equal(Target("goal:Goal mgr-1")))

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		job := newJob(store, ledger, clock, sink)
		concrete, ok := job.(*managerWakeJob)
		Expect(ok).To(BeTrue())
		pass, err := concrete.newPass(ctx)
		Expect(err).To(BeNil())
		Expect(pass.keeps("mgr-1", *item)).To(BeTrue(),
			"the wake pass must keep a worker's card for the goal manager")
		Expect(job.WakeOnce(ctx)).To(Succeed())
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		woken := false
		for _, emission := range sink.emissions {
			if emission.ManagerSession == "mgr-1" {
				woken = true
				Expect(emission.ItemIDs).To(ContainElement(item.ItemID))
			}
		}
		Expect(woken).To(BeTrue(), "the goal manager must be woken for the worker's card")
	})

	It("does not wake the manager for its own lifted card", func() {
		ctx := context.Background()
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })

		ledger := &fakeLedger{entries: SessionLedgerEntries{
			{SessionID: "mgr-1", Role: "manager"},
		}}
		sink := &fakeSink{}
		store := NewAttentionStore(
			db, NewItemIDGenerator(), fakeLiveness{},
			libtime.NewCurrentDateTime(), libtime.Duration(15*60*1e9),
			WithOwnerTier(NewOwnerTier(ledger, managerAwareScope{})),
		)
		item, err := store.Push(ctx, PushRequest{
			ProducerID: "mgr-1", ProducerKind: SessionProducerKind,
			LivenessRef: "session:mgr-1", DedupKey: "gate-1",
			InterruptClass: "permission", Payload: "Bash: deploy prod?",
			AnswerMechanism: PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		Expect(
			item.Target,
		).To(Equal(FleetTarget), "the manager's own card is lifted off its own tier")

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		job := newJob(store, ledger, clock, sink)
		Expect(job.WakeOnce(ctx)).To(Succeed())
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		for _, emission := range sink.emissions {
			Expect(emission.ManagerSession).ToNot(Equal("mgr-1"),
				"the manager's own card is not a wake for it")
		}
	})
})
