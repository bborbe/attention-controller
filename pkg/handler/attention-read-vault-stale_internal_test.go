// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// staleResolver is a ProvenanceResolver that also reports a fixed vault-stale
// verdict, which is the optional capability vaultStale reads.
type staleResolver struct {
	stale bool
}

// Resolve implements pkg.ProvenanceResolver; the board-stale question never
// reaches it.
func (r staleResolver) Resolve(context.Context, pkg.Items) pkg.Provenances {
	return pkg.Provenances{}
}

// VaultStale implements the optional capability.
func (r staleResolver) VaultStale() bool { return r.stale }

// freshResolver is a resolver WITHOUT the optional capability — the shape a mock
// or a host with no configured vault has.
type freshResolver struct{}

// Resolve implements pkg.ProvenanceResolver.
func (freshResolver) Resolve(context.Context, pkg.Items) pkg.Provenances {
	return pkg.Provenances{}
}

// stalePages returns a snapshot whose most recent refresh failed.
func stalePages() *vaultapi.Pages {
	client := &mocks.VaultAPIClient{}
	client.ListGoalsReturns(nil, stderrors.New("vault-api unreachable"))
	client.ListTopicsReturns(nil, stderrors.New("vault-api unreachable"))
	pages := vaultapi.NewPages(client)
	// Force the first refresh, which fails and records the error.
	pages.GoalByTitle(context.Background(), "anything")
	return pages
}

// freshPages returns a snapshot that loaded cleanly.
func freshPages() *vaultapi.Pages {
	client := &mocks.VaultAPIClient{}
	client.ListGoalsReturns(nil, nil)
	client.ListTopicsReturns(nil, nil)
	pages := vaultapi.NewPages(client)
	pages.GoalByTitle(context.Background(), "anything")
	return pages
}

var _ = Describe("vaultStale", func() {
	It("reports stale when the goal and topic snapshot is stale", func() {
		Expect(vaultStale(stalePages(), freshResolver{})).To(BeTrue())
	})

	It("reports stale when the task index is stale and the snapshot is not", func() {
		Expect(vaultStale(freshPages(), staleResolver{stale: true})).To(BeTrue())
	})

	It("reports fresh when neither read is stale", func() {
		Expect(vaultStale(freshPages(), staleResolver{stale: false})).To(BeFalse())
	})

	It("reports fresh for a resolver that does not expose the capability", func() {
		Expect(vaultStale(freshPages(), freshResolver{})).To(BeFalse())
	})

	It("reports fresh when there is no snapshot at all", func() {
		Expect(vaultStale(nil, freshResolver{})).To(BeFalse())
	})
})
