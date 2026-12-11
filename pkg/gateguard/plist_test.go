// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gateguard_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/gateguard"
)

// fakeRunner simulates plutil and launchctl. It never holds a secret: presence
// is a boolean, exactly as the guard treats it.
type fakeRunner struct {
	present      bool
	calls        []string
	removeErr    error
	extractErr   error
	bootstrapErr error
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	switch {
	case name == "plutil" && contains(args, "-extract"):
		if f.extractErr != nil {
			// A malformed or unreadable plist: plutil fails, but NOT with its
			// absent-key answer. The probe must not read this as "gate off".
			return []byte("Could not extract value, error: parse error"), exitTwo()
		}
		if f.present {
			return nil, nil
		}
		return []byte("No value at that key path"), exitOne()
	case name == "plutil" && contains(args, "-remove"):
		if f.removeErr != nil {
			return nil, f.removeErr
		}
		f.present = false
		return nil, nil
	case name == "launchctl" && contains(args, "print"):
		// The job is gone: bootout's poll ends on the first read.
		return nil, exitOne()
	case name == "launchctl" && contains(args, "bootstrap"):
		if f.bootstrapErr != nil {
			return nil, f.bootstrapErr
		}
		return nil, nil
	case name == "launchctl":
		return nil, nil
	}
	return nil, exitOne()
}

// exitOne returns a real *exec.ExitError, which is what plutil and launchctl
// answer a missing key or an unloaded job with.
func exitOne() error {
	return exec.Command("sh", "-c", "exit 1").Run()
}

// exitTwo returns a real *exec.ExitError for a failure that is NOT the
// absent-key answer.
func exitTwo() error {
	return exec.Command("sh", "-c", "exit 2").Run()
}

// contains reports whether args carries value.
func contains(args []string, value string) bool {
	for _, arg := range args {
		if arg == value {
			return true
		}
	}
	return false
}

// tempPlist creates an empty plist file the guard can stat.
func tempPlist() string {
	dir := GinkgoT().TempDir()
	path := filepath.Join(dir, "com.example.plist")
	Expect(os.WriteFile(path, []byte("plist"), 0o600)).To(Succeed())
	return path
}

var _ = Describe("KeyPresent", func() {
	It("reports a key that is present", func() {
		run := &fakeRunner{present: true}
		present, err := gateguard.KeyPresent(context.Background(), run.run, tempPlist())
		Expect(err).NotTo(HaveOccurred())
		Expect(present).To(BeTrue())
		// The value is discarded: the probe targets /dev/null.
		Expect(run.calls[0]).To(ContainSubstring(os.DevNull))
	})

	It("reports a key that is absent", func() {
		run := &fakeRunner{present: false}
		present, err := gateguard.KeyPresent(context.Background(), run.run, tempPlist())
		Expect(err).NotTo(HaveOccurred())
		Expect(present).To(BeFalse())
	})

	It("fails on a plist it cannot read rather than reporting the key absent", func() {
		// A malformed plist makes plutil exit non-zero with a message that is NOT
		// its absent-key answer. Reading that as "absent" would fail open.
		run := &fakeRunner{extractErr: errors.New("parse error")}
		_, err := gateguard.KeyPresent(context.Background(), run.run, tempPlist())
		Expect(err).To(HaveOccurred())
	})

	It("fails when the plist does not exist", func() {
		run := &fakeRunner{present: true}
		_, err := gateguard.KeyPresent(
			context.Background(), run.run, filepath.Join(GinkgoT().TempDir(), "missing.plist"),
		)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("RemoveKey", func() {
	It("writes a backup and removes the key", func() {
		plist := tempPlist()
		run := &fakeRunner{present: true}
		backup, err := gateguard.RemoveKey(context.Background(), run.run, plist, fixedNow())
		Expect(err).NotTo(HaveOccurred())
		Expect(backup).To(HavePrefix(plist + ".bak-"))
		Expect(backup).To(BeAnExistingFile())
		Expect(strings.Join(run.calls, "\n")).To(ContainSubstring("-remove"))
	})
})
