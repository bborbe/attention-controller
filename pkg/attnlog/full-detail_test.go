// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlog_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

var _ = Describe("FullDetailForItem", func() {
	hookID := func(masked string) string {
		sum := sha256.Sum256([]byte("sid:permission:" + masked))
		return hex.EncodeToString(sum[:])
	}

	DescribeTable("proves a raw detail by the id of either hook",
		func(id, raw, wantFull string) {
			full, ok := attnlog.FullDetailForItem(id, "sid", "permission", raw)
			Expect(ok).To(BeTrue())
			Expect(full).To(Equal(wantFull))
		},
		Entry("python hook, nothing masked",
			hookID("Bash: echo tokens=$(x)"), "Bash: echo tokens=$(x)", "Bash: echo tokens=$(x)"),
		Entry("python hook, masked password",
			hookID("Bash: password: [REDACTED] x"), "Bash: password=hunter2 x",
			"Bash: password: [REDACTED] x"),
		Entry("python hook, masked bearer",
			hookID("Bash: say Bearer [REDACTED]"), "Bash: say bearer abcdefghij",
			"Bash: say Bearer [REDACTED]"),
		Entry("go hook, masked assignment",
			attnlog.EventItemID("sid", "permission", "Bash: export TOKEN=<redacted>"),
			"Bash: export TOKEN=abc", "Bash: export TOKEN=<redacted>"),
	)

	It("refuses a detail that differs only after the hook's cut", func() {
		prefix := "Bash: " + strings.Repeat("a", attnlog.DetailLimit)
		_, ok := attnlog.FullDetailForItem(hookID(prefix+"b"), "sid", "permission", prefix+"c")
		Expect(ok).To(BeFalse())
	})

	It("refuses another session, another kind and an empty id", func() {
		id := hookID("Bash: ls")
		_, ok := attnlog.FullDetailForItem(id, "other", "permission", "Bash: ls")
		Expect(ok).To(BeFalse())
		_, ok = attnlog.FullDetailForItem(id, "sid", "question", "Bash: ls")
		Expect(ok).To(BeFalse())
		_, ok = attnlog.FullDetailForItem("", "sid", "permission", "Bash: ls")
		Expect(ok).To(BeFalse())
	})
})
