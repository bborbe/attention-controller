// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("DefaultStateRoot", func() {
	It("resolves outside the shared ~/.claude/state tree", func() {
		root := DefaultStateRoot("/home/someone")
		Expect(root).To(Equal(filepath.Join(
			"/home/someone", "Library", "Application Support", "attention-controller",
		)))
		Expect(root).NotTo(ContainSubstring(filepath.Join(".claude", "state")))
	})
})
