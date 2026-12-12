// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
)

// Pane is one WezTerm pane, reduced to the fields this package actually reads.
// The listing carries seventeen fields; nothing else here is read.
type Pane struct {
	// PaneID is WezTerm's pane number. It is an integer in the listing, and it
	// is a lease rather than an identifier — WezTerm renumbers and reuses it
	// across tab moves and restarts, which is why existence alone proves
	// nothing and Title is the field that does the work.
	PaneID int `json:"pane_id"`
	// Title is the pane's title, which Claude Code prefixes with a status glyph
	// (`✳ ◐ ◑ ◒ ◓ ⠿ …`). It is compared against a session's name after that
	// glyph is stripped from both sides.
	Title string `json:"title"`
	// TTYName is the pane's tty device, e.g. `/dev/ttys004`. It is read for one
	// reason: delivery proves the pane is still the session's, and activation
	// resolves the pane against this listing. It is a device path, not a
	// credential and not a title — never render it on a card.
	TTYName string `json:"tty_name"`
}

//counterfeiter:generate -o ../mocks/pane-lister.go --fake-name PaneLister . PaneLister

// PaneLister lists the WezTerm panes on this host.
//
// It is an interface because the listing is a request against claude-wrapper,
// which owns the terminal multiplexer, and the store must not require one: a
// store running for k8s agents, cron jobs or dark-factory runs has no WezTerm at
// all. On such a host the listing cannot be read, the error is surfaced rather
// than swallowed, and every pane then renders **absent** — no pane claim is made
// at all, which is the correct rendering for a value that cannot be resolved.
type PaneLister interface {
	// List returns the panes keyed by pane id, or an error when the listing
	// could not be read at all.
	//
	// ⚠️ The error is not decoration and must not be flattened into an empty
	// map. "No panes" and "could not ask" are different facts, and only the
	// first one licenses a claim about a pane: an empty listing read
	// successfully proves a recorded pane is gone, while a failed read proves
	// nothing. Collapsing them renders `unroutable` — which asserts the pane
	// does not resolve to this session — on a host where the question was never
	// answerable.
	List(ctx context.Context) (map[int]Pane, error)
}
