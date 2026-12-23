// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !darwin

package pkg

import (
	"context"
	"os"

	"github.com/bborbe/errors"
)

// openPTY is unavailable outside darwin: the dtach screen capture uses the
// macOS pty ioctls, and a screen that cannot be captured must read as
// unreadable so the socket route sends nothing.
func openPTY(ctx context.Context, _, _ int) (*os.File, *os.File, error) {
	return nil, nil, errors.New(ctx, "dtach pty capture is not supported on this platform")
}
