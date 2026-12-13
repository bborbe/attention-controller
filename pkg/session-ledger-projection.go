// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
)

// SessionLedgerIdentityProjection is the wire shape of the spawn ledger's
// identity projection: one row reduced to the six fields a counting caller needs.
//
// ⚠️ **It is the ONLY projection this service serves, and that is a cost
// decision rather than a limit of the idea.** A general field mask would make
// the fragment cache's key space unbounded — one entry per distinct `?fields=`
// value — which the efficiency guide rejects outright, and a per-request
// re-marshal would put back the allocation this endpoint exists to remove. The
// six fields are exactly what claude-supervisor's `LedgerIdentity` declares, so
// the one caller that needs a projection is served and nothing else is invited.
//
// ⚠️ **It drops `result`, which is 75.39 % of the live body on its own**
// (measured 2026-12-12: 9 019 rows, 22 180 604 bytes), and it drops
// `parked_permission` too. Neither is an identity field and the census counts
// neither; dropping them is what makes the projection 9.48 % of the whole array.
type SessionLedgerIdentityProjection struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
	Role      string `json:"role"`
	Mode      string `json:"mode"`
	Cwd       string `json:"cwd"`
	Label     string `json:"label"`
}

// IdentityProjection returns the row reduced to the identity projection.
func (e SessionLedgerEntry) IdentityProjection() SessionLedgerIdentityProjection {
	return SessionLedgerIdentityProjection{
		SessionID: e.SessionID,
		AgentID:   e.AgentID,
		Role:      e.Role,
		Mode:      e.Mode,
		Cwd:       e.Cwd,
		Label:     e.Label,
	}
}

// SessionLedgerIdentityProjectionFields is the accepted value of `?fields=`, in
// the order the projection marshals them. It is a closed set, and anything
// outside it is refused rather than reduced.
var SessionLedgerIdentityProjectionFields = []string{
	"session_id",
	"agent_id",
	"role",
	"mode",
	"cwd",
	"label",
}

// ParseSessionLedgerProjectionFields decides whether a `?fields=` value asks for
// the identity projection.
//
// An empty value means the caller wants the whole array — the endpoint's
// original behaviour, which must stay byte-identical — and answers false with no
// error. Any non-empty value that does not name exactly the six identity fields
// is REFUSED rather than silently reduced: a caller that misspells or omits a
// field would otherwise receive rows missing a field it counts, and a spawn cap
// reading that count would over-spawn while every response looked healthy. Order
// and repetition do not matter; the set does.
func ParseSessionLedgerProjectionFields(ctx context.Context, raw string) (bool, error) {
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}
	requested := make(map[string]bool, len(SessionLedgerIdentityProjectionFields))
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		requested[name] = true
	}
	if len(requested) != len(SessionLedgerIdentityProjectionFields) {
		return false, unsupportedProjection(ctx, raw)
	}
	for _, name := range SessionLedgerIdentityProjectionFields {
		if !requested[name] {
			return false, unsupportedProjection(ctx, raw)
		}
	}
	return true, nil
}

// unsupportedProjection builds the refusal that names the accepted set, so a
// caller can correct the value without reading the source.
func unsupportedProjection(ctx context.Context, raw string) error {
	return errors.Errorf(
		ctx,
		"unsupported fields projection %q: the only projection is %s",
		raw,
		strings.Join(SessionLedgerIdentityProjectionFields, ","),
	)
}
