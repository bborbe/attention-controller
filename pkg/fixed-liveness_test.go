// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	"github.com/bborbe/attention-controller/pkg"
)

// fixedLiveness reports a scripted liveness verdict.
type fixedLiveness struct {
	live bool
}

func (l *fixedLiveness) IsLive(_ context.Context, _ string) bool {
	return l.live
}

func (l *fixedLiveness) Liveness(ctx context.Context, sessionID string) pkg.SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return pkg.LiveSessionLiveness
	}
	return pkg.ExitedSessionLiveness
}
