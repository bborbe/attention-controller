// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// probeModeSkippedArms names every job arm `-probe-mode` does not register.
//
// ⚠️ It exists because `-datadir` isolates only the STORE. Measured
// 2026-12-10: a "scratch" instance logged `event-ingest files=10271`, woke
// manager d0cbb89c and held gates with `rule=tier-operator`, all against the
// real `~/.claude/state/attention` — a probe meant to be side-effect free woke
// a real manager.
//
// ⚠️ It is a flag and not a documented combination of the existing settings
// because two paths are hardcoded: `defaultTranscriptRoot` (main.go) and
// `ownerTierFleetRegistry` (owner_tier_wiring.go), which resolves
// `DefaultWorkerManagerDir` — the same directory the wake job reads. No setting
// points either at a scratch directory, so `manager-wake` would iterate the
// real fleet manager however the other paths were set.
//
// ⚠️ It is a list rather than a comment because two readers depend on it: the
// startup line a probe's own log is judged by, and the test that fails when an
// arm is added to the binary without being accounted for here.
//
// ⚠️ The list is the contract, not an inventory. A probe is safe only when
// NOTHING outside its own datadir is read and nothing on the host is touched,
// so an arm that reads `~/.claude/state/attention`, the session registry, the
// transcript tree, the heartbeat store or the fleet registry belongs here even
// when its write path looks harmless.
//
// ⚠️ `answer-delivery` is the ONE entry a probe may unskip: `-probe-delivery-url`
// registers it against an explicit harness URL so the e2e suite exercises the
// product's own delivery arm rather than a fake one. `probeModeSkipped` removes
// it from the printed list when that happens, so the startup line never names an
// arm as skipped while it is running.
var probeModeSkippedArms = []string{
	"metrics-push",
	"class-d-refusal",
	"fleet-digest",
	"heartbeat-48h",
	"sweep-gate",
	"unforwarded-closers",
	"event-prune",
	"event-ingest",
	"answer-delivery",
	"menu-answer",
	"routine-gate-settle",
	"manager-wake",
	"compact-trio",
	"watcher-reaper",
	"context-crossing",
	"session-heartbeat-store",
	"session-record-comparison",
}

// probeModeDeliveryArm is the skipped arm `-probe-delivery-url` unskips.
const probeModeDeliveryArm = "answer-delivery"

// probeDeliveryInterval is how often the probe's delivery arm ticks.
//
// ⚠️ Shorter than the fleet's AttentionWatcherDeliveryInterval (2 s) on purpose:
// the e2e specs wait on a 1 s Eventually for the card to settle, so a 2 s arm
// would lose the race on every one of them. 200 ms settles well inside that
// bound; it is a probe-only tick and touches nothing but its own store.
const probeDeliveryInterval = 200 * time.Millisecond

// probeModeSkipped returns the skipped-arm list for a probe.
//
// ⚠️ The registered case returns the list WITHOUT `answer-delivery`: the startup
// line is the probe's own account of what it did not register, and naming a
// running arm as skipped would make the one observable a reader trusts wrong.
// The default (unset) case returns the full list, so the isolation contract is
// unchanged for every probe that does not opt in.
func probeModeSkipped(deliveryRegistered bool) []string {
	if !deliveryRegistered {
		return append([]string(nil), probeModeSkippedArms...)
	}
	skipped := make([]string, 0, len(probeModeSkippedArms))
	for _, arm := range probeModeSkippedArms {
		if arm == probeModeDeliveryArm {
			continue
		}
		skipped = append(skipped, arm)
	}
	return skipped
}

// probeNoopCarrier is the pane carrier a probe registers when the delivery arm
// is enabled.
//
// ⚠️ It exists because the delivery job calls `carrier.TypeIntoPane` UNGUARDED
// for a non-permission card (attention-watcher-job.go), so a nil carrier would
// panic. It reports `DeliveryNoPane` without touching the host: a probe has no
// wezterm pane and no transcript tree, so every message card falls through to
// the headless arm — the one path the e2e fixture's pane-less session uses.
type probeNoopCarrier struct{}

// TypeIntoPane reports that no pane exists, without reading or writing anything.
func (probeNoopCarrier) TypeIntoPane(
	_ context.Context,
	_ *pkg.PaneDelivery,
	_ string,
	_ bool,
) (pkg.DeliveryVerdict, string) {
	return pkg.DeliveryNoPane, "probe-mode: no pane carrier"
}

// addProbeModeJobs registers the only job an isolated probe runs, and says so.
//
// ⚠️ The escalation job is KEPT. It touches nothing but this process's own
// store, and it is the one site that installs the vault-denial seam
// (`deniedHandlerOption`), so without it a probe could not observe a denied
// vault read at all — which is exactly what the SC4/SC5 probes exist to do.
//
// ⚠️ The startup line is `V(0)` and names every skipped arm: a probe's
// isolation is read from its own log, and an absence of job lines proves
// nothing unless the log also says which arms were never registered.
//
// ⚠️ `-probe-delivery-url` registers the REAL answer-delivery arm against that
// URL. The arm is the product's own `attentionWatcherJob` + `headlessAnswerDelivery`
// with only the external claude-wrapper stubbed at the harness — not a
// probe-only settle shim — so the e2e suite exercises the same code the fleet
// runs. The pane carrier is `probeNoopCarrier`, which keeps the probe hermetic.
func (a *application) addProbeModeJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	tasks pkg.TaskIndex,
	provenance pkg.ProvenanceResolver,
	claims pkg.ClaimStore,
	ledger pkg.SessionLedgerStore,
) {
	delivery := a.ProbeDeliveryURL != ""
	glog.V(0).Infof(
		"job=attention-watcher action=probe_mode skipped=%s",
		strings.Join(probeModeSkipped(delivery), ","),
	)
	if delivery {
		signaller := pkg.NewAnsweredSignaller(pkg.NewAnsweredSignalRecorder(os.Stdout))
		headless := pkg.NewHeadlessAnswerDelivery(
			store,
			pkg.NewClaudeWrapperClient(a.ProbeDeliveryURL),
			pkg.NewProvenanceAnswerContext(provenance),
			libtime.NewCurrentDateTime(),
			pkg.WithHeadlessAnswerSignaller(signaller),
			pkg.WithHeadlessAnswerLedger(ledger),
			// The probe's own datadir, never the host's ~/.claude/projects: a
			// probe must read nothing outside its own datadir.
			pkg.WithHeadlessAnswerTranscripts(
				pkg.NewTranscriptReader(filepath.Join(a.DataDir, "transcripts")),
			),
		)
		addAttentionWatcherDeliveryJob(
			ctx,
			runner,
			store,
			probeNoopCarrier{},
			headless,
			signaller,
			claims,
			nil,
			probeDeliveryInterval,
			nil,
			nil,
		)
		glog.V(0).Infof(
			"job=attention-watcher action=probe_mode_delivery registered=%s url=%s",
			probeModeDeliveryArm,
			a.ProbeDeliveryURL,
		)
	}
	a.addEscalationJob(ctx, runner, store, tasks)
}
