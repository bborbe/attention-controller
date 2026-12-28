// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// fleetResolvingProducer is a producer with no live session — a cron job, a
// dark-factory run, a k8s agent. `resolveTarget` sends that class to the fleet.
const fleetResolvingProducer = "nuke-watcher"

// An `approve`/`pick`/`ack` card that resolves to the fleet has no answerer.
// The answer side's scope test builds its subject set from `goal:`/`topic:`
// prefixes and refuses `fleet` for every manager, so the card could only reach
// an answerer by climbing the whole escalation chain — goal 120 s + topic 300 s
// + fleet 600 s = 1020 s, exactly the headless worker's park budget. It is
// reserved for the operator at raise time instead, with no deadline.
//
// ⚠️ Every spec drives the real `store.Push` → `resolveTarget` path. A
// hand-built Item would assert the target a test chose, not the one the store
// derives.
var _ = Describe("fleet-resolving answerable cards reach the operator", func() {
	var (
		ctx context.Context
		db  libboltkv.DB
		now libtime.DateTime
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		db, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		now = libtime.NewCurrentDateTime().Now()
	})

	buildStore := func(scope *stubGoalScope) pkg.AttentionStore {
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			clock,
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				scope,
				sessionRecordStoreWith(
					sessionRecord(
						approveWorkerSession,
						pkg.WorkerSessionRecordRole,
						"goal:Some Goal",
					),
					sessionRecord(fleetResolvingProducer, pkg.WorkerSessionRecordRole, "fleet"),
				),
			)),
		)
	}

	// noStructuralSubject scripts "nothing names a manager subject", which is
	// what sends a session-less producer to the fleet.
	noStructuralSubject := func() *stubGoalScope {
		return &stubGoalScope{subjects: map[string]stubSubject{}}
	}

	// liveGoalOwner scripts a worker structurally owned by the goal "Some Goal",
	// the tier `resolveTarget` falls through to when ownership decides.
	liveGoalOwner := func() *stubGoalScope {
		return &stubGoalScope{subjects: map[string]stubSubject{
			approveWorkerSession: {goal: "Some Goal", ok: true},
		}}
	}

	push := func(store pkg.AttentionStore, request pkg.PushRequest) *pkg.Item {
		expires := now.Add(libtime.Duration(2 * 60 * 60 * 1e9))
		request.Payload = pkg.Payload("a card from a producer with no session")
		request.AnswerMechanism = pkg.MessageAnswerMechanism
		request.ExpiresAt = &expires
		item, err := store.Push(ctx, request)
		Expect(err).To(BeNil())
		return item
	}

	fleetRequest := func(class pkg.InterruptClass) pkg.PushRequest {
		return pkg.PushRequest{
			ProducerID:   pkg.ProducerID(fleetResolvingProducer),
			ProducerKind: pkg.CronProducerKind,
			// A cron job's liveness is its heartbeat file, and the file's base
			// name is the identity the ledger is asked about — which names no
			// manager subject, so the card resolves to the fleet.
			LivenessRef:    pkg.LivenessRef("heartbeat:/tmp/" + fleetResolvingProducer),
			DedupKey:       pkg.DedupKey("fleet-" + string(class)),
			InterruptClass: class,
			Options: pkg.AnswerOptions{
				{Label: "ok", Recommended: true},
				{Label: "no"},
			},
		}
	}

	// SC1/SC2 — every answerable class lands on the operator, immediately.
	DescribeTable("SC1/SC2 an answerable fleet card is stored as the operator's",
		func(class pkg.InterruptClass) {
			item := push(buildStore(noStructuralSubject()), fleetRequest(class))

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a %s card from a session-less producer must reach the operator", class)
			Expect(item.EscalateAt).To(BeNil(),
				"the operator is terminal — a fleet card routed there carries no deadline")
		},
		Entry("approve", pkg.ApproveInterruptClass),
		Entry("pick", pkg.PickInterruptClass),
		Entry("ack", pkg.AckInterruptClass),
	)

	// SC3 — the goal tier is untouched. A card owned by a live manager still
	// resolves to that goal and keeps its 120 s deadline.
	It("SC3 leaves a goal-owned card on its goal manager", func() {
		item := push(buildStore(liveGoalOwner()), pkg.PushRequest{
			ProducerID:      pkg.ProducerID(approveWorkerSession),
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("owner:" + approveWorkerSession),
			DedupKey:        "goal-owned",
			InterruptClass:  pkg.AckInterruptClass,
			AnswerMechanism: pkg.MessageAnswerMechanism,
		})

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"goal routing must not change")
		Expect(item.EscalateAt).ToNot(BeNil(),
			"a goal card still escalates")
	})

	// SC3 — the operator path is untouched. An operator-only card is still the
	// operator's, with no deadline.
	It("SC3 leaves an operator-only card with the operator", func() {
		request := fleetRequest(pkg.AckInterruptClass)
		request.DedupKey = "operator-only"
		request.OperatorOnly = true
		item := push(buildStore(noStructuralSubject()), request)

		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
	})
})
