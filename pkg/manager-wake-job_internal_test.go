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
	"io"
	stdtime "time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fakeLiveness struct{}

func (fakeLiveness) IsLive(ctx context.Context, sessionID string) bool { return true }

func (fakeLiveness) Liveness(_ context.Context, _ string) SessionLiveness {
	return LiveSessionLiveness
}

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

func (f *fakeLedger) ListJSON(
	ctx context.Context,
	w io.Writer,
	join SessionIDSet,
) error {
	return nil
}

func (f *fakeLedger) ListJSONIdentity(ctx context.Context, w io.Writer, join SessionIDSet) error {
	return nil
}

func (f *fakeLedger) ListJSONTick(ctx context.Context, w io.Writer, join SessionIDSet) error {
	return nil
}

// fakeDelivery is one call the fake carrier received: the line it was asked to
// type and the pending marker the delivery arrived carrying.
type fakeDelivery struct {
	line    string
	pending string
}

type fakeCarrier struct {
	verdict DeliveryVerdict
	// deliveries is every attempt the job made, in order. It is what proves the
	// job rebuilt the pending marker from the wake record rather than starting
	// from a blank delivery.
	deliveries []fakeDelivery
}

func (f *fakeCarrier) TypeIntoPane(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	f.deliveries = append(f.deliveries, fakeDelivery{line: text, pending: delivery.PendingLine})
	// Emulate the real carrier: it records the intent BEFORE the text goes in and
	// leaves the marker set when the submit cannot be proven.
	if f.verdict == DeliveryRetry {
		delivery.PendingLine = text
	}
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
			WithOwnerTier(NewOwnerTier(ledger, fakeSubjectScope{}, sessionRecordsFrom(
				SessionRecord{
					SessionID: "mgr-1",
					Role:      ManagerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
				SessionRecord{
					SessionID: "w-1",
					Role:      WorkerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
			))),
			WithPermissionTier(managerTierInternal()),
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

// MF3: an uncertain send is not replayed. The attempt's line goes on the wake
// record, so the next attempt rebuilds the pending marker instead of starting
// from a blank delivery — which for a bare send is the only thing that can prove
// the line already landed.
var _ = Describe("manager wake job uncertain send", func() {
	It("carries the recorded line into the next attempt", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		_ = newWakeSpecItem(ctx, store)
		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryRetry}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		// The first pass only opens the batch; the window must elapse before a
		// pass attempts delivery.
		Expect(job.WakeOnce(ctx)).To(Succeed())
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(carrier.deliveries).To(HaveLen(1))
		Expect(carrier.deliveries[0].pending).To(BeEmpty())

		// The retry waits out the window, then attempts again. A fresh delivery is
		// built every time, so a non-empty marker here can only come from the wake
		// record.
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(carrier.deliveries).To(HaveLen(2))
		Expect(carrier.deliveries[1].pending).To(Equal(carrier.deliveries[0].line))
	})
})

// newWakeSpecStore builds the one-manager/one-worker store the two defect specs
// share: an item pushed by w-1 resolves to `goal:Goal mgr-1`, so it is kept for
// mgr-1 and a wake would be typed for it.
func newWakeSpecStore(ctx context.Context) (AttentionStore, SessionLedgerStore) {
	ledger := &fakeLedger{entries: SessionLedgerEntries{
		{SessionID: "mgr-1", Role: "manager"},
		{SessionID: "w-1", Role: "agent", SpawnerSessionID: "mgr-1"},
	}}
	db, err := libboltkv.OpenTemp(ctx)
	Expect(err).To(BeNil())
	DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
	store := NewAttentionStore(
		db, NewItemIDGenerator(), fakeLiveness{},
		libtime.NewCurrentDateTime(), libtime.Duration(15*60*1e9),
		WithOwnerTier(NewOwnerTier(ledger, fakeSubjectScope{}, sessionRecordsFrom(
			SessionRecord{
				SessionID: "mgr-1",
				Role:      ManagerSessionRecordRole,
				Owner:     "goal:Goal mgr-1",
			},
			SessionRecord{
				SessionID: "w-1",
				Role:      WorkerSessionRecordRole,
				Owner:     "goal:Goal mgr-1",
			},
		))),
		WithPermissionTier(managerTierInternal()),
	)
	return store, ledger
}

func newWakeSpecItem(ctx context.Context, store AttentionStore) *Item {
	item, err := store.Push(ctx, PushRequest{
		ProducerID: "w-1", ProducerKind: SessionProducerKind,
		LivenessRef: "session:w-1", DedupKey: "gate-1",
		InterruptClass: "permission", Payload: "Bash: deploy prod?",
		AnswerMechanism: PermissionAnswerMechanism,
	})
	Expect(err).To(BeNil())
	return item
}

// SC5 (defect 1): a held card — open with `answered_at` set — is neither kept
// (so no wake is typed) nor returned by the store drain.
var _ = Describe("manager wake job held card", func() {
	It("emits nothing and drains nothing for a card answered but not delivered", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)

		_, err := store.Answer(ctx, item.ItemID, "operator", "", "", nil, nil, nil)
		Expect(err).To(BeNil())
		held, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(heldCard(*held)).To(BeTrue())

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryOK}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(sink.emissions).To(BeEmpty())

		Expect(store.PutPendingWake(ctx, "mgr-1", item.ItemID, clock.Now())).To(Succeed())
		drained, err := store.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(drained).To(BeEmpty())
	})
})

