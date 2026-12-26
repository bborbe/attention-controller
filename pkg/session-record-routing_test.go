// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("Session record routing helpers", func() {
	DescribeTable(
		"RoutesToOperator",
		func(role pkg.SessionRecordRole, owner string, want bool) {
			record := pkg.SessionRecord{Role: role, Owner: owner}
			Expect(record.RoutesToOperator()).To(Equal(want))
		},
		Entry("operator owner", pkg.WorkerSessionRecordRole, "operator", true),
		Entry(
			"missing role routes to operator (R16)",
			pkg.SessionRecordRole(""),
			"goal:Some Goal",
			true,
		),
		Entry("missing owner routes to operator (R16)", pkg.WorkerSessionRecordRole, "", true),
		Entry("both missing routes to operator (R16)", pkg.SessionRecordRole(""), "", true),
		Entry(
			"goal owner routes to the manager",
			pkg.WorkerSessionRecordRole,
			"goal:Some Goal",
			false,
		),
		Entry(
			"topic owner routes to the manager",
			pkg.WorkerSessionRecordRole,
			"topic:Some Topic",
			false,
		),
		Entry(
			"fleet owner routes to the fleet manager",
			pkg.WorkerSessionRecordRole,
			"fleet",
			false,
		),
	)

	DescribeTable("QuestionChannelCarriesPermissionControls",
		func(channel pkg.SessionRecordQuestionChannel, want bool) {
			Expect(pkg.QuestionChannelCarriesPermissionControls(channel)).To(Equal(want))
		},
		Entry("permission-tool", pkg.PermissionToolSessionRecordQuestionChannel, true),
		Entry("hook-permission", pkg.HookPermissionSessionRecordQuestionChannel, true),
		Entry("pane", pkg.PaneSessionRecordQuestionChannel, false),
		Entry("none", pkg.NoSessionRecordQuestionChannel, false),
		Entry("ask-hook", pkg.AskHookSessionRecordQuestionChannel, false),
		Entry("stdin", pkg.StdinSessionRecordQuestionChannel, false),
	)
})
