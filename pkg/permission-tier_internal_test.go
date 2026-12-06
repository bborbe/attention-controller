// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// stubPermissionTier stands in for the classifier in the internal specs that
// push a permission card and care about ownership: a permission card reaches its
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

// managerTierInternal answers every payload at the manager tier.
func managerTierInternal() *stubPermissionTier {
	return &stubPermissionTier{tier: RoutineBashTierManager}
}

var _ PermissionTierer = (*stubPermissionTier)(nil)