// SC5 (defect 2): a wake the store has drained is delivered. The in-memory batch
// must not write the record again, or the next turn boundary returns the same
// item a second time.
var _ = Describe("manager wake job repeated drain", func() {
	It("does not return a wake the store has already drained", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)
		Expect(item.ItemID).NotTo(BeEmpty())

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryRetry}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		// Pass 1 enqueues; the window has not closed, so nothing is attempted.
		Expect(job.WakeOnce(ctx)).To(Succeed())
		// Pass 2 attempts, is deferred, and persists the pending record.
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())

		first, err := store.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(first).To(HaveLen(1))
		Expect(first[0].ItemID).To(Equal(item.ItemID))

		// Pass 3 re-attempts the still-deferred batch. It must NOT re-persist the
		// record the drain just delivered, so the second drain is empty.
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())

		second, err := store.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(second).To(BeEmpty())
	})
})

// SC2 (closed half): a card closed between its entry and the next emission
// wakes nobody, on either carrier.
var _ = Describe("manager wake job closed card", func() {
	It("emits nothing and drains nothing for a card closed before emission", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryOK}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		// Entry, then close before the window closes.
		Expect(job.WakeOnce(ctx)).To(Succeed())
		_, err := store.Close(ctx, item.ItemID, "", nil)
		Expect(err).To(BeNil())

		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(sink.emissions).To(BeEmpty())

		Expect(store.PutPendingWake(ctx, "mgr-1", item.ItemID, clock.Now())).To(Succeed())
		drained, err := store.DrainPendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(drained).To(BeEmpty())
	})
})

