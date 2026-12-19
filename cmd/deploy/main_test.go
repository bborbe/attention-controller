// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

// writePlist writes a launchd plist naming program as ProgramArguments[0].
func writePlist(t *testing.T, path, program string) {
	t.Helper()
	content := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>ProgramArguments</key><array><string>` +
		program + `</string><string>-v=2</string></array></dict></plist>`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}
}

// TestResolveBin pins the -bin default: an explicit flag wins, and with no flag
// the path comes from the plist's ProgramArguments[0] — a real Go binary is
// returned as it is.
func TestResolveBin(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	plist := filepath.Join(t.TempDir(), "job.plist")
	writePlist(t, plist, exe)

	got, err := resolveBin(context.Background(), "", plist)
	if err != nil {
		t.Fatalf("resolveBin from plist: %v", err)
	}
	if got != exe {
		t.Errorf("resolveBin from plist = %q, want %q", got, exe)
	}

	got, err = resolveBin(context.Background(), "/custom/bin", plist)
	if err != nil {
		t.Fatalf("resolveBin explicit: %v", err)
	}
	if got != "/custom/bin" {
		t.Errorf("resolveBin explicit = %q, want /custom/bin", got)
	}
}

// TestResolveBinFollowsShim pins the sign-at-launch case: the plist names the
// shim script, which carries no Go build identity; the resolver must follow it
// to its source binary (the last exec target), not stop at the script or at the
// .signed copy the shim execs first.
func TestResolveBinFollowsShim(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	dir := t.TempDir()
	shim := filepath.Join(dir, "attention-controller.sh")
	script := "#!/bin/bash\n" +
		"set -euo pipefail\n" +
		"BIN=" + exe + "\n" +
		"SIGNED=\"$BIN.signed\"\n" +
		"exec \"$SIGNED\" \"$@\"\n" +
		"exec \"$BIN\" \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatalf("write shim: %v", err)
	}
	plist := filepath.Join(dir, "job.plist")
	writePlist(t, plist, shim)

	got, err := resolveBin(context.Background(), "", plist)
	if err != nil {
		t.Fatalf("resolveBin through shim: %v", err)
	}
	if got != exe {
		t.Errorf("resolveBin through shim = %q, want %q", got, exe)
	}
}

// TestGuardInstall pins the install-path guard wiring: a destination that is
// not the binary the job runs aborts before anything restarts, naming both
// paths; a matching destination passes.
func TestGuardInstall(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	plist := filepath.Join(t.TempDir(), "job.plist")
	writePlist(t, plist, exe)

	outcome, err := run(
		context.Background(), []string{"-plist", plist, "-guard-install", exe},
	)
	if err != nil || outcome != deploy.Healthy {
		t.Errorf("matching guard = (%d, %v), want (Healthy, nil)", outcome, err)
	}

	other := filepath.Join(t.TempDir(), "attention-controller")
	outcome, err = run(
		context.Background(), []string{"-plist", plist, "-guard-install", other},
	)
	if outcome != deploy.Aborted {
		t.Errorf("mismatched guard outcome = %d, want Aborted", outcome)
	}
	if err == nil {
		t.Fatal("mismatched guard returned no error")
	}
	if !strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), exe) {
		t.Errorf("guard error must name both paths, got: %v", err)
	}
}
