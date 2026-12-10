// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/golang/glog"
)

const (
	// vaultDeniedThreshold is the number of denials inside vaultDeniedWindow that
	// turns a transient failure into a restart.
	vaultDeniedThreshold = 3
	// vaultDeniedWindow is the period both counters are measured over.
	vaultDeniedWindow = 10 * time.Minute
	// vaultDeniedStateFile is where the exit timestamps persist. It must survive
	// the process: the count is a cross-process fact.
	vaultDeniedStateFile = "vault-denied-exits.json"
)

// VaultDeniedWatch turns a sustained inability to read the vault into a restart,
// and a restart storm into a card.
//
// ⚠️ **Why a restart at all.** The Documents-folder grant is evaluated per
// process: a process that was denied keeps returning `operation not permitted`
// for the whole of its life. Measured 2026-12-08 — three denial bursts, 23,350
// lines, two of which cleared only when the process was replaced. launchd's
// `KeepAlive` starts the successor and `ThrottleInterval 30` bounds the cadence,
// so exiting IS the recovery.
//
// ⚠️ **Why not exit on the FIRST denial.** GoalScope's contract makes `ok=false`
// the fail-open answer and names an unreadable vault as one of its cases. A
// single denial is a legal answer every caller already handles; only a sustained
// run means the grant is gone rather than a blip.
//
// ⚠️ **Why the exit count is on disk.** The process that exits cannot count its
// successors' exits from memory. An in-memory counter passes a single-process
// test and fails in production, where every exit is a new process.
// VaultDeniedWatch is the seam's surface: one denial at a time, and the
// `func(error)` adapter WithDeniedHandler takes.
//
// ⚠️ It is an INTERFACE, not the concrete type: the constructor returns it, so a
// caller depends on the behaviour rather than on the fields, and a test can
// substitute one.
type VaultDeniedWatch interface {
	// Handler returns the `func(error)` shape WithDeniedHandler takes.
	Handler() func(error)
	// Denied records one vault-read denial and acts once the run is sustained.
	Denied(ctx context.Context, err error)
}

type vaultDeniedWatch struct {
	mu      sync.Mutex
	ctx     context.Context
	dir     string
	now     func() time.Time
	exit    func()
	post    func(ctx context.Context, err error)
	denials []time.Time
	// exited records that THIS process has already counted its one exit.
	//
	// ⚠️ **Without it a single burst can persist the whole threshold.** Denials
	// arrive concurrently, and every denial past the third would otherwise append
	// another exit before os.Exit lands — so one process writes three exits, the
	// successor reads them, and the guard posts instead of restarting. The loop
	// would then stop after ONE restart, which is the opposite of what it is for.
	exited bool
	// posted records that THIS process has already pushed the loop-guard card.
	posted bool
}

// NewVaultDeniedWatch returns a watch persisting its exit count under dir.
//
// `exit` and `post` are injected so the behaviour is testable without a real
// process exit and without a real store; production passes os.Exit and a push
// closure. A nil `post` is legal — the guard then only logs.
//
// ⚠️ `ctx` is injected, never `context.Background()` inside the method: the
// adapter has no caller context to thread, so the composition root supplies one
// and the business logic carries no ambient context of its own.
func NewVaultDeniedWatch(
	ctx context.Context,
	dir string,
	now func() time.Time,
	exit func(),
	post func(ctx context.Context, err error),
) VaultDeniedWatch {
	if ctx == nil {
		ctx = context.Background()
	}
	if now == nil {
		now = time.Now
	}
	if exit == nil {
		exit = func() {}
	}
	return &vaultDeniedWatch{ctx: ctx, dir: dir, now: now, exit: exit, post: post}
}

// Handler returns the `func(error)` shape WithDeniedHandler takes.
//
// It exists so the seam reads as a plain callback at the construction site: the
// watcher owns the context it passes to `post`, and the caller should not have to
// thread one through.
func (w *vaultDeniedWatch) Handler() func(error) {
	return func(err error) {
		w.Denied(w.ctx, err)
	}
}

