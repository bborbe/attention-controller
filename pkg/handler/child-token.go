// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"sync"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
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

// ChildTokenBucketName is the BoltDB bucket carrying child-token bindings
// across a controller restart.
var ChildTokenBucketName = libkv.NewBucketName("child-token")

// ChildTokenRegistry records which token was minted for which child session.
//
// ⚠️ The bindings are persisted, and this type's previous comment argued the
// opposite: "a persisted one would survive the child ... A controller restart
// therefore forgets every child — correct, because the children did not survive
// it either." The last clause is false and was measured. The controller is a
// launchd job and the children are separate processes, so a restart leaves
// every running child alive and holding a token the fresh process cannot
// verify; each restart was followed within 24 seconds by a refusal storm
// (2026-12-13: 53 of 53 refused session ids predated the running controller).
//
// The lifetime the old comment wanted is still exact without the false clause,
// because Forget drops a binding the moment its child is known gone:
// persistence plus Forget is the per-child lifetime, and the restart no longer
// adds an accidental "forget everything" on top of it.
//
// ⚠️ Only a SHA-256 digest of the token is held — on disk and in memory. The
// token is a credential and the BoltDB file is a plain file on the operator's
// disk; a digest answers "is this the token?" without carrying the token.
type ChildTokenRegistry struct {
	mu      sync.RWMutex
	digests map[string]string
	store   libkv.StoreTx[string, string]
	db      libkv.DB
}

// NewChildTokenRegistry creates a registry over the child-token bucket in db and
// loads every binding a previous process wrote, so a restart does not orphan the
// children that survived it.
func NewChildTokenRegistry(ctx context.Context, db libkv.DB) (*ChildTokenRegistry, error) {
	r := &ChildTokenRegistry{
		digests: make(map[string]string),
		store:   libkv.NewStoreTx[string, string](ChildTokenBucketName),
		db:      db,
	}
	if err := r.load(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// load reads the persisted digests into memory. It is a View, so a start with
// nothing persisted costs one read transaction and no writer lock.
func (r *ChildTokenRegistry) load(ctx context.Context) error {
	return r.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return r.store.Map(
			ctx,
			tx,
			func(ctx context.Context, sessionID string, digest string) error {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.digests[sessionID] = digest
				return nil
			},
		)
	})
}

// Register binds a token to a child session, replacing any previous binding for
// that session. A re-spawned child gets a fresh token and the old one stops
// working, which is the point of minting per child rather than per session name.
//
// The binding is written through to the store before it becomes visible in
// memory: a token that verifies in this process but is lost on the next restart
// is the defect this write-through exists to remove.
func (r *ChildTokenRegistry) Register(ctx context.Context, sessionID, token string) error {
	if r == nil || sessionID == "" || token == "" {
		return nil
	}
	digest := digestToken(token)
	err := r.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return r.store.Add(ctx, tx, sessionID, digest)
	})
	if err != nil {
		return errors.Wrapf(ctx, err, "persist child token for session %s failed", sessionID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.digests[sessionID] = digest
	return nil
}

// Verify reports whether this token is the one registered for this session.
//
// An empty or unknown session is a miss, never a wildcard: a caller that names
// no session must not be matched against every registered child. The check runs
// against memory only — this is the hot path every observed write takes, and it
// must not open a transaction.
func (r *ChildTokenRegistry) Verify(sessionID, token string) bool {
	if r == nil || sessionID == "" || token == "" {
		return false
	}
	r.mu.RLock()
	expected, ok := r.digests[sessionID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(digestToken(token)), []byte(expected)) == 1
}

// Forget drops a session's binding, so a token stops working the moment its
// child is known to be gone rather than lingering until the next restart.
func (r *ChildTokenRegistry) Forget(ctx context.Context, sessionID string) error {
	if r == nil || sessionID == "" {
		return nil
	}
	err := r.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		exists, err := r.store.Exists(ctx, tx, sessionID)
		if err != nil {
			return errors.Wrapf(ctx, err, "check child token for session %s failed", sessionID)
		}
		if !exists {
			return nil
		}
		return r.store.Remove(ctx, tx, sessionID)
	})
	if err != nil {
		return errors.Wrapf(ctx, err, "remove child token for session %s failed", sessionID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.digests, sessionID)
	return nil
}

// digestToken is the only representation of a token this package keeps.
func digestToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
