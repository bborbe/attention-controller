// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("fleet manager registry", func() {
	var (
		dir   string
		now   libtime.DateTime
		clock libtime.CurrentDateTimeGetter
	)

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		now = libtime.DateTime(stdtime.Date(2026, 12, 17, 0, 0, 0, 0, stdtime.UTC))
		clock = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
	})

	write := func(name, body string) {
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)).To(Succeed())
	}

	It("TestFleetManagerRegistryReadsTheBranchAndTheBaseName", func() {
		write("fleet-1.json", `{"branch":"fleet","resolved_at":"2026-11-21T10:00:00+01:00"}`)
		write("mgr-1.json", `{"branch":"goal","subject":"Goal A"}`)

		registrations := pkg.NewFleetManagerRegistry(dir, clock).Registrations(context.Background())
		Expect(registrations).To(HaveLen(1))
		// ⚠️ The session id is the file's BASE NAME. The record does not repeat
		// it, so a reader that took it from the JSON would resolve "" and make
		// every registration unusable.
		Expect(registrations[0].SessionID).To(Equal("fleet-1"))
		Expect(registrations[0].ResolvedAt).To(Equal("2026-11-21T10:00:00+01:00"))
	})

	It("TestDefaultWorkerManagerDirIsNotUnderTheAttentionStateDir", func() {
		dir := pkg.DefaultWorkerManagerDir("/home/x")
		Expect(dir).To(Equal("/home/x/.claude/state/worker-manager"))
		// ⚠️ The regression a review caught: joining `worker-manager` onto the
		// ATTENTION state dir names a directory that does not exist. The registry
		// is then always empty, `isFleetManager` always false, and the unowned
		// class is DROPPED instead of routed — with every unit test still green.
		Expect(dir).NotTo(HavePrefix("/home/x/.claude/state/attention/"))
	})

	It("TestFleetManagerRegistryMissingDirectoryIsEmpty", func() {
		Expect(pkg.NewFleetManagerRegistry(filepath.Join(dir, "nope"), clock).
			Registrations(context.Background())).To(BeEmpty())
		Expect(pkg.NewFleetManagerRegistry("", clock).
			Registrations(context.Background())).To(BeEmpty())
	})

	It("TestFleetManagerRegistrySkipsMalformedAndNonFleet", func() {
		write("bad.json", "{not json")
		write("worker.json", `{"branch":"goal"}`)
		Expect(pkg.NewFleetManagerRegistry(dir, clock).
			Registrations(context.Background())).To(BeEmpty())
	})

	It("TestFleetManagerRegistryCachesWithinTTLAndRefreshesAfter", func() {
		write("fleet-1.json", `{"branch":"fleet","resolved_at":"2026-11-21T10:00:00+01:00"}`)
		registry := pkg.NewFleetManagerRegistry(dir, clock)
		Expect(registry.Registrations(context.Background())).To(HaveLen(1))

		write("fleet-2.json", `{"branch":"fleet","resolved_at":"2026-11-21T11:00:00+01:00"}`)
		Expect(registry.Registrations(context.Background())).To(HaveLen(1),
			"a second pass within the TTL re-read the directory")

		now = libtime.DateTime(stdtime.Time(now).Add(121 * stdtime.Second))
		Expect(registry.Registrations(context.Background())).To(HaveLen(2),
			"the cache did not refresh after the TTL elapsed")
	})
})
