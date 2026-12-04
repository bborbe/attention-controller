// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package windows_test

import (
	"context"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/validation"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/windows"
)

var _ = Describe("Windows", func() {
	Context("the shipped definition", func() {
		It("satisfies R17", func() {
			Expect(windows.Default.Validate(context.Background())).To(Succeed())
		})

		It("gives the tab hook a window that outlasts the goal+topic route", func() {
			Expect(windows.Default.TabHook()).
				To(BeNumerically(">=", windows.Default.GoalRouteSum(true)))
		})

		It("gives the headless park a window that outlasts the goal+topic route", func() {
			Expect(windows.Default.HeadlessPark()).
				To(BeNumerically(">=", windows.Default.GoalRouteSum(true)))
		})
	})

	Context("route sums", func() {
		It("sums goal, topic and fleet for a goal that declares a topic", func() {
			Expect(windows.Default.GoalRouteSum(true)).To(Equal(
				windows.Default.Goal() + windows.Default.Topic() + windows.Default.Fleet(),
			))
		})

		It("skips the topic rung for a goal that declares none", func() {
			Expect(windows.Default.GoalRouteSum(false)).To(Equal(
				windows.Default.Goal() + windows.Default.Fleet(),
			))
		})

		It("sums topic and fleet for a topic target", func() {
			Expect(windows.Default.TopicRouteSum()).To(Equal(
				windows.Default.Topic() + windows.Default.Fleet(),
			))
		})
	})

	Context("Validate", func() {
		It("refuses a tab hook below the longest route", func() {
			definition := windows.Default
			definition.TabHookSeconds = int64(definition.MaxRouteSum()/time.Second) - 1
			err := definition.Validate(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("refuses a headless park below the longest route", func() {
			definition := windows.Default
			definition.HeadlessParkSeconds = int64(definition.MaxRouteSum()/time.Second) - 1
			err := definition.Validate(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, validation.Error)).To(BeTrue())
		})

		It("refuses a non-positive window", func() {
			definition := windows.Default
			definition.GoalSeconds = 0
			Expect(definition.Validate(context.Background())).NotTo(Succeed())
		})
	})
})
