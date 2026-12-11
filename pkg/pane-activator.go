// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
)

// PaneActivator brings a WezTerm pane forward: it activates the pane inside
// WezTerm and raises the OS window.
//
// ⚠️ It exists so the store performs the jump **in-process**. The capability is
// one interface rather than a call buried in a handler, which is also what makes
// it testable without a live WezTerm. The implementation lives in claude-wrapper,
// which owns sessions and panes; this process reaches it over HTTP (see
// PaneClient) rather than shelling out to `wezterm cli` itself.
//
//counterfeiter:generate -o ../mocks/pane-activator.go --fake-name PaneActivator . PaneActivator
type PaneActivator interface {
	// Activate brings pane forward. It returns an error when the pane cannot be
	// resolved or activated, so a caller reports a failed jump rather than a
	// silent no-op.
	//
	// ⚠️ The pane id is a lease, not an identifier — WezTerm renumbers and reuses
	// it across tab moves and restarts — so the wrapper resolves it against the
	// LIVE pane list rather than trusting it. A pane that does not resolve
	// activates nothing and says so.
	Activate(ctx context.Context, pane string) error
}

// NewWrapperPaneActivator creates the activator over the claude-wrapper pane
// client. The same client that lists panes also activates them, so the pane
// resolution and the activation share one failure path.
func NewWrapperPaneActivator(client *PaneClient) PaneActivator {
	return client
}
