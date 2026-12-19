// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy

import (
	"context"
	"path/filepath"

	"github.com/bborbe/errors"
)

// GuardInstallPath refuses an install destination that is not the binary the
// launchd job executes.
//
// ⚠️ `make install` writes $(INSTALL_BIN) (~/.local/bin/attention-controller)
// and then gates a restart on the board serving that build. When the launchd
// job runs a different binary — on this Mac the sign-at-launch shim, whose
// source binary is the Homebrew cask symlink
// /opt/homebrew/bin/attention-controller — installing to a path the job never
// runs leaves the job on the old build and the readiness gate fails forever.
// Refusing before anything is built or written makes that state impossible to
// produce.
func GuardInstallPath(ctx context.Context, jobBinary, installPath string) error {
	job := filepath.Clean(jobBinary)
	dest := filepath.Clean(installPath)
	if job == dest {
		return nil
	}
	return errors.Errorf(
		ctx,
		"refusing to install: make install would write %s, but the launchd job runs %s; "+
			"deploy with: brew upgrade --cask attention-controller && make launchd-reload",
		dest, job,
	)
}
