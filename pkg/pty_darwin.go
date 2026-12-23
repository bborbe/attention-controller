// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package pkg

import (
	"bytes"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openPTY allocates a pseudo-terminal pair on macOS.
func openPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	if _, _, errno := unix.Syscall(
		unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYGRANT, 0,
	); errno != 0 {
		_ = master.Close()
		return nil, nil, errno
	}
	if _, _, errno := unix.Syscall(
		unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYUNLK, 0,
	); errno != 0 {
		_ = master.Close()
		return nil, nil, errno
	}
	var name [128]byte
	if _, _, errno := unix.Syscall(
		unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0])),
	); errno != 0 {
		_ = master.Close()
		return nil, nil, errno
	}
	slavePath := string(name[:bytes.IndexByte(name[:], 0)])
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
