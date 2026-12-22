// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"os"
	"reflect"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// SC5 — NO CARD IS EVER WITHHELD. The evidence is the restart test: an item is
// `open` from creation to answer, so a process restart must leave a
// manager-targeted card still present, still open, and still targeting the same
// tier. ⚠️ The store-only assertion is NOT sufficient on its own — it passes
// while a delivery defect leaves the card rendered on no surface — so this spec
// also asserts the stored target survives, which is what the wake job and the
// gate feed route on.
var _ = Describe("AttentionStore no-withhold restart", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("keeps a manager-targeted item open and still targeted across a restart", func() {
		// A real directory, not OpenTemp: a restart means reopening the SAME Bolt
		// file, which is the only way this spec can tell "the item survived" from
		// "a fresh database was created".
		dir, err := os.MkdirTemp("", "attention-nowithhold-")
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(os.RemoveAll(dir)).To(Succeed()) })

		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)

		db, err := libboltkv.OpenDir(ctx, dir)
		Expect(err).To(BeNil())
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				&stubGoalScope{subjects: map[string]stubSubject{
					"worker-1": {goal: "Some Goal", ok: true},
				}},
				sessionRecordStoreWith(
					sessionRecord("worker-1", pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			)),
			// ⚠️ A permission card reaches its structural owner only on a
			// manager-tier verdict; without this it targets the operator and the
			// restart spec asserts nothing.
			pkg.WithPermissionTier(managerTier()),
		)

		pushed, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "worker-1",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:worker-1"),
			DedupKey:        "gate-1",
			InterruptClass:  "permission",
			Payload:         "Bash: deploy prod?",
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		Expect(pushed.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(pushed.State).To(Equal(pkg.OpenState))

		// THE RESTART: close the database and open the same directory again.
		Expect(db.Close()).To(BeNil())
		reopened, err := libboltkv.OpenDir(ctx, dir)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(reopened.Close()).To(BeNil()) })
		restarted := pkg.NewAttentionStore(
			reopened,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
		)

		item, err := restarted.Get(ctx, pushed.ItemID)
		Expect(err).To(BeNil())
		Expect(item.State).To(Equal(pkg.OpenState), "nothing withheld it")
		Expect(
			item.Target,
		).To(Equal(pkg.Target("goal:Some Goal")), "the routing decision survived too")
	})
})

// SC1 — NEVER ACCEPTED FROM A PRODUCER. `target` is computed by the store and
// `operator_only` is the producer's only lever. The strongest form of that
// guarantee is structural: `PushRequest` has no field a producer could put a
// target in, so no handler binding can carry one.
var _ = Describe("PushRequest producer surface", func() {
	It("has no field a producer could express a target with", func() {
		typ := reflect.TypeOf(pkg.PushRequest{})
		for i := 0; i < typ.NumField(); i++ {
			name := typ.Field(i).Name
			Expect(name).ToNot(Equal("Target"), "a producer-supplied target must be inexpressible")
			Expect(name).ToNot(Equal("EscalateAt"))
		}
		_, ok := typ.FieldByName("OperatorOnly")
		Expect(ok).To(BeTrue(), "operator_only is the one lever a producer has")
	})

	It("ignores a target smuggled into the JSON body", func() {
		// The handler binds this struct, so a `target` key on the wire must land
		// nowhere. Asserted on the decoded value, not on a comment.
		body := []byte(`{
			"producer_id": "worker-1",
			"producer_kind": "session",
			"dedup_key": "gate-1",
			"payload": "Bash: deploy prod?",
			"answer_mechanism": "permission",
			"target": "goal:Injected",
			"escalate_at": "2030-01-01T00:00:00Z"
		}`)
		var request pkg.PushRequest
		Expect(json.Unmarshal(body, &request)).To(Succeed())
		Expect(request.ProducerID).To(Equal(pkg.ProducerID("worker-1")))
		Expect(string(request.Payload)).To(Equal("Bash: deploy prod?"))
	})
})
