// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"crypto/subtle"
	"sync"
)

// ChildTokenHeader carries the token a spawned child was given at spawn.
const ChildTokenHeader = "X-Child-Token" //nolint:gosec // a header name, not a credential

// ChildSessionHeader names the session the child token was minted for.
//
// It is sent alongside the token because the child cannot supply `resolved_by`:
// Claude Code strips CLAUDE_CODE_SESSION_ID from a spawned child, which is why
// these answers were unverifiable in the first place. The pair is what the
// controller checks — a token alone would say nothing about which child holds
// it, and a session id alone is a claim the caller chooses.
const ChildSessionHeader = "X-Child-Session"

// ChildTokenRegistry records which token was minted for which child session.
//
// It is in-memory and deliberately not persisted: a token only has to outlive
// the child it was minted for, and a persisted one would survive the child,
// which is the opposite of what it exists to prove. A controller restart
// therefore forgets every child — correct, because the children did not survive
// it either.
type ChildTokenRegistry struct {
	mu     sync.RWMutex
	tokens map[string]string
}

// NewChildTokenRegistry creates an empty registry.
func NewChildTokenRegistry() *ChildTokenRegistry {
	return &ChildTokenRegistry{tokens: make(map[string]string)}
}

// Register binds a token to a child session, replacing any previous binding for
// that session. A re-spawned child gets a fresh token and the old one stops
// working, which is the point of minting per child rather than per session name.
func (r *ChildTokenRegistry) Register(sessionID, token string) {
	if r == nil || sessionID == "" || token == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens[sessionID] = token
}

// Verify reports whether this token is the one registered for this session.
//
// An empty or unknown session is a miss, never a wildcard: a caller that names
// no session must not be matched against every registered child.
func (r *ChildTokenRegistry) Verify(sessionID, token string) bool {
	if r == nil || sessionID == "" || token == "" {
		return false
	}
	r.mu.RLock()
	expected, ok := r.tokens[sessionID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// Forget drops a session's binding, so a token stops working the moment its
// child is known to be gone rather than lingering until the next restart.
func (r *ChildTokenRegistry) Forget(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tokens, sessionID)
}
