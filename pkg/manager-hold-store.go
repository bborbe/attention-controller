// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

const (
	// managerHoldBucketName is the BoltDB bucket holding the book.
	managerHoldBucketName = "manager-holds"
	// managerHoldStateKey is the single key the whole book is stored under.
	managerHoldStateKey = "book"
)

// boltManagerHoldStore persists the book as one document in BoltDB.
//
// ⚠️ One key, one document: the book is small (held gates, a subset of records)
// and every mutation rewrites it whole. That is one Bolt commit per held-gate
// mutation, which the book's own docstring accounts for.
type boltManagerHoldStore struct {
	db    libkv.DB
	store libkv.StoreTx[string, ManagerHoldState]
}

// NewManagerHoldStore creates the BoltDB-backed store over the process's DB.
func NewManagerHoldStore(db libkv.DB) ManagerHoldStore {
	return &boltManagerHoldStore{
		db:    db,
		store: libkv.NewStoreTx[string, ManagerHoldState](libkv.BucketName(managerHoldBucketName)),
	}
}

// Load returns the persisted book, or an empty one when nothing is stored.
func (s *boltManagerHoldStore) Load(ctx context.Context) (ManagerHoldState, error) {
	state := ManagerHoldState{}
	err := s.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		got, err := s.store.Get(ctx, tx, managerHoldStateKey)
		if err != nil {
			if isNotFound(err) {
				return nil
			}
			return errors.Wrap(ctx, err, "get manager hold state failed")
		}
		state = *got
		return nil
	})
	if err != nil {
		return ManagerHoldState{}, err
	}
	return state, nil
}

// Save writes the whole book atomically.
func (s *boltManagerHoldStore) Save(ctx context.Context, state ManagerHoldState) error {
	return s.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		if err := s.store.Add(ctx, tx, managerHoldStateKey, state); err != nil {
			return errors.Wrap(ctx, err, "put manager hold state failed")
		}
		return nil
	})
}

// Compile-time guard.
var _ ManagerHoldStore = (*boltManagerHoldStore)(nil)
