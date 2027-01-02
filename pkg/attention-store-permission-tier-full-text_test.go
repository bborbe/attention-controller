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

// The probes below pin the full-text permission-tier path: a cut permission
// payload is rated on the full text the event record carried, while every
// fail-closed case (already cut, missing full text, mismatch, classifier error,
// timeout, operator verdict) still keeps the card with the operator.
var _ = Describe("AttentionStore permission-tier full-text routing", func() {
	const worker = "worker-1"

	var (
		ctx     context.Context
		dir     string
		marker  string
		argv    string
		timeout time.Duration
	)

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		marker = filepath.Join(dir, "runs")
		argv = filepath.Join(dir, "argv")
		timeout = 5 * time.Second
	})

	scope := func() pkg.GoalScope {
		return &stubGoalScope{subjects: map[string]stubSubject{
			worker: {goal: "Some Goal", ok: true},
		}}
	}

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
			pkg.WithOwnerTier(pkg.NewOwnerTier(
				pkg.NewSessionLedgerStore(db),
				scope(),
				sessionRecordStoreWith(
					sessionRecord(worker, pkg.WorkerSessionRecordRole, "goal:Some Goal"),
				),
			)),
			pkg.WithPermissionTier(tierer),
		)
	}

	tiererFor := func(script string, deadline time.Duration) pkg.PermissionTierer {
		return pkg.NewPermissionTierer(
			script,
			[]string{pkg.RoutineBashClassifierSubcommand},
			deadline,
		)
	}

	permissionRecord := func(itemID, detail string) pkg.EventIngestRecord {
		ts := float64(time.Now().Unix())
		return pkg.EventIngestRecord{
			ItemID:    itemID,
			SessionID: worker,
			Kind:      "permission",
			TS:        &ts,
			Open:      true,
			Detail:    detail,
			Raw:       []byte(`{}`),
		}
	}

	itemForDedup := func(store pkg.AttentionStore, dedup string) *pkg.Item {
		items, err := store.ReadBoard(ctx)
		Expect(err).To(BeNil())
		for i := range items {
			if items[i].DedupKey == pkg.DedupKey(dedup) {
				return &items[i]
			}
		}
		Fail("no item for dedup key " + dedup)
		return nil
	}

	// writeFullTextFake writes a fake classifier that mirrors the real
	// permission-tier contract: the full path reads the payload from stdin and
	// rates the operator-only marker anywhere in it, while the capped --payload
	// path refuses a payload at or past the store cap.
	writeFullTextFake := func() string {
		script := filepath.Join(dir, "claude-wrapper")
		content := fmt.Sprintf(`#!/bin/sh
echo run >> '%s'
printf '%%s\n' "$0" "$@" > '%s'
full=0
payload=""
while [ $# -gt 0 ]; do
  case "$1" in
    --payload-full) full=1; shift ;;
    --payload)
      payload="$2"
      if [ "$payload" = "-" ]; then payload=$(cat); fi
      shift 2
      ;;
    *) shift ;;
  esac
done
if [ "$full" = "1" ]; then
  case "$payload" in
    *"git push --force"*) echo '{"tier":"operator","form":"force-push/ref-delete","reason":"operator-only form: force-push/ref-delete"}' ;;
    *) echo '{"tier":"manager","form":null,"reason":"no operator-only form in any segment"}' ;;
  esac
  exit 0
fi
if [ ${#payload} -ge 2000 ]; then
  echo '{"tier":"operator","form":"unverifiable","reason":"payload truncated at the store cap"}'
  exit 0
fi
case "$payload" in
  *"git push --force"*) echo '{"tier":"operator","form":"force-push/ref-delete","reason":"operator-only form: force-push/ref-delete"}' ;;
  *) echo '{"tier":"manager","form":null,"reason":"no operator-only form in any segment"}' ;;
esac
`, marker, argv)
		Expect(os.WriteFile(script, []byte(content), 0o755)).To(Succeed())
		return script
	}

	// longManagerDetail is 2,416 runes: cut by the store at 2,000, below the
	// producer's 4,000-rune detail cap, and carrying no operator-only form.
	longManagerDetail := func() string {
		return "Bash: " + strings.Repeat("echo filler\n", 200) + "git status"
	}

	longOperatorDetail := func() string {
		return "Bash: " + strings.Repeat("echo filler\n", 200) + "git push --force origin x"
	}

	It("routes a long permission card rated manager on its full text to the goal owner", func() {
		store := newStore(tiererFor(writeFullTextFake(), timeout))
		sink := pkg.NewStoreEventSink(store, nil)
		full := longManagerDetail()

		Expect(sink.Open(ctx, permissionRecord("iid-long", full))).To(Succeed())

		item := itemForDedup(store, "iid-long")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")),
			"the full text rated manager must reach the structural owner")
		Expect(item.EscalateAt).NotTo(BeNil())
		Expect([]rune(string(item.Payload))).To(HaveLen(2000),
			"the stored payload stays cut at the store cap")
		Expect(string(item.Payload)).NotTo(Equal(full))

		argvBytes, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(string(argvBytes)), "\n")).To(Equal([]string{
			filepath.Join(dir, "claude-wrapper"),
			pkg.RoutineBashClassifierSubcommand,
			"--payload-full",
			"--payload",
			"-",
		}), "the full payload must travel on stdin, never in argv")
		Expect(string(argvBytes)).NotTo(ContainSubstring("echo filler"))
		Expect(string(argvBytes)).NotTo(ContainSubstring("git status"))
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends an operator-only command after character 2,000 to the operator", func() {
		store := newStore(tiererFor(writeFullTextFake(), timeout))
		sink := pkg.NewStoreEventSink(store, nil)
		full := longOperatorDetail()

		Expect(sink.Open(ctx, permissionRecord("iid-op", full))).To(Succeed())

		item := itemForDedup(store, "iid-op")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"an operator-only form after the store cap must keep the card with the operator")
		Expect(item.EscalateAt).To(BeNil())
		argvBytes, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argvBytes)).To(ContainSubstring("--payload-full"))
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends a permission detail of exactly 4,000 characters to the operator", func() {
		store := newStore(tiererFor(writeFullTextFake(), timeout))
		sink := pkg.NewStoreEventSink(store, nil)
		full := "Bash: " + strings.Repeat("a", 3994)
		Expect([]rune(full)).To(HaveLen(4000))

		Expect(sink.Open(ctx, permissionRecord("iid-4000", full))).To(Succeed())

		item := itemForDedup(store, "iid-4000")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"a detail already cut at the producer's 4,000-rune cap must fail closed to the operator")
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		argvBytes, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argvBytes)).NotTo(ContainSubstring("--payload-full"),
			"an already-cut detail must not take the full-text path")
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("keeps a short permission payload on today's capped call and routes manager", func() {
		store := newStore(tiererFor(writeFullTextFake(), timeout))
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, permissionRecord("iid-short", "Bash: git status"))).To(Succeed())

		item := itemForDedup(store, "iid-short")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.Target("goal:Some Goal")))
		argvBytes, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(string(argvBytes)), "\n")).To(Equal([]string{
			filepath.Join(dir, "claude-wrapper"),
			pkg.RoutineBashClassifierSubcommand,
			"--payload",
			"Bash: git status",
		}), "a short payload keeps today's capped call unchanged")
		Expect(markerLines(marker)).To(Equal(1))
	})

	It(
		"routes only long payloads to the operator when the classifier does not know the full-text form",
		func() {
			oldDir := GinkgoT().TempDir()
			oldScript := filepath.Join(oldDir, "claude-wrapper")
			oldMarker := filepath.Join(oldDir, "runs")
			content := fmt.Sprintf(`#!/bin/sh
echo run >> '%s'
for arg in "$@"; do
  if [ "$arg" = "--payload-full" ]; then
    echo "flag provided but not defined: -payload-full" >&2
    exit 2
  fi
done
echo '{"tier":"manager","form":null,"reason":"no operator-only form in any segment"}'
`, oldMarker)
			Expect(os.WriteFile(oldScript, []byte(content), 0o755)).To(Succeed())
			store := newStore(tiererFor(oldScript, timeout))
			sink := pkg.NewStoreEventSink(store, nil)

			Expect(
				sink.Open(ctx, permissionRecord("iid-short-old", "Bash: git status")),
			).To(Succeed())
			shortItem := itemForDedup(store, "iid-short-old")
			Expect(shortItem).NotTo(BeNil())
			Expect(shortItem.Target).To(Equal(pkg.Target("goal:Some Goal")),
				"a short payload must keep today's call and route manager on an older classifier")

			Expect(
				sink.Open(ctx, permissionRecord("iid-long-old", longManagerDetail())),
			).To(Succeed())
			longItem := itemForDedup(store, "iid-long-old")
			Expect(longItem).NotTo(BeNil())
			Expect(longItem.Target).To(Equal(pkg.OperatorTarget),
				"a cut payload on an older classifier must fail closed to the operator")
			Expect(longItem.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		},
	)

	It("sends a cut payload pushed without full text to the operator", func() {
		store := newStore(tiererFor(writeFullTextFake(), timeout))

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      worker,
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:" + worker),
			DedupKey:        "dedup-cut",
			InterruptClass:  pkg.ApproveInterruptClass,
			Payload:         pkg.Payload("Bash: " + strings.Repeat("x", 2100)),
			AnswerMechanism: pkg.PermissionAnswerMechanism,
		})
		Expect(err).To(BeNil())

		Expect(item.Target).To(Equal(pkg.OperatorTarget),
			"a cut payload with no full text keeps the operator")
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		argvBytes, err := os.ReadFile(argv)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argvBytes)).NotTo(ContainSubstring("--payload-full"))
	})

	It("sends an unreadable full text to the operator", func() {
		script := writeFakeClassifier(
			dir,
			marker,
			`cat >/dev/null; echo '{"tier":"operator","form":"unverifiable","reason":"unterminated heredoc EOF"}'`,
		)
		store := newStore(tiererFor(script, timeout))
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(
			sink.Open(ctx, permissionRecord("iid-unreadable", longManagerDetail())),
		).To(Succeed())

		item := itemForDedup(store, "iid-unreadable")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
	})

	It("sends a classifier error on the full text to the operator", func() {
		script := writeFakeClassifier(dir, marker, `cat >/dev/null; exit 3`)
		store := newStore(tiererFor(script, timeout))
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, permissionRecord("iid-error", longManagerDetail()))).To(Succeed())

		item := itemForDedup(store, "iid-error")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends a classifier timeout on the full text to the operator", func() {
		script := writeFakeClassifier(dir, marker, `cat >/dev/null; sleep 10`)
		store := newStore(tiererFor(script, time.Second))
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, permissionRecord("iid-timeout", longManagerDetail()))).To(Succeed())

		item := itemForDedup(store, "iid-timeout")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("sends a payload rated operator on the full text to the operator", func() {
		script := writeFakeClassifier(
			dir,
			marker,
			`cat >/dev/null; echo '{"tier":"operator","form":"secret","reason":"operator-only form: secret"}'`,
		)
		store := newStore(tiererFor(script, timeout))
		sink := pkg.NewStoreEventSink(store, nil)

		Expect(sink.Open(ctx, permissionRecord("iid-rated-op", longManagerDetail()))).To(Succeed())

		item := itemForDedup(store, "iid-rated-op")
		Expect(item).NotTo(BeNil())
		Expect(item.Target).To(Equal(pkg.OperatorTarget))
		Expect(item.RoutingReason).To(Equal(pkg.RoutingReasonPermissionTierNotManager))
		Expect(markerLines(marker)).To(Equal(1))
	})
})
