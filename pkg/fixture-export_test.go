// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// FixtureVaultClient exposes fixtureVaultClient to the external test package
// (package pkg_test), which builds the same vault-api-backed index over the
// same fixture. It exists only in the test build, so production cannot reach a
// frontmatter parser through it.
var FixtureVaultClient = fixtureVaultClient
