// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"

	"github.com/bborbe/errors"
)

// writeFileAtomic writes content to a temp file in dir and renames it over
// target.
//
// ⚠️ The rename is load-bearing rather than defensive: a reader polls these
// directories every couple of seconds, and a half-written file read at that rate
// parses as absent — which reads as *the session died*. The rename makes a
// record either wholly old or wholly new, never half.
//
// It is shared by the heartbeat and session-record stores because the two
// implementations were byte-identical apart from their temp-file prefix; the
// duplication was flagged by `dupl` on 2026-12-11.
func writeFileAtomic(
	ctx context.Context,
	dir string,
	tempPattern string,
	target string,
	content []byte,
) error {
	temp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return errors.Wrapf(ctx, err, "create temp file in '%s' failed", dir)
	}
	tempName := temp.Name()
	// Best-effort cleanup: after a successful rename the temp name no longer
	// exists, and Remove's error is therefore not worth reporting.
	defer func() { _ = os.Remove(tempName) }()

	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		return errors.Wrapf(ctx, err, "write temp file '%s' failed", tempName)
	}
	if err := temp.Close(); err != nil {
		return errors.Wrapf(ctx, err, "close temp file '%s' failed", tempName)
	}
	// ⚠️ No os.Chmod: os.CreateTemp creates the file 0600 already (it opens with
	// O_CREATE|O_EXCL and mode 0600), which is the mode a record needs — a
	// record names the session's task and vault, so 0600 rather than the legacy
	// 0644. The chmod was a redundant syscall on every write.
	if err := os.Rename(tempName, target); err != nil {
		return errors.Wrapf(ctx, err, "rename temp file to '%s' failed", target)
	}
	return nil
}
