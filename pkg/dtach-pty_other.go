// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !darwin && !linux

package pkg

import (
	"context"
	"os"

	"github.com/bborbe/errors"
)

// OpenPTY is unavailable outside darwin and linux: the dtach screen capture
// uses the platform pty ioctls, and a screen that cannot be captured must read
// as unreadable so the socket route sends nothing.
func OpenPTY(ctx context.Context, _, _ int) (*os.File, *os.File, error) {
	return nil, nil, errors.New(ctx, "dtach pty capture is not supported on this platform")
}
