// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The probes below are the acceptance criteria for the permission-tier
// injection. Each is written so an UNWIRED build fails it, not merely a
// differently-wired one:
//
//   - SC1 asserts the classifier was CONSULTED (a run marker), because at the
//     unwired head the same fixture already returns `goal:Some Goal` from
//     ownership with the classifier never invoked.
//   - SC2 goes THROUGH THE BRIDGE and asserts its argv carries the record's own
//     `Tool:` prefix, because a fake tierer injected above the bridge would pass
//     a store-only test while the real bridge stayed Bash-only.
//   - SC3 asserts a failed call still consults the classifier, and that the off
//     switch spawns NOTHING, so "off" cannot degrade into a silent manager
//     fallback.
var _ = Describe("AttentionStore permission-tier routing", func() {
	const worker = "worker-1"

	var (
		ctx     context.Context
		dir     string
		marker  string
		timeout time.Duration
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		marker = filepath.Join(dir, "runs")
		timeout = 5 * time.Second
	})

	// scope is the vault: one worker, structurally owned by one goal.
	scope := func() pkg.GoalScope {
		return &stubGoalScope{subjects: map[string]stubSubject{
			worker: {goal: "Some Goal", ok: true},
		}}
	}

	// newStore builds a store whose worker is goal-owned and whose permission
	// tierer is the REAL bridge running script. A nil script means no tierer at
	// all — the off/unattached case.
	newStore := func(tierer pkg.PermissionTierer) pkg.AttentionStore {
		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		checker := &mocks.SessionLivenessChecker{}
		checker.IsLiveReturns(true)
		return pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			checker,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithOwnerTier(
				pkg.NewOwnerTier(
					pkg.NewSessionLedgerStore(db),
					scope(),
					sessionRecordStoreWith(
						sessionRecord(worker, pkg.WorkerSessionRecordRole, "goal:Some Goal"),
					),
				),
			),
			pkg.WithPermissionTier(tierer),
		)
	}

	push := func(store pkg.AttentionStore, payload string) *pkg.Item {
		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      worker,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + worker),
			DedupKey:        "dedup-1",
			InterruptClass:  "permission",
			Payload:         pkg.Payload(payload),
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())
		return item
	}

	// SC1 — a manager-tier permission gate consults the classifier and keeps its
	// structural owner.
	It("keeps a manager-tier permission gate on its goal and consults the classifier", func() {
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"manager"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item := push(store, "Bash: ls -la")

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(item.EscalateAt).ToNot(BeNil(), "a goal target carries its escalation deadline")
		// ⚠️ The discriminating assertion: an unwired build returns this same
		// target from ownership with the classifier never started.
		Expect(markerLines(marker)).To(Equal(1), "the classifier must have been consulted")
	})

	// SC1's verdict-contradiction fixture: the verdict wins over the tool NAME.
	// A build that calls the classifier and then switches on the tool
	// (`Bash` → ownership, `Edit`/`Write` → operator) passes every probe above;
	// this one fails it, because a manager-tier `Edit` must stay on the goal.
	It("keeps a manager-tier Edit gate on its goal, not on the operator", func() {
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"manager"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item := push(store, "Edit: /Users/example/workspace/settings.json")

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"the classifier's verdict, not the tool name, decides the target")
		Expect(item.EscalateAt).ToNot(BeNil())
		Expect(markerLines(marker)).To(Equal(1))
	})

	// SC2 — an operator-tier non-Bash permission gate targets the operator, through
	// the real bridge, whose argv carries the record's own `Tool:` prefix.
	It(
		"sends an operator-tier Edit gate to the operator and passes its own tool through the bridge",
		func() {
			argvFile := filepath.Join(dir, "argv")
			script := writeFakeClassifier(dir, marker, fmt.Sprintf(
				`printf '%%s\n' "$0" "$@" > '%s'
case "$3" in
  Edit:*) echo '{"tier":"operator"}' ;;
  *) echo '{"tier":"manager"}' ;;
esac`,
				argvFile,
			))
			store := newStore(pkg.NewPermissionTierer(
				script, []string{pkg.RoutineBashClassifierSubcommand}, timeout,
			))
			payload := "Edit: /Users/example/workspace/settings.json"

			item := push(store, payload)

			Expect(item.Target).To(Equal(pkg.OperatorTarget),
				"a manager must never absorb a card the classifier reserved for the operator")
			Expect(item.EscalateAt).To(BeNil(), "the operator is terminal and carries no deadline")

			argv, err := os.ReadFile(argvFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Split(strings.TrimSpace(string(argv)), "\n")).To(Equal([]string{
				script,
				pkg.RoutineBashClassifierSubcommand,
				"--payload",
				payload,
			}), "the bridge must pass the card's own payload, not a hardcoded `--tool Bash`")
			Expect(string(argv)).To(ContainSubstring("Edit:"))
			Expect(string(argv)).NotTo(ContainSubstring("--tool"))
		},
	)

	// SC2's verdict-contradiction fixture: the breach the task exists to stop.
	// A `Bash` gate the classifier rates operator — a secret or destructive
	// command — raised from a goal-owned session must reach the operator, and a
	// tool-name-switching build would leave it on the manager.
	It("sends an operator-tier Bash gate to the operator despite the goal owner", func() {
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"operator"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item := push(store, "Bash: cat ~/.claude/.credentials.json")

		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"an operator-tier Bash gate must not be absorbed by the goal manager")
		Expect(item.EscalateAt).To(BeNil())
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends an operator-tier Write gate to the operator", func() {
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"operator"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item := push(store, "Write: /Users/example/workspace/notes.md")

		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
		Expect(markerLines(marker)).To(Equal(1))
	})

	// SC3 — undetermined is the operator, and the classifier was consulted.
	DescribeTable("sends an undetermined verdict to the operator after consulting the classifier",
		func(body string) {
			store := newStore(pkg.NewPermissionTierer(
				writeFakeClassifier(dir, marker, body),
				[]string{pkg.RoutineBashClassifierSubcommand},
				timeout,
			))

			item := push(store, "Edit: /Users/example/workspace/settings.json")

			Expect(item.Target).To(Equal(pkg.OperatorTarget))
			Expect(item.EscalateAt).To(BeNil())
			Expect(markerLines(marker)).To(Equal(1), "the classifier must have been consulted")
		},
		Entry("non-zero exit", `echo '{"tier":"manager"}'; exit 3`),
		Entry("unparseable stdout", `echo 'not-json'`),
		Entry("missing tier", `echo '{"form":null}'`),
		Entry("unknown tier", `echo '{"tier":"allow"}'`),
	)

	It("sends a timed-out classifier to the operator after consulting it", func() {
		// 1 s rather than a few hundred ms: the fake writes its marker first, and a
		// loaded suite can delay the child's start past a tighter deadline.
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `sleep 10; echo '{"tier":"manager"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			time.Second,
		))

		item := push(store, "Bash: ls -la")

		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends a missing classifier binary to the operator", func() {
		store := newStore(pkg.NewPermissionTierer(
			filepath.Join(dir, "absent", "claude-wrapper"),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item := push(store, "Bash: ls -la")

		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.EscalateAt).To(BeNil())
	})

	// SC3 — the off switch yields the operator and spawns nothing.
	It(
		"sends a permission gate to the operator with the classifier off, spawning no subprocess",
		func() {
			// A fake classifier sits at a path the resolver would accept; only the
			// setting keeps it from running, so an off switch that silently built the
			// client would show up as a marker.
			installed := writeFakeClassifier(dir, marker, `echo '{"tier":"manager"}'`)
			Expect(installed).To(BeAnExistingFile())

			tierer := pkg.NewDefaultPermissionTierer(pkg.RoutineBashClassifierOff)
			Expect(tierer).To(BeNil(), "off must resolve to no tierer, not a typed-nil one")
			store := newStore(tierer)

			item := push(store, "Bash: ls -la")

			Expect(item.Target).To(Equal(pkg.OperatorTarget))
			Expect(item.EscalateAt).To(BeNil())
			Expect(marker).NotTo(BeAnExistingFile(), "the off switch must spawn no subprocess")
		},
	)

	It("leaves every other interrupt class untouched", func() {
		// A non-permission card must not consult the classifier at all: the
		// injection is scoped to the permission class.
		store := newStore(pkg.NewPermissionTierer(
			writeFakeClassifier(dir, marker, `echo '{"tier":"operator"}'`),
			[]string{pkg.RoutineBashClassifierSubcommand},
			timeout,
		))

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      worker,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + worker),
			DedupKey:        "dedup-ack",
			InterruptClass:  "ack",
			Payload:         "Build finished.",
			AnswerMechanism: pkg.AckAnswerMechanism,
		})
		Expect(err).To(BeNil())

		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		Expect(
			marker,
		).NotTo(BeAnExistingFile(), "a non-permission class never reaches the classifier")
	})

	// A deploy's SIGTERM cancels the push context while the classifier call is in
	// flight; the failed classification would otherwise mint an operator-target
	// card that a later dedup re-push cannot lower (updateExistingIfLive is
	// raise-only). The push must fail so the ingest record stays unconsumed and
	// the next process re-ingests it.
	It(
		"does not mint an operator card when the context is cancelled during classification",
		func() {
			cancelCtx, cancel := context.WithCancel(ctx)
			store := newStore(&cancellingTierer{cancel: cancel})

			_, err := store.Push(cancelCtx, pkg.PushRequest{
				ProducerID:      worker,
				ProducerKind:    pkg.SessionProducerKind,
				LivenessRef:     pkg.LivenessRef("session:" + worker),
				DedupKey:        "dedup-cancelled-classification",
				InterruptClass:  "permission",
				Payload:         pkg.Payload("Bash: ls -la"),
				AnswerMechanism: pkg.PermissionAnswerMechanism,
			})
			Expect(err).To(HaveOccurred())

			items, err := store.Read(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(
				items,
			).To(BeEmpty(), "a cancelled classification must not write an operator card")
		},
	)
})

// cancellingTierer cancels the push context and fails, as a shutdown-interrupted
// classifier call does.
type cancellingTierer struct {
	cancel context.CancelFunc
}

func (t *cancellingTierer) ClassifyPayload(_ context.Context, _ string) (string, error) {
	t.cancel()
	return "", context.Canceled
}
