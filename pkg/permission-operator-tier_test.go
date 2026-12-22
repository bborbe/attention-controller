// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"path/filepath"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// fixedManagerTierer rates every permission payload `manager`, and
// fixedOwnerTarget resolves every session to one goal, so a permission fixture
// is a manager-tier card (Target = goal:Some Goal) instead of the operator's.
type fixedManagerTierer struct{}

var _ pkg.PermissionTierer = fixedManagerTierer{}

func (fixedManagerTierer) ClassifyPayload(context.Context, string) (string, error) {
	return pkg.RoutineBashTierManager, nil
}

type fixedOwnerTarget struct{}

func (fixedOwnerTarget) OwnerTier(context.Context, string) (pkg.Target, bool) {
	return pkg.Target("goal:Some Goal"), true
}

// managerTierPermissionStoreOptions wires a manager-tier permission card: the
// classifier verdict `manager` falls through to the structural owner. Fixtures
// that answer a permission card with a lower arm use it — an operator-target
// permission card refuses one (the operator-tier gate).
func managerTierPermissionStoreOptions() []pkg.AttentionStoreOption {
	return []pkg.AttentionStoreOption{
		pkg.WithOwnerTier(fixedOwnerTarget{}),
		pkg.WithPermissionTier(fixedManagerTierer{}),
	}
}

// An operator-target permission card may not be answered by a lower arm, and
// the delivery arm's release write must not relabel the arm that answered.
//
// Measured 2026-12-21 on the placement control (74 lower-tier answers to
// operator-tier items): 6 rows were a manager's `answer_permission` landing on
// an operator-target permission card (the store kept Target=operator from the
// truncated stored payload while the supervisor guard classified the full park
// input), and 40 rows were an operator's board answer whose stored
// `answered_by` the release write overwrote to `supervisor`.
var _ = Describe("operator-tier permission card", func() {
	const worker = "worker-1"

	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// newStore builds a store whose worker is goal-owned and whose permission
	// tierer is optional: nil means no classifier attached (the fail-closed
	// operator direction), a tierer scripts the classifier verdict.
	newStore := func(tierer pkg.PermissionTierer) pkg.AttentionStore {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		scope := &stubGoalScope{subjects: map[string]stubSubject{
			worker: {goal: "Some Goal", ok: true},
		}}
		options := []pkg.AttentionStoreOption{
			pkg.WithOwnerTier(
				pkg.NewOwnerTier(
					pkg.NewSessionLedgerStore(db),
					scope,
					sessionRecordStoreWith(
						sessionRecord(worker, pkg.WorkerSessionRecordRole, "goal:Some Goal"),
					),
				),
			),
		}
		if tierer != nil {
			options = append(options, pkg.WithPermissionTier(tierer))
		}
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			options...,
		)
	}

	pushPermission := func(store pkg.AttentionStore, payload string, dedup pkg.DedupKey) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      worker,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + worker),
			DedupKey:        dedup,
			InterruptClass:  pkg.ApproveInterruptClass,
			Payload:         pkg.Payload(payload),
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	It("refuses a lower arm answering an operator-target permission card", func() {
		store := newStore(nil)
		item := pushPermission(store, "Bash: cat ~/.claude/.credentials.json", "perm-operator")
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"no classifier attached is the fail-closed operator direction")

		for _, arm := range []string{"manager", "supervisor", "supervisor:gate-answerer"} {
			_, err := store.Answer(
				ctx, item.ItemID, arm, "sess-1", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(errors.Is(err, pkg.ErrOperatorTierLowerArm)).To(
				BeTrue(),
				"arm %q must not answer an operator-target permission card",
				arm,
			)
		}

		unchanged, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(unchanged.AnsweredAt).To(BeNil())
		Expect(unchanged.AnsweredBy).To(BeEmpty())
	})

	It("still answers the same gate at manager tier (positive control)", func() {
		dir := GinkgoT().TempDir()
		marker := filepath.Join(dir, "runs")
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"manager"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			5*time.Second,
		))
		item := pushPermission(store, "Bash: ls -la", "perm-manager")
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"a manager-tier verdict falls through to the structural owner")

		answered, err := store.Answer(
			ctx, item.ItemID, "supervisor", "sess-1", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil(), "a refuse-all guard must not pass this control")
		Expect(answered.AnsweredBy).To(Equal("supervisor"))
	})

	It("allows the operator arm on an operator-target permission card", func() {
		store := newStore(nil)
		item := pushPermission(store, "Bash: rm -rf /tmp/probe", "perm-operator-arm")
		answered, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())
		Expect(answered.AnsweredBy).To(Equal("attention-board"))
	})

	It("keeps the operator's arm when the delivery arm posts the release write", func() {
		store := newStore(nil)
		item := pushPermission(store, "Bash: rm -rf /tmp/probe", "perm-release")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil())

		released, err := store.Answer(
			ctx, item.ItemID, "supervisor", "permission", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil(), "the release write must still settle the held card")
		Expect(released.AnsweredBy).To(Equal("attention-board"),
			"the release write must not relabel the arm that carried the answer")
	})

	It("stamps the new arm on a fresh answer to a parked awaiting_evidence card", func() {
		store := newStore(nil)
		item := pushPermission(store, "Bash: rm -rf /tmp/probe", "perm-parked")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision,
			&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "done https://github.com/bborbe/attention-controller/pull/1",
			},
			nil, nil,
		)
		Expect(err).To(BeNil())
		parked, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(parked.State).To(Equal(pkg.AwaitingEvidenceState))

		answered, err := store.Answer(
			ctx, item.ItemID, "operator", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(err).To(BeNil(), "a fresh answer to a parked card takes the normal path")
		Expect(answered.AnsweredBy).To(Equal("operator"),
			"a fresh answer is not a release write and stamps its own arm")
	})

	It("refuses a lower arm answering a parked awaiting_evidence card", func() {
		store := newStore(nil)
		item := pushPermission(store, "Bash: rm -rf /tmp/probe", "perm-parked-lower")
		_, err := store.Answer(
			ctx, item.ItemID, "attention-board", "", pkg.AllowDecision,
			&pkg.Answer{
				Kind:  pkg.OptionAnswerKind,
				Value: "done https://github.com/bborbe/attention-controller/pull/1",
			},
			nil, nil,
		)
		Expect(err).To(BeNil())

		_, err = store.Answer(
			ctx, item.ItemID, "manager", "", pkg.AllowDecision, nil, nil, nil,
		)
		Expect(errors.Is(err, pkg.ErrOperatorTierLowerArm)).To(BeTrue(),
			"a parked awaiting_evidence card takes the operator-tier gate")
	})

	It(
		"refuses a lower arm re-answering an operator-target permission card with a new decision",
		func() {
			store := newStore(nil)
			item := pushPermission(store, "Bash: rm -rf /tmp/probe", "perm-reanswer-lower")
			_, err := store.Answer(
				ctx, item.ItemID, "attention-board", "", pkg.AllowDecision, nil, nil, nil,
			)
			Expect(err).To(BeNil())

			_, err = store.Answer(
				ctx, item.ItemID, "supervisor", "permission", pkg.DenyDecision, nil, nil, nil,
			)
			Expect(errors.Is(err, pkg.ErrOperatorTierLowerArm)).To(BeTrue(),
				"the release-write exemption does not cover a changed decision")
		},
	)
})
