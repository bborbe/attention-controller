// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

package pkg

import (
	"context"
	"fmt"
	"os"

	"github.com/bborbe/errors"
	"golang.org/x/sys/unix"
)

// OpenPTY allocates a pseudo-terminal pair on Linux sized to rows×cols.
func OpenPTY(ctx context.Context, rows, cols int) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "open /dev/ptmx failed")
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		return nil, nil, errors.Wrap(ctx, err, "unlockpt failed")
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		return nil, nil, errors.Wrap(ctx, err, "ptsname failed")
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", number)
	// #nosec G304 -- slavePath is the pty name the kernel returned for our own ptmx fd.
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, errors.Wrapf(ctx, err, "open %s failed", slavePath)
	}
	if err := SetPTYSize(ctx, master, rows, cols); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
