// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"strings"

	"github.com/bborbe/run"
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
func (a *application) addProbeModeJobs(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	tasks pkg.TaskIndex,
) {
	glog.V(0).Infof(
		"job=attention-watcher action=probe_mode skipped=%s",
		strings.Join(probeModeSkippedArms, ","),
	)
	a.addEscalationJob(ctx, runner, store, tasks)
}
