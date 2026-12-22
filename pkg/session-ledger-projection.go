// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// SessionLedgerIdentityProjection is the wire shape of the spawn ledger's
// identity projection: one row reduced to the six fields a counting caller needs.
//
// ⚠️ **A closed projection, not a general field mask, and that is a cost
// decision rather than a limit of the idea.** A general field mask would make
// the fragment cache's key space unbounded — one entry per distinct `?fields=`
// value — which the efficiency guide rejects outright, and a per-request
// re-marshal would put back the allocation this endpoint exists to remove. The
// six fields are exactly what claude-supervisor's `LedgerIdentity` declares, so
// the one caller that needs a projection is served and nothing else is invited.
// The tick projection below is the second closed set, for the same reason.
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

// SessionLedgerTickProjection is the wire shape of the spawn ledger's tick
// projection: one row reduced to the five fields claude-supervisor's
// FlaggedTick decodes.
//
// ⚠️ **The second closed set, and the five fields are exactly what the tick
// reads** — `isLedgerTickField` in claude-supervisor decodes `session_id`,
// `label`, `status`, `spawned_at` and `ended_at`, and skips every other field
// (above all `result`). Serving those five alone shrinks the body from ~8.6 MB
// to a few hundred KB, so the tick's minute read stops paying to scan the
// payloads it never reads.
type SessionLedgerTickProjection struct {
	SessionID string            `json:"session_id"`
	Label     string            `json:"label"`
	Status    string            `json:"status"`
	SpawnedAt libtime.DateTime  `json:"spawned_at"`
	EndedAt   *libtime.DateTime `json:"ended_at,omitempty"`
}

// TickProjection returns the row reduced to the tick projection.
func (e SessionLedgerEntry) TickProjection() SessionLedgerTickProjection {
	return SessionLedgerTickProjection{
		SessionID: e.SessionID,
		Label:     e.Label,
		Status:    e.Status,
		SpawnedAt: e.SpawnedAt,
		EndedAt:   e.EndedAt,
	}
}

// SessionLedgerTickProjectionFields is the accepted value of `?fields=` for the
// tick projection, in the order the projection marshals them.
var SessionLedgerTickProjectionFields = []string{
	"session_id",
	"label",
	"status",
	"spawned_at",
	"ended_at",
}

// SessionLedgerProjection names which body a `?fields=` value asks for.
type SessionLedgerProjection int

const (
	// SessionLedgerProjectionNone is the whole array, byte for byte.
	SessionLedgerProjectionNone SessionLedgerProjection = iota
	// SessionLedgerProjectionIdentity is the six-field identity projection.
	SessionLedgerProjectionIdentity
	// SessionLedgerProjectionTick is the five-field flagged-tick projection.
	SessionLedgerProjectionTick
)

// ParseSessionLedgerProjection decides which projection a `?fields=` value asks
// for.
//
// An empty value means the caller wants the whole array — the endpoint's
// original behaviour, which must stay byte-identical — and answers
// SessionLedgerProjectionNone with no error. Any non-empty value that does not
// name exactly one of the closed field sets is REFUSED rather than silently
// reduced: a caller that misspells or omits a field would otherwise receive rows
// missing a field it reads, and a spawn cap reading a count would over-spawn
// while every response looked healthy. Order and repetition do not matter; the
// set does.
func ParseSessionLedgerProjection(
	ctx context.Context,
	raw string,
) (SessionLedgerProjection, error) {
	if strings.TrimSpace(raw) == "" {
		return SessionLedgerProjectionNone, nil
	}
	requested := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		requested[name] = true
	}
	if isProjectionFieldSet(requested, SessionLedgerIdentityProjectionFields) {
		return SessionLedgerProjectionIdentity, nil
	}
	if isProjectionFieldSet(requested, SessionLedgerTickProjectionFields) {
		return SessionLedgerProjectionTick, nil
	}
	return SessionLedgerProjectionNone, unsupportedProjection(ctx, raw)
}

// ParseSessionLedgerProjectionFields decides whether a `?fields=` value asks for
// the identity projection. It is kept for callers that only know the identity
// set; a value naming the tick set is refused here rather than read as the
// whole array.
func ParseSessionLedgerProjectionFields(ctx context.Context, raw string) (bool, error) {
	projection, err := ParseSessionLedgerProjection(ctx, raw)
	if err != nil {
		return false, err
	}
	return projection == SessionLedgerProjectionIdentity, nil
}

// isProjectionFieldSet reports whether requested names exactly the fields set.
func isProjectionFieldSet(requested map[string]bool, fields []string) bool {
	if len(requested) != len(fields) {
		return false
	}
	for _, name := range fields {
		if !requested[name] {
			return false
		}
	}
	return true
}

// unsupportedProjection builds the refusal that names the accepted sets, so a
// caller can correct the value without reading the source.
func unsupportedProjection(ctx context.Context, raw string) error {
	return errors.Errorf(
		ctx,
		"unsupported fields projection %q: the projections are %s or %s",
		raw,
		strings.Join(SessionLedgerIdentityProjectionFields, ","),
		strings.Join(SessionLedgerTickProjectionFields, ","),
	)
}
