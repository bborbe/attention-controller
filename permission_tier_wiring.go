// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/attention-controller/pkg"
)

// permissionTierStoreOption builds the store's permission-tier option from the
// same setting the routine settle arm reads.
//
// ⚠️ It lives here rather than in main.go because main.go sits at the
// file-length limit.
//
// ⚠️ The option is ALWAYS appended, even when the setting resolves to no
// classifier: "off" must reach the store as a wired-but-off tierer (nil), which
// sends a permission card to the operator. Omitting the option would leave the
// store on the pre-change fall-through to ownership, where a manager absorbs an
// operator-tier card — the defect this row exists to close.
func permissionTierStoreOption(setting string) pkg.AttentionStoreOption {
	return pkg.WithPermissionTier(pkg.NewDefaultPermissionTierer(setting))
}

// registerPermissionClassifierMetrics registers the permission classifier's
// availability gauge on the default registry — the one /metrics serves and the
// push job forwards. It lives here rather than in main.go because
// createStoreDeps sits at the funlen limit.
func registerPermissionClassifierMetrics(setting string) {
	pkg.RegisterRoutineBashClassifierMetrics(prometheus.DefaultRegisterer, setting)
}
