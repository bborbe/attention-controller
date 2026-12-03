// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"

	"github.com/bborbe/service"

	"github.com/bborbe/attention-controller/pkg/version"
)

// runMain answers `--version` before the service parses its flags, then hands
// off to service.Main.
//
// It lives in this file rather than main.go because main.go sits at revive's
// 2000-line file-length limit; the guard is three lines that would tip it over.
func runMain(ctx context.Context, app *application) int {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return 0
	}
	return service.Main(ctx, app, &app.SentryDSN, &app.SentryProxy)
}
