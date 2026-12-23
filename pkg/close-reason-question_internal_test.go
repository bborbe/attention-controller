// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("question close reasons", func() {
	It("registers all six as legal close reasons", func() {
		for _, reason := range []CloseReason{
			QuestionRefusedCloseReason,
			QuestionCancelledCloseReason,
			QuestionTimedOutCloseReason,
			QuestionAnsweredElsewhereCloseReason,
			QuestionSessionEndedCloseReason,
			QuestionEndedCloseReason,
		} {
			Expect(AvailableCloseReasons.Contains(reason)).To(BeTrue(), reason.String())
			Expect(reason.Validate(context.Background())).To(BeNil(), reason.String())
		}
	})
})
