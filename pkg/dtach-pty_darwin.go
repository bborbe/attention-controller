// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package pkg

import (
	"bytes"
	"context"
	"os"
	"unsafe"

	"github.com/bborbe/errors"
	"golang.org/x/sys/unix"
)

// OpenPTY allocates a pseudo-terminal pair on macOS sized to rows×cols.
func OpenPTY(ctx context.Context, rows, cols int) (*os.File, *os.File, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "open /dev/ptmx failed")
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		unix.Close(fd)
		return nil, nil, errors.Wrap(ctx, err, "grantpt failed")
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		unix.Close(fd)
		return nil, nil, errors.Wrap(ctx, err, "unlockpt failed")
	}
	var name [128]byte
	if _, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		uintptr(fd),
		uintptr(unix.TIOCPTYGNAME),
		uintptr(unsafe.Pointer(&name[0])),
	); errno != 0 {
		unix.Close(fd)
		return nil, nil, errors.Wrap(ctx, errno, "ptsname failed")
	}
	slavePath := cString(name[:])
	// #nosec G304 -- slavePath is the pty name the kernel returned for our own ptmx fd.
	slaveFD, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(fd)
		return nil, nil, errors.Wrapf(ctx, err, "open %s failed", slavePath)
	}
	master := os.NewFile(uintptr(fd), "/dev/ptmx")
	slave := os.NewFile(uintptr(slaveFD), slavePath)
	if err := SetPTYSize(ctx, master, rows, cols); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

// cString trims a NUL-terminated byte buffer.
func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}
