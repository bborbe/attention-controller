// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

// TestExitCode pins the contract the callers act on: `make install` fails on any
// non-zero, and alerting tells "rolled back" (board up) from "board dark" from
// "aborted before anything restarted". A collapsed mapping would either hide a
// dark board or fire a false alarm for a deploy that touched nothing.
func TestExitCode(t *testing.T) {
	cases := []struct {
		outcome deploy.Outcome
		want    int
	}{
		{deploy.Healthy, 0},
		{deploy.RolledBack, 1},
		{deploy.RollbackFailed, 2},
		{deploy.Aborted, 3},
	}
	for _, c := range cases {
		if got := exitCode(c.outcome); got != c.want {
			t.Errorf("exitCode(%d) = %d, want %d", c.outcome, got, c.want)
		}
	}
}

// TestResolveBin pins the -bin default: an explicit flag wins, and with no flag
// the path comes from the plist's ProgramArguments[0] — a brew-cask install
// names /opt/homebrew/bin/attention-controller there, not ~/.local/bin.
func TestResolveBin(t *testing.T) {
	plist := filepath.Join(t.TempDir(), "job.plist")
	const program = "/opt/homebrew/bin/attention-controller"
	content := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>ProgramArguments</key><array><string>` +
		program + `</string><string>-v=2</string></array></dict></plist>`
	if err := os.WriteFile(plist, []byte(content), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}

	got, err := resolveBin(context.Background(), "", plist)
	if err != nil {
		t.Fatalf("resolveBin from plist: %v", err)
	}
	if got != program {
		t.Errorf("resolveBin from plist = %q, want %q", got, program)
	}

	got, err = resolveBin(context.Background(), "/custom/bin", plist)
	if err != nil {
		t.Fatalf("resolveBin explicit: %v", err)
	}
	if got != "/custom/bin" {
		t.Errorf("resolveBin explicit = %q, want /custom/bin", got)
	}
}
