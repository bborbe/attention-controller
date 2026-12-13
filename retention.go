// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// The two retention-window parsers live here rather than in main.go, which is
// held under the repo's 2000-line limit by a lint rule — the ledger window and
// its parser pushed it over, so both parsers moved out together.

// parseSessionLedgerRetention resolves the session-ledger list window.
//
// ⚠️ **A zero or negative retention is a startup error, not "serve everything".**
// The window bounds what the LIST endpoint answers, and a value that silently
// served nothing would look like an empty fleet — the collapse the store's own
// `nil`-versus-`{}` rule exists to prevent.
//
// An EMPTY value is different from zero: it means "no window", the behaviour
// before this bound existed, so a caller that builds the application without the
// flag (a test fixture, a second binary) keeps serving every row rather than
// failing to start.
func parseSessionLedgerRetention(
	ctx context.Context,
	raw string,
) (*libtime.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		unbounded := libtime.Duration(0)
		return &unbounded, nil
	}
	retention, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse session ledger retention '%s' failed", raw)
	}
	if *retention <= 0 {
		return nil, errors.Errorf(
			ctx, "session ledger retention must be positive, got '%s'", raw,
		)
	}
	return retention, nil
}

// parseSessionHeartbeatRetention resolves the session-heartbeat retention bound
// and refuses a non-positive one.
//
// ⚠️ **A zero or negative retention is a startup error, not a value to accept.**
// The prune compares `at` against `now - retention`, so either value makes every
// row expired on the first reconcile — deleting the whole store at startup,
// including rows a reader still needs. Same rule, same reason as the sibling
// window parser.
func parseSessionHeartbeatRetention(
	ctx context.Context,
	raw string,
) (*libtime.Duration, error) {
	retention, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "parse session heartbeat retention '%s' failed", raw)
	}
	if *retention <= 0 {
		return nil, errors.Errorf(
			ctx, "session heartbeat retention must be positive, got '%s'", raw,
		)
	}
	return retention, nil
}
