// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"path/filepath"
	"strings"
	"testing"
)

// productionStateRoot is the tree the deployed board owns. A test harness that
// resolves its sweep-gate state here writes ledger rows, snapshots and digests
// a real classifier reads as real, so nothing under it may be the resolved root
// of an e2e run.
const productionStateRoot = "Library/Application Support/attention-controller"

// TestSweepGateStateRoot pins the e2e harness's isolation: an explicit override
// must win, and it must not land inside the production tree.
//
// The second case is what makes the pin falsifiable rather than decorative —
// with no override the fallback IS the production root, so a harness that
// forgot to pass one is caught here instead of by a polluted production ledger.
func TestSweepGateStateRoot(t *testing.T) {
	home := t.TempDir()
	harnessRoot := filepath.Join(t.TempDir(), "sweep-gate")

	t.Run("override wins and is outside the production root", func(t *testing.T) {
		got := sweepGateStateRoot(home, harnessRoot)
		if got != harnessRoot {
			t.Fatalf("resolved root = %q, want %q", got, harnessRoot)
		}
		if strings.Contains(got, productionStateRoot) {
			t.Fatalf(
				"resolved root %q sits inside the production tree %q",
				got,
				productionStateRoot,
			)
		}
	})

	t.Run("no override falls back to the production root", func(t *testing.T) {
		got := sweepGateStateRoot(home, "")
		want := filepath.Join(home, "Library", "Application Support", "attention-controller")
		if got != want {
			t.Fatalf("resolved root = %q, want %q", got, want)
		}
		if !strings.Contains(got, productionStateRoot) {
			t.Fatalf(
				"fallback %q should sit inside the production tree %q",
				got,
				productionStateRoot,
			)
		}
	})
}
