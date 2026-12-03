// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package version

import (
	"fmt"
	"io"
)

// Version is the release tag this binary was built from. It is overridden at
// build time via ldflags and defaults to "dev" for a local build.
var Version = "dev"

// PrintIfRequested writes the version when args ask for it and reports whether
// it did.
//
// Each entry point calls it before its own flag parser runs, so `--version`
// never reaches a parser that would reject it as an unknown flag. Both the
// single- and double-dash spellings are accepted. `-v` is deliberately not:
// the root command already uses it for verbosity.
func PrintIfRequested(w io.Writer, args []string) bool {
	for _, arg := range args {
		switch arg {
		case "--version", "-version":
			fmt.Fprintln(w, Version)
			return true
		}
	}
	return false
}
