// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	"github.com/golang/glog"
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
	// registeredAt carries each binding's write time, in unix seconds, so a
	// sweep can drop bindings whose child cannot plausibly still be running.
	// ⚠️ Eviction is deliberately NOT driven by session liveness: the liveness
	// checker reads a host-local registry and reports every session dead when
	// that directory exists but is empty, which would drop the bindings of live
	// children and recreate the very 403-forever defect this registry exists to
	// remove. A TTL cannot do that: it only ever drops a binding old enough that
	// no child could still hold the token.
	registeredAt map[string]int64
	store        libkv.StoreTx[string, string]
	db           libkv.DB
}

// ChildTokenBindingTTL bounds how long a binding is kept. Children are processes
// on this host and none lives for a week, so a binding past this age is dead
// weight; dropping it can only orphan a session that has already outlived every
// plausible child lifetime.
const ChildTokenBindingTTL = 7 * 24 * time.Hour

// NewChildTokenRegistry creates a registry over the child-token bucket in db and
// loads every binding a previous process wrote, so a restart does not orphan the
// children that survived it.
func NewChildTokenRegistry(ctx context.Context, db libkv.DB) (*ChildTokenRegistry, error) {
	r := &ChildTokenRegistry{
		digests:      make(map[string]string),
		registeredAt: make(map[string]int64),
		store:        libkv.NewStoreTx[string, string](ChildTokenBucketName),
		db:           db,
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
			func(ctx context.Context, sessionID string, value string) error {
				digest, registeredAt := parseChildTokenValue(value)
				r.mu.Lock()
				defer r.mu.Unlock()
				r.digests[sessionID] = digest
				r.registeredAt[sessionID] = registeredAt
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
	now := time.Now().Unix()
	err := r.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return r.store.Add(ctx, tx, sessionID, formatChildTokenValue(now, digest))
	})
	if err != nil {
		return errors.Wrapf(ctx, err, "persist child token for session %s failed", sessionID)
	}
	r.mu.Lock()
	r.digests[sessionID] = digest
	r.registeredAt[sessionID] = now
	r.mu.Unlock()
	// Registration is the only path that grows the bucket, so it is also the one
	// place that bounds it. A failed sweep must not fail the registration: the
	// token is already persisted and verifying, and the next spawn retries.
	if swept, err := r.Sweep(ctx, ChildTokenBindingTTL); err != nil {
		glog.Warningf("sweep child tokens failed: %v", err)
	} else if swept > 0 {
		glog.V(2).Infof("sweep child tokens dropped %d binding(s) older than %s", swept, ChildTokenBindingTTL)
	}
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
	delete(r.registeredAt, sessionID)
	return nil
}

// Sweep drops every binding older than ttl and returns how many it removed.
//
// It exists because a persisted binding otherwise outlives the child it was
// minted for: the bucket grows one row per spawn, forever. The bound is a TTL
// rather than a liveness verdict for the reason stated on registeredAt — a
// readable-but-empty session registry reports every session dead, and dropping
// a live child's binding re-orphans it permanently, which is the defect this
// registry exists to remove.
func (r *ChildTokenRegistry) Sweep(ctx context.Context, ttl time.Duration) (int, error) {
	if r == nil || ttl <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-ttl).Unix()
	r.mu.RLock()
	stale := make([]string, 0, len(r.registeredAt))
	for sessionID, registeredAt := range r.registeredAt {
		// A binding with no recorded age (written before the stamp existed) is
		// kept: it cannot be shown to be old.
		if registeredAt > 0 && registeredAt < cutoff {
			stale = append(stale, sessionID)
		}
	}
	r.mu.RUnlock()
	if len(stale) == 0 {
		return 0, nil
	}
	err := r.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		for _, sessionID := range stale {
			if err := r.store.Remove(ctx, tx, sessionID); err != nil {
				return errors.Wrapf(ctx, err, "remove child token for session %s failed", sessionID)
			}
		}
		return nil
	})
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "sweep child tokens failed")
	}
	r.mu.Lock()
	for _, sessionID := range stale {
		delete(r.digests, sessionID)
		delete(r.registeredAt, sessionID)
	}
	r.mu.Unlock()
	return len(stale), nil
}

// formatChildTokenValue encodes a binding as `<unix seconds>:<sha256 hex>`.
func formatChildTokenValue(registeredAt int64, digest string) string {
	return strconv.FormatInt(registeredAt, 10) + ":" + digest
}

// parseChildTokenValue splits a stored binding into its digest and write time.
// A value carrying no separator is read as a bare digest with an unknown age,
// so an upgrade never mistakes an old value for an empty one.
func parseChildTokenValue(value string) (string, int64) {
	i := strings.LastIndex(value, ":")
	if i < 0 {
		return value, 0
	}
	registeredAt, err := strconv.ParseInt(value[:i], 10, 64)
	if err != nil {
		return value, 0
	}
	return value[i+1:], registeredAt
}

// digestToken is the only representation of a token this package keeps.
func digestToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
