// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("kept-answer flood collaborators", func() {
	var ctx context.Context

	BeforeEach(func() { ctx = context.Background() })

	DescribeTable("signals a prepare only when it retired a notice",
		func(changed bool, err error, signals int) {
			inner := &mocks.AttentionStore{}
			inner.PrepareUndeliveredNoticesReturns(changed, err)
			notifier := pkg.NewAttentionChangeNotifier()
			changes, unsubscribe := notifier.Subscribe()
			defer unsubscribe()

			got, gotErr := pkg.NewNotifyingAttentionStore(
				inner, notifier,
			).PrepareUndeliveredNotices(ctx)

			Expect(got).To(Equal(changed && err == nil))
			Expect(gotErr != nil).To(Equal(err != nil))
			Expect(changes).To(HaveLen(signals))
		},
		Entry("retired", true, nil, 1),
		Entry("nothing to retire", false, nil, 0),
		Entry("failed", false, errors.New("write failed"), 0),
	)

	DescribeTable("reads the last turn end from the ledger row",
		func(ended *libtime.DateTime, found bool, err error, expected *libtime.DateTime) {
			ledger := &mocks.SessionLedgerRowReader{}
			ledger.GetReturns(pkg.SessionLedgerEntry{EndedAt: ended}, found, err)

			got, gotFound, gotErr := pkg.NewLedgerLastTurnEndLookup(ledger).
				LastTurnEndedAt(ctx, "session-1")

			Expect(got).To(Equal(expected))
			Expect(gotFound).To(Equal(found), "a row without an end is not a missing row")
			Expect(gotErr != nil).To(Equal(err != nil))
		},
		Entry("ended", endedAtFixture(), true, nil, endedAtFixture()),
		Entry("still running", nil, true, nil, nil),
		Entry("zero end", &libtime.DateTime{}, true, nil, nil),
		Entry("no row", nil, false, nil, nil),
		Entry("read error", nil, false, errors.New("read failed"), nil),
	)
})

func endedAtFixture() *libtime.DateTime {
	at := libtime.DateTimeFromUnixMicro(1798000000000000)
	return &at
}
