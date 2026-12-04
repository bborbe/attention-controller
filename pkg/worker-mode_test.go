// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("worker mode", func() {
	item := func(mode pkg.WorkerMode) pkg.Item {
		return pkg.Item{ItemID: "item-1", WorkerMode: mode}
	}

	// The predicate the claimless-answer rule is written on: a headless worker
	// has no pane and no keystroke channel, so a claimless answer is the only
	// way its gate can be settled.
	It("admits a claimless answer for a headless worker", func() {
		Expect(item(pkg.HeadlessWorkerMode).AdmitsClaimlessAnswer()).To(BeTrue())
	})

	It("refuses a claimless answer for an interactive worker", func() {
		Expect(item(pkg.InteractiveWorkerMode).AdmitsClaimlessAnswer()).To(BeFalse())
	})

	// ⚠️ Legacy is admitted and counted, never dropped: refusing a card created
	// before the field existed would strand every pre-existing card at deploy.
	It("admits a claimless answer for a legacy card with no stored mode", func() {
		legacy := item("")
		Expect(legacy.AdmitsClaimlessAnswer()).To(BeTrue())
		Expect(legacy.IsLegacyWorkerMode()).To(BeTrue())
	})

	It("rejects an unknown declared mode", func() {
		Expect(pkg.WorkerMode("something-new").Validate(context.Background())).NotTo(Succeed())
	})

	It("accepts the two modes a producer may declare", func() {
		Expect(pkg.HeadlessWorkerMode.Validate(context.Background())).To(Succeed())
		Expect(pkg.InteractiveWorkerMode.Validate(context.Background())).To(Succeed())
	})
})
