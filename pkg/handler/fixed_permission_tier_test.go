// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"

	"github.com/bborbe/attention-controller/pkg"
)

// fixedPermissionTierer rates every payload `manager`, so a permission card
// falls through to its structural owner (fixedOwnerTier → goal:Some Goal)
// instead of the operator. That is the shape a production store carries for a
// manager-tier gate, and it keeps these handler fixtures answerable by a lower
// arm — an operator-target permission card refuses one (operator-tier gate).
type fixedPermissionTierer struct{}

var _ pkg.PermissionTierer = fixedPermissionTierer{}

func (fixedPermissionTierer) ClassifyPayload(context.Context, string) (string, error) {
	return pkg.RoutineBashTierManager, nil
}

// managerTierStoreOptions wires the owner tier and the classifier a manager-tier
// permission card needs. Pair it with the store's constructor options.
func managerTierStoreOptions() []pkg.AttentionStoreOption {
	return []pkg.AttentionStoreOption{
		pkg.WithOwnerTier(fixedOwnerTier{target: pkg.Target("goal:Some Goal")}),
		pkg.WithPermissionTier(fixedPermissionTierer{}),
	}
}
