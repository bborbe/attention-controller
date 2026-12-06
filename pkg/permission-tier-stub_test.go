// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	"github.com/bborbe/attention-controller/pkg"
)

// stubPermissionTier stands in for the classifier in the specs that push a
// permission card and care about ownership: a permission card reaches its
// structural owner only on a manager-tier verdict, so those fixtures must say so
// explicitly rather than rely on the tierer being absent.
type stubPermissionTier struct {
	tier  string
	err   error
	calls int
}

func (s *stubPermissionTier) ClassifyPayload(
	_ context.Context,
	_ string,
) (string, error) {
	s.calls++
	return s.tier, s.err
}

// managerTier answers every payload at the manager tier.
func managerTier() *stubPermissionTier {
	return &stubPermissionTier{tier: pkg.RoutineBashTierManager}
}

var _ pkg.PermissionTierer = (*stubPermissionTier)(nil)
