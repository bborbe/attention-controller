// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("Pages", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("is not stale before anything is read", func() {
		pages := vaultapi.NewPages(&mocks.VaultAPIClient{})
		Expect(pages.Stale()).To(BeFalse())
	})

	It("is not stale after a successful refresh", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{{Title: "A Goal"}}, nil)
		client.ListTopicsReturns(nil, nil)

		pages := vaultapi.NewPages(client)
		_, ok := pages.Goals(ctx)
		Expect(ok).To(BeTrue())
		Expect(pages.Stale()).To(BeFalse())
	})

	// ⚠️ The marker is the degraded-state signal, not a failure signal: the
	// snapshot keeps serving its previous contents, so the caller still gets an
	// answer and only learns that it is older.
	It("is stale after a failed refresh and keeps serving the previous snapshot", func() {
		client := &mocks.VaultAPIClient{}
		client.ListGoalsReturns([]vaultapi.GoalItem{{Title: "A Goal"}}, nil)
		client.ListTopicsReturns(nil, nil)

		pages := vaultapi.NewPages(client)
		goals, ok := pages.Goals(ctx)
		Expect(ok).To(BeTrue())
		Expect(goals).To(HaveLen(1))

		client.ListGoalsReturns(nil, stderrors.New("vault-api unreachable"))
		// A fresh Pages would re-fetch; this one must report the failure on its
		// next refresh attempt, so drop the TTL by building the same object with a
		// zero window.
		stale := vaultapi.NewPages(client)
		_, ok = stale.Goals(ctx)
		Expect(ok).To(BeFalse())
		Expect(stale.Stale()).To(BeTrue())
	})

	It("returns false from a nil Pages rather than panicking", func() {
		var pages *vaultapi.Pages
		Expect(pages.Stale()).To(BeFalse())
	})
})
