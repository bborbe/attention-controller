// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "context"

// fixedSessionRecordStore is an in-memory SessionRecordStore for internal
// specs.
type fixedSessionRecordStore struct {
	records map[string]SessionRecord
}

func (s *fixedSessionRecordStore) WriteObserved(
	_ context.Context,
	record SessionRecord,
) (SessionRecord, error) {
	return record, nil
}

func (s *fixedSessionRecordStore) Get(
	_ context.Context,
	sessionID string,
) (SessionRecord, bool, error) {
	record, found := s.records[sessionID]
	return record, found, nil
}

func (s *fixedSessionRecordStore) List(_ context.Context) (SessionRecords, error) {
	out := make(SessionRecords, 0, len(s.records))
	for _, record := range s.records {
		out = append(out, record)
	}
	return out, nil
}

func sessionRecordsFrom(records ...SessionRecord) SessionRecordStore {
	byID := make(map[string]SessionRecord, len(records))
	for _, record := range records {
		byID[record.SessionID] = record
	}
	return &fixedSessionRecordStore{records: byID}
}
