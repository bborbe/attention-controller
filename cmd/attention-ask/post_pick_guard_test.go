// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("managerTwoWayRefusal", func() {
	setEnv := func(name, value string) {
		prior, had := os.LookupEnv(name)
		Expect(os.Setenv(name, value)).To(Succeed())
		DeferCleanup(func() {
			if had {
				_ = os.Setenv(name, prior)
			} else {
				_ = os.Unsetenv(name)
			}
		})
	}
	writeWrapper := func(body string) string {
		path := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		Expect(os.WriteFile(path, []byte("#!/usr/bin/env python3\n"+body), 0o755)).
			To(Succeed())
		return path
	}
	const fakeWrapperBody = `
import json, sys
argv = sys.argv[1:]
if argv and argv[0] == "manager-menu-guard":
    cmd = argv[1] if len(argv) > 1 else ""
    if cmd == "--registry-entry":
        sid = argv[2]
        print(json.dumps({"sessionId": sid}) if sid == "mgr1" else "null")
    elif cmd == "--vault-page-names":
        print(json.dumps({"topics": {}, "goals": {}}))
    elif cmd == "--manager-arm":
        entry = json.load(sys.stdin)
        print(json.dumps("fleet" if entry.get("sessionId") == "mgr1" else None))
    elif cmd == "--check-labels":
        labels = json.load(sys.stdin)
        print(json.dumps([None for _ in labels]))
elif argv and argv[0] == "manager-pick-guard":
    if "--payload" in argv:
        print("payload must not be passed in argv", file=sys.stderr)
        sys.exit(3)
    body = json.load(sys.stdin)
    payload = body.get("payload", "")
    if "NO_ALLOW" in payload:
        print(json.dumps({"class": "start-session", "door": "two-way"}))
    elif "BROKEN" in payload:
        sys.exit(1)
    elif "TWO_WAY" in payload:
        print(json.dumps({"class": "start-session", "door": "two-way", "allow": False, "reason": "x"}))
    else:
        print(json.dumps({"class": "approve-task", "door": "protected", "allow": True}))
`

	It("refuses a two-way question for a manager and reads the payload on stdin", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		refusal := managerTwoWayRefusal("TWO_WAY: start the task", "dk1", "mgr1")
		Expect(refusal).To(ContainSubstring("two-way question"))
		Expect(refusal).To(ContainSubstring("start-session"))
	})

	It("allows a protected question", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		Expect(managerTwoWayRefusal("approve the task", "dk1", "mgr1")).To(BeEmpty())
	})

	It("fails open when the verdict has no allow field", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		Expect(managerTwoWayRefusal("NO_ALLOW question", "dk1", "mgr1")).To(BeEmpty())
	})

	It("fails open when the guard exits non-zero", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		Expect(managerTwoWayRefusal("BROKEN question", "dk1", "mgr1")).To(BeEmpty())
	})

	It("fails open when the wrapper binary is missing", func() {
		setEnv("CLAUDE_WRAPPER_BIN", filepath.Join(GinkgoT().TempDir(), "missing"))
		Expect(managerTwoWayRefusal("TWO_WAY: start the task", "dk1", "mgr1")).To(BeEmpty())
	})

	It("does not refuse a non-manager producer", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		Expect(managerTwoWayRefusal("TWO_WAY: start the task", "dk1", "worker1")).To(BeEmpty())
	})

	It("is empty for an empty payload or producer", func() {
		setEnv("CLAUDE_WRAPPER_BIN", writeWrapper(fakeWrapperBody))
		Expect(managerTwoWayRefusal("", "dk1", "mgr1")).To(BeEmpty())
		Expect(managerTwoWayRefusal("TWO_WAY", "dk1", "")).To(BeEmpty())
	})
})
