// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package version carries the release tag a binary was built from.
//
// It exists so a released binary can answer `--version` with the tag the cask
// installed, which is what makes four separately-built binaries provably one
// release. The value is injected at build time by GoReleaser:
//
//	-ldflags "-X github.com/bborbe/attention-controller/pkg/version.Version={{ .Tag }}"
//
// A local build leaves it at "dev".
//
// ⚠️ This is deliberately not pkg/buildidentity. That package reports the
// commit sha the toolchain stamps from git, which answers "which source was
// this built from". A release tag answers a different question — "which
// release shipped this" — and cannot be derived from the stamp: a tag is a
// name a human gave a commit, not something the commit carries.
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
