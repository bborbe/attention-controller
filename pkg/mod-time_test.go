// Copyright (c) 2027 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"os"
	"time"

	. "github.com/onsi/gomega"
)

// stampModTime gives path the exact current time as its modification time.
//
// Linux kernels before 6.13 take a file's times from a clock that ticks only
// every few milliseconds. Two writes inside one tick get the same time, so code
// that detects a change by size and modification time correctly sees none, and a
// spec that writes, reads and writes again fails there.
func stampModTime(path string) {
	now := time.Now()
	Expect(os.Chtimes(path, now, now)).To(Succeed())
}
