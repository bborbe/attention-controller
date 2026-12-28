// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// sessionRecordStoreWith returns a SessionRecordStore answering Get from the
// supplied records. It is the seeding helper for specs whose routing or
// producer kind now reads the session record.
func sessionRecordStoreWith(records ...pkg.SessionRecord) pkg.SessionRecordStore {
	byID := make(map[string]pkg.SessionRecord, len(records))
	for _, record := range records {
		byID[record.SessionID] = record
	}
	store := &mocks.SessionRecordStore{}
	store.GetCalls(func(_ context.Context, sessionID string) (pkg.SessionRecord, bool, error) {
		record, found := byID[sessionID]
		return record, found, nil
	})
	return store
}

// sessionRecord builds one complete record for the specs.
func sessionRecord(
	sessionID string,
	role pkg.SessionRecordRole,
	owner string,
) pkg.SessionRecord {
	return pkg.SessionRecord{SessionID: sessionID, Role: role, Owner: owner}
}
