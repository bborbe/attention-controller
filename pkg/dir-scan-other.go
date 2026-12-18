// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !darwin

package pkg

import "context"

// bulkScanDirPlatform reports that no bulk directory scan exists on this
// platform; scanDirEntries then uses the per-entry stat fallback.
func bulkScanDirPlatform(_ context.Context, _ string) ([]dirScanEntry, error) {
	return nil, errDirScanBulkUnsupported
}
