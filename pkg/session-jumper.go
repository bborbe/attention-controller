// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
)

//counterfeiter:generate -o ../mocks/session-jumper.go --fake-name SessionJumper . SessionJumper

// SessionJumper brings the terminal tab of a session forward by its session id.
//
// It is the board's fallback for a session no WezTerm pane shows: claude-wrapper
// then looks for the tab in the other terminals it knows. A session with a pane
// goes through PaneActivator.
type SessionJumper interface {
	// JumpSession focuses the session's tab. It returns an error when no terminal
	// shows the session, so a failed jump is reported and never silent.
	JumpSession(ctx context.Context, sessionID string) error
}