// Denied records one vault-read denial and acts once the run is sustained.
//
// It is safe for concurrent use: the escalation chain reads the vault from
// several jobs at once, and the count is the whole point.
func (w *vaultDeniedWatch) Denied(ctx context.Context, err error) {
	if w == nil {
		return
	}
	w.mu.Lock()
	now := w.now()
	cutoff := now.Add(-vaultDeniedWindow)

	w.denials = pruneBefore(w.denials, cutoff)
	w.denials = append(w.denials, now)
	if len(w.denials) < vaultDeniedThreshold {
		w.mu.Unlock()
		return
	}

	if w.exited {
		// This process has already counted its exit and os.Exit is on its way.
		// A concurrent denial must not write a second one: see the field's comment.
		w.mu.Unlock()
		return
	}

	exits := pruneBefore(w.loadExits(), cutoff)
	if len(exits) >= vaultDeniedThreshold {
		// The loop guard: restarting has already been tried this window and the
		// grant did not come back, so exiting again would only be kinetic.
		//
		// ⚠️ **This branch sits AFTER the per-process `exited` check on purpose.**
		// Reversed, the process that records the threshold-crossing exit would fall
		// through to here on its next concurrent denial — it would both exit and
		// post, and the card would name a storm that has not happened yet. Only a
		// LATER process, one that starts and finds the threshold already spent,
		// takes this branch.
		//
		// Post ONCE. The store dedups on producer_id + dedup_key, so a re-post is
		// harmless but not free — every denial would pay a push round trip for a
		// card that already exists.
		if w.posted {
			w.mu.Unlock()
			return
		}
		w.posted = true
		// ⚠️ Capture the count WHILE STILL HOLDING THE LOCK. Reading len(w.denials)
		// after the Unlock is a data race: a concurrent denial appends to the slice
		// between the unlock and the read. Do not re-take the lock just to read it.
		n := len(w.denials)
		w.mu.Unlock()
		glog.Errorf(
			"vault read denied: %d denials and %d exits inside %s; not exiting again",
			n, len(exits), vaultDeniedWindow,
		)
		if w.post != nil {
			w.post(ctx, err)
		}
		return
	}

	w.exited = true
	exits = append(exits, now)
	w.saveExits(exits)
	w.mu.Unlock()

	glog.Errorf(
		"vault read denied: exiting after %d denials inside %s: %v",
		vaultDeniedThreshold, vaultDeniedWindow, err,
	)
	w.exit()
}

// loadExits reads the persisted exit timestamps. An unreadable or corrupt file
// yields none — the guard must never trip on a count it could not read.
func (w *vaultDeniedWatch) loadExits() []time.Time {
	if w.dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(w.dir, vaultDeniedStateFile))
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("vault denied: read exit count failed: %v", err)
		}
		return nil
	}
	var stamps []string
	if err := json.Unmarshal(raw, &stamps); err != nil {
		glog.Warningf("vault denied: parse exit count failed: %v", err)
		return nil
	}
	out := make([]time.Time, 0, len(stamps))
	for _, s := range stamps {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			continue
		}
		out = append(out, t)
	}
	return out
}

// saveExits persists the exit timestamps. A write failure is logged and the
// process still exits: the recovery is worth more than the guard's bookkeeping,
// and the failure mode is recorded in the spec.
func (w *vaultDeniedWatch) saveExits(exits []time.Time) {
	if w.dir == "" {
		return
	}
	stamps := make([]string, 0, len(exits))
	for _, t := range exits {
		stamps = append(stamps, t.UTC().Format(time.RFC3339))
	}
	raw, err := json.Marshal(stamps)
	if err != nil {
		glog.Warningf("vault denied: marshal exit count failed: %v", err)
		return
	}
	path := filepath.Join(w.dir, vaultDeniedStateFile)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		glog.Warningf("vault denied: write exit count failed: %v", err)
	}
}

// pruneBefore drops timestamps at or before cutoff.
func pruneBefore(times []time.Time, cutoff time.Time) []time.Time {
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}
