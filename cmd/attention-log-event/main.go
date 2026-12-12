// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command attention-log-event is the compiled replacement for the
// attention-log Claude Code hook. It reads one hook payload from stdin and
// writes the attention event store.
//
// ⚠️ The hook contract is exit 0 on malformed or absent input, so a bad payload
// can never block a tool call. Every hook event is handled.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/bborbe/attention-controller/pkg/attnlog"
	"github.com/bborbe/attention-controller/pkg/attnlogpanes"
	"github.com/bborbe/attention-controller/pkg/version"
)

func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "attention-log-event: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	app := attnlog.NewApp()
	app.Panes = attnlogpanes.New(wrapperURL())
	// The Stop branch asks the ledger whether a `pick` closer's producer has a
	// pane, so a card no keystroke can answer is never published. A board that
	// cannot be read leaves the pane unprovable and the card is kept.
	app.Ledger = attnlog.NewHTTPSessionPaneReader("")
	return app.Handle(context.Background(), os.Stdin)
}

// wrapperURL resolves the claude-wrapper base URL the pane listing is read
// through. It defaults to the local daemon, matching the main service's
// ATTENTION_WRAPPER_URL default.
func wrapperURL() string {
	if value := os.Getenv("ATTENTION_WRAPPER_URL"); value != "" {
		return value
	}
	return "http://127.0.0.1:18090"
}
