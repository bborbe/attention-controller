// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy_test

import (
	"context"
	stderrors "errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

var _ = Describe("LaunchctlSupervisor", func() {
	var calls []string
	record := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if len(args) > 0 && args[0] == "print" {
			return nil, stderrors.New("not loaded")
		}
		return nil, nil
	}

	BeforeEach(func() {
		calls = nil
	})

	It("boots out the legacy label before the new label when LegacyLabel is set", func() {
		s := &deploy.LaunchctlSupervisor{
			Label:       "com.github.bborbe.attention-controller",
			LegacyLabel: "com.bborbe.attention-controller",
			Plist:       "/tmp/job.plist",
			UID:         501,
			Run:         record,
			Sleep:       func(time.Duration) {},
		}

		Expect(s.Stop(context.Background())).To(Succeed())

		Expect(calls).To(Equal([]string{
			"launchctl bootout gui/501/com.bborbe.attention-controller",
			"launchctl print gui/501/com.bborbe.attention-controller",
			"launchctl bootout gui/501/com.github.bborbe.attention-controller",
			"launchctl print gui/501/com.github.bborbe.attention-controller",
		}))
	})

	It("does not touch the legacy label when LegacyLabel is empty", func() {
		s := &deploy.LaunchctlSupervisor{
			Label: "com.github.bborbe.attention-controller",
			Plist: "/tmp/job.plist",
			UID:   501,
			Run:   record,
			Sleep: func(time.Duration) {},
		}

		Expect(s.Stop(context.Background())).To(Succeed())

		Expect(calls).To(Equal([]string{
			"launchctl bootout gui/501/com.github.bborbe.attention-controller",
			"launchctl print gui/501/com.github.bborbe.attention-controller",
		}))
	})
})
