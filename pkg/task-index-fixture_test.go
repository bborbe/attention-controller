// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

// fixtureTaskIndex builds the vault-api-backed task index over a spec's own
// vault fixture.
//
// ⚠️ The client is package pkg's own fixture reader (test build only), so the
// specs keep their "write a vault, ask the index" shape and the frontmatter
// knowledge stays at the fixture boundary rather than being re-implemented here
// with a weaker parser.
func fixtureTaskIndex(dir string, clock libtime.CurrentDateTimeGetter) pkg.TaskIndex {
	// ⚠️ The name is non-empty on purpose. An empty vault name is the documented
	// "no vault-api read" state and now short-circuits the index, so a fixture
	// that passed "" would silently build an empty index and every resolution
	// spec would fail. The fixture client ignores the name; this keeps the
	// helper on the reading path it exists to exercise.
	return pkg.NewVaultAPITaskIndex(
		context.Background(),
		pkg.FixtureVaultClient(dir),
		"fixture",
		clock,
	)
}
