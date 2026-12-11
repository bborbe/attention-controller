// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"time"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// vaultDeniedPostTimeout bounds the loop-guard card push. See postVaultDenied.
const vaultDeniedPostTimeout = 30 * time.Second

// addEscalationJob registers the arm that makes `escalate_at` mean anything.
//
// ⚠️ Without it a card targeted at a dead manager sits open forever — off the
// operator's board (target ≠ operator) and with no manager alive to answer it,
// which is the hold's filter arrived at from a new direction. With it that card
// is a LATE one: goal → topic → fleet → operator, one rung per deadline.
//
// It reads the SAME goal scope the wake job scopes with, so a hop and an
// ownership answer cannot disagree.
func (a *application) addEscalationJob(
	ctx context.Context,
	runner run.ConcurrentRunner,
	store pkg.AttentionStore,
	tasks pkg.TaskIndex,
) {
	runner.Add(ctx, pkg.NewEscalationJob(
		store,
		pkg.NewGoalScope(ctx, a.vaultPages(), tasks),
		libtime.NewCurrentDateTime(),
	).Run)
}

// initVaultDeniedWatch constructs the process's one vault-denial watcher.
//
// It must be exactly one per process: the exit count is a cross-process fact
// persisted under DataDir, and a second watcher would double-count the exits it
// records.
func (a *application) initVaultDeniedWatch(ctx context.Context, store pkg.AttentionStore) {
	a.deniedWatch = pkg.NewVaultDeniedWatch(
		ctx, a.DataDir, nil, func() { os.Exit(1) }, a.postVaultDenied(store),
	)
}

// vaultPages returns the process's ONE goal/topic snapshot, built on first use.
//
// ⚠️ It is lazy because the denial handler it carries needs `a.deniedWatch`,
// which `initVaultDeniedWatch` sets during start-up. Building the snapshot at
// flag-parse time would silently wire no handler and leave the vault-denial
// watch blind — the failure it exists to prevent.
func (a *application) vaultPages() *vaultapi.Pages {
	if a.vaultPagesValue == nil {
		a.vaultPagesValue = vaultapi.NewPages(
			vaultapi.NewClient(a.VaultAPIURL, a.VaultAPISecret),
			a.deniedHandlerOption(),
		)
	}
	return a.vaultPagesValue
}

// deniedHandlerOption wires the vault-denial seam onto the vault-api snapshot,
// or nothing when the watcher was never constructed (a host with no data dir).
//
// ⚠️ **The hook lives on `vaultapi.Pages`, not on the goal scope.** The reads
// that can fail moved to vault-api, so the signal has to move with them or the
// watch goes blind while the process can still be denied. Every consumer of the
// same `Pages` value reports into one handler, which is what the watch wants: it
// counts a sustained run, not a caller.
func (a *application) deniedHandlerOption() vaultapi.PagesOption {
	if a.deniedWatch == nil {
		return nil
	}
	return vaultapi.WithPagesErrorHandler(a.deniedWatch.Handler())
}

// postVaultDenied returns the card push the loop guard makes once three exits
// inside ten minutes have failed to restore the grant.
//
// The producer id is the CONTROLLER's, not the process's, and the dedup key is
// the unreadable path: the store suppresses on producer_id + dedup_key, so a
// per-process id would yield one card per exit however stable the key.
func (a *application) postVaultDenied(store pkg.AttentionStore) func(context.Context, error) {
	return func(ctx context.Context, err error) {
		// ⚠️ The caller's context is the seam's Background (WithDeniedHandler takes
		// a bare `func(error)`), so it carries no deadline. Bound the push here:
		// the denial arrives on a vault-reading goroutine, and a hung store would
		// otherwise block that read rather than costing one card.
		ctx, cancel := context.WithTimeout(ctx, vaultDeniedPostTimeout)
		defer cancel()

		path := a.VaultDir
		if path == "" {
			path = "(unset -vault-dir)"
		}
		_, pushErr := store.Push(ctx, pkg.PushRequest{
			ProducerID:      pkg.ProducerID("attention-controller"),
			ProducerKind:    pkg.ProducerKind("cron"),
			ProvenanceClass: pkg.ProvenanceClass("explicit"),
			LivenessRef:     pkg.LivenessRef("owner:attention-controller"),
			DedupKey:        pkg.DedupKey("vault-denied:" + path),
			// ⚠️ `ack`, not `pick`: this card REPORTS a condition and asks nothing.
			// A `pick` with an empty option list renders a menu with nothing to
			// choose, which is a known broken shape in this repo.
			InterruptClass: pkg.InterruptClass("ack"),
			Risk:           pkg.Risk("risk"),
			Payload: pkg.Payload(
				"attention-controller cannot read the vault at " + path + ": " + err.Error() +
					". It has restarted three times inside ten minutes and the reads still fail, " +
					"so restarting is not recovering — the Documents grant is gone. Grant Full Disk " +
					"Access to /opt/homebrew/bin/attention-controller per " +
					"65 Runbooks/Attention Controller - Restart.md.",
			),
			AnswerMechanism: pkg.AnswerMechanism("ack"),
		})
		if pushErr != nil {
			glog.Errorf("vault denied: post card failed: %v", pushErr)
		}
	}
}