// SC3: the cap stops emissions on the typed carrier, across a simulated restart.
var _ = Describe("manager wake job wake cap", func() {
	It("stops at the cap on the typed carrier and across a restart", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryOK}
		sink := &fakeSink{}
		newJob := func() ManagerWakeJob {
			return NewManagerWakeJob(
				store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
				WithManagerWakeGoalScope(fakeSubjectScope{}),
			)
		}
		job := newJob()

		// Each round: move past the re-emit window so the entry is stale, enqueue
		// it, then close the batch window so it is typed.
		typeOnce := func() {
			clock.advance(stdtime.Duration(ManagerWakeReemitAfter + ManagerWakeBatchWindow))
			Expect(job.WakeOnce(ctx)).To(Succeed())
			clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
			Expect(job.WakeOnce(ctx)).To(Succeed())
		}
		for i := 0; i < WakeBudgetCap+2; i++ {
			typeOnce()
		}
		Expect(sink.emissions).To(HaveLen(WakeBudgetCap))
		Expect(sink.emissions[0].ItemIDs).To(ConsistOf(item.ItemID))

		// A restart forgets the in-memory set but not the durable budget.
		job = newJob()
		typeOnce()
		Expect(sink.emissions).To(HaveLen(WakeBudgetCap))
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

func (managerAwareScope) IsManagerOf(session string, target Target) (bool, bool) {
	return session == "mgr-1" && target == Target("goal:Goal mgr-1"), true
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
			WithOwnerTier(NewOwnerTier(ledger, managerAwareScope{}, sessionRecordsFrom(
				SessionRecord{
					SessionID: "mgr-1",
					Role:      ManagerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
				SessionRecord{
					SessionID: "w-1",
					Role:      WorkerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
			))),
			WithPermissionTier(managerTierInternal()),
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
			WithOwnerTier(NewOwnerTier(ledger, managerAwareScope{}, sessionRecordsFrom(
				SessionRecord{
					SessionID: "mgr-1",
					Role:      ManagerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
				SessionRecord{
					SessionID: "w-1",
					Role:      WorkerSessionRecordRole,
					Owner:     "goal:Goal mgr-1",
				},
			))),
			WithPermissionTier(managerTierInternal()),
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

// SC12 and SC11's ambiguous-send rule, on one build carrying both sides: an
// uncertain send through the shared sender is counted against the wake budget
// exactly as this task defines it — reserved before the send, the unrecorded
// outcome stays spent, never refunded, never retyped as if it had never been sent.
//
// The composer half of SC12 ("the line is not left unsubmitted in the manager's
// composer") is the shared sender's own surface and is asserted there:
// pkg/pane-carrier_internal_test.go "reports the delivery uncertain and leaves the
// text exactly as it is".
//
// The `no-bare-error-call` rule flags `Expect(job.WakeOnce(ctx)).To(Succeed())`
// below; it is the file's own idiom and the assertion IS the error check — the
// rule reads the call's single error return as discarded.
var _ = Describe("manager wake job uncertain send budget", func() {
	It("keeps the allowance of an uncertain send and records the line it typed", func() {
		ctx := context.Background()
		store, ledger := newWakeSpecStore(ctx)
		item := newWakeSpecItem(ctx, store)

		clock := &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier := &fakeCarrier{verdict: DeliveryRetry}
		sink := &fakeSink{}
		job := NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, sink,
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)

		// The first pass only opens the batch; the window must elapse before a pass
		// attempts delivery and meets the ambiguous answer.
		Expect(job.WakeOnce(ctx)).To(Succeed())
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
		Expect(carrier.deliveries).To(HaveLen(1))

		// ⚠️ The allowance is SPENT. Only cap-1 are still available, so a refund
		// here would be the defect: an uncertain send counted as if it had never
		// been sent.
		for i := 0; i < WakeBudgetCap-1; i++ {
			granted, err := store.ReserveWake(
				ctx, item.ItemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
			)
			Expect(err).To(BeNil())
			Expect(granted).To(BeTrue())
		}
		granted, err := store.ReserveWake(
			ctx, item.ItemID, "mgr-1", WakeCarrierTypedLine, "open", clock.Now(),
		)
		Expect(err).To(BeNil())
		Expect(granted).To(BeFalse(), "the uncertain send's allowance was refunded")

		// And the line it typed is on record, so the next attempt proves it rather
		// than typing it again.
		line, ok, err := store.WakeReplayLine(ctx, item.ItemID, "mgr-1")
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(line).To(Equal(carrier.deliveries[0].line))
	})
})

var _ = Describe("manager wake job busy session", func() {
	var (
		ctx     context.Context
		store   AttentionStore
		item    Item
		clock   *fakeClock
		carrier *fakeCarrier
		job     ManagerWakeJob
	)

	BeforeEach(func() {
		ctx = context.Background()
		var ledger SessionLedgerStore
		store, ledger = newWakeSpecStore(ctx)
		item = *newWakeSpecItem(ctx, store)
		clock = &fakeClock{now: libtime.NewCurrentDateTime().Now()}
		carrier = &fakeCarrier{verdict: DeliveryBusy}
		job = NewManagerWakeJob(
			store, ledger, fakeProvenance{}, carrier, fakeNotifier{}, clock, &fakeSink{},
			WithManagerWakeGoalScope(fakeSubjectScope{}),
		)
		// The first pass only opens the batch.
		Expect(job.WakeOnce(ctx)).To(Succeed())
	})

	pass := func() {
		clock.advance(stdtime.Duration(ManagerWakeBatchWindow))
		Expect(job.WakeOnce(ctx)).To(Succeed())
	}

	It("spends no wake allowance and delivers once the session is free", func() {
		// More busy passes than the whole allowance.
		for i := 0; i < WakeBudgetCap+2; i++ {
			pass()
		}
		Expect(carrier.deliveries).To(HaveLen(WakeBudgetCap + 2))

		carrier.verdict = DeliveryOK
		pass()
		Expect(carrier.deliveries).To(HaveLen(WakeBudgetCap + 3))
		owed, err := store.PendingWakes(ctx, "mgr-1")
		Expect(err).To(BeNil())
		Expect(owed).To(BeEmpty())
	})

	It("keeps the line an earlier attempt could not prove", func() {
		carrier.verdict = DeliveryRetry
		pass()
		typed := carrier.deliveries[0].line

		carrier.verdict = DeliveryBusy
		pass()
		line, ok, err := store.WakeReplayLine(ctx, item.ItemID, "mgr-1")
		Expect(err).To(BeNil())
		Expect(ok).To(BeTrue())
		Expect(line).To(Equal(typed))
	})
})
