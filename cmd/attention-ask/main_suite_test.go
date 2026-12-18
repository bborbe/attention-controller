// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAttentionAsk(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "attention-ask Suite")
}

// Isolate the post routing guards from the real vault and claude-supervisor
// scripts: every spec gets empty temp dirs unless it overrides them.
var _ = BeforeEach(func() {
	absentRoot := GinkgoT().TempDir() + "/obsidian-absent"
	Expect(os.Setenv("OBSIDIAN_DIR", absentRoot)).To(Succeed())
	Expect(os.Setenv("ATTENTION_SUPERVISOR_SCRIPTS_DIR", GinkgoT().TempDir())).To(Succeed())
	Expect(os.Setenv("CLAUDE_SESSIONS_DIR", GinkgoT().TempDir())).To(Succeed())
	Expect(os.Setenv("ATTENTION_STATE_DIR", GinkgoT().TempDir())).To(Succeed())
	Expect(os.Setenv("SUPERVISOR_WORKER_MANAGER_DIR", GinkgoT().TempDir())).To(Succeed())
	Expect(os.Setenv("CLAUDE_WRAPPER_BIN", GinkgoT().TempDir()+"/claude-wrapper-absent")).
		To(Succeed())
	Expect(os.Unsetenv("CLAUDE_CODE_SESSION_ID")).To(Succeed())
	DeferCleanup(func() {
		_ = os.Unsetenv("OBSIDIAN_DIR")
		_ = os.Unsetenv("ATTENTION_SUPERVISOR_SCRIPTS_DIR")
		_ = os.Unsetenv("CLAUDE_SESSIONS_DIR")
		_ = os.Unsetenv("ATTENTION_STATE_DIR")
		_ = os.Unsetenv("SUPERVISOR_WORKER_MANAGER_DIR")
		_ = os.Unsetenv("CLAUDE_WRAPPER_BIN")
		_ = os.Unsetenv("CLAUDE_CODE_SESSION_ID")
	})
})
