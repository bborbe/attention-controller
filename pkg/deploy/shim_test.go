// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

var _ = Describe("ResolveProgram", func() {
	// goBinary is the test binary itself: a real Go executable carrying a VCS
	// stamp, which is what the resolver reads. It avoids fabricating a fake
	// binary shape the resolver would never see in production.
	goBinary := func() string {
		exe, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		return exe
	}

	writeScript := func(content string) string {
		path := filepath.Join(GinkgoT().TempDir(), "attention-controller.sh")
		Expect(os.WriteFile(path, []byte(content), 0o755)).To(Succeed())
		return path
	}

	writePlistFor := func(program string) string {
		path := filepath.Join(GinkgoT().TempDir(), "job.plist")
		content := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>ProgramArguments</key><array><string>` +
			program + `</string><string>-v=2</string></array></dict></plist>`
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		return path
	}

	It("returns a Go binary program path unchanged", func() {
		resolved, err := deploy.ResolveProgram(context.Background(), goBinary())

		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(Equal(goBinary()))
	})

	// The sign-at-launch shim execs the signed copy first and falls back to its
	// source binary last. The source is the build the next launch will sign and
	// serve; the .signed copy may still be the previous build until the shim
	// runs, so the resolver must pick the source even when both are Go binaries.
	It("follows a sign-at-launch shim to its source binary, not the .signed copy", func() {
		dir := GinkgoT().TempDir()
		exe, err := os.ReadFile(goBinary())
		Expect(err).NotTo(HaveOccurred())
		source := filepath.Join(dir, "attention-controller")
		Expect(os.WriteFile(source, exe, 0o755)).To(Succeed())
		Expect(os.WriteFile(source+".signed", exe, 0o755)).To(Succeed())
		shim := writeScript("#!/bin/bash\n" +
			"set -euo pipefail\n" +
			"BIN=" + source + "\n" +
			"SIGNED=\"$BIN.signed\"\n" +
			"if [ -x \"$SIGNED\" ]; then\n" +
			"  exec \"$SIGNED\" \"$@\"\n" +
			"fi\n" +
			"exec \"$BIN\" \"$@\"\n")

		resolved, err := deploy.ResolveProgram(context.Background(), shim)

		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(Equal(source))
		// The raw ProgramArguments[0] resolution stops at the shim script — the
		// value this resolver exists to get past.
		raw, err := deploy.ProgramPath(context.Background(), writePlistFor(shim))
		Expect(err).NotTo(HaveOccurred())
		Expect(raw).To(Equal(shim))
	})

	It("follows a plain shim whose single exec names the binary directly", func() {
		shim := writeScript("#!/bin/bash\nexec " + goBinary() + " \"$@\"\n")

		resolved, err := deploy.ResolveProgram(context.Background(), shim)

		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(Equal(goBinary()))
	})

	It("refuses a file that is neither a Go binary nor a shim", func() {
		path := filepath.Join(GinkgoT().TempDir(), "notes.txt")
		Expect(os.WriteFile(path, []byte("not a program\n"), 0o600)).To(Succeed())

		_, err := deploy.ResolveProgram(context.Background(), path)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no exec target"))
	})

	It("refuses a shim whose exec targets are not Go binaries", func() {
		shim := writeScript("#!/bin/bash\nexec /nonexistent/not-a-binary \"$@\"\n")

		_, err := deploy.ResolveProgram(context.Background(), shim)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("none of its exec targets"))
	})

	It("refuses a missing program path", func() {
		_, err := deploy.ResolveProgram(
			context.Background(), filepath.Join(GinkgoT().TempDir(), "absent"),
		)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("read program"))
	})
})

var _ = Describe("GuardInstallPath", func() {
	It("passes when the install destination is the binary the job runs", func() {
		Expect(deploy.GuardInstallPath(
			context.Background(),
			"/Users/test/.local/bin/attention-controller",
			"/Users/test/.local/bin/attention-controller",
		)).To(Succeed())
	})

	It("refuses a destination the job never runs and names both paths", func() {
		err := deploy.GuardInstallPath(
			context.Background(),
			"/opt/homebrew/bin/attention-controller",
			"/Users/test/.local/bin/attention-controller",
		)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("/opt/homebrew/bin/attention-controller"))
		Expect(err.Error()).To(ContainSubstring("/Users/test/.local/bin/attention-controller"))
		Expect(err.Error()).To(ContainSubstring("brew upgrade --cask attention-controller"))
	})
})
