// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
)

// fakeLedgerRows is a scripted SessionLedgerRowReader keyed by session id.
type fakeLedgerRows struct {
	rows map[string]SessionLedgerEntry
	err  error
}

func (f *fakeLedgerRows) Get(
	_ context.Context,
	sessionID string,
) (SessionLedgerEntry, bool, error) {
	if f.err != nil {
		return SessionLedgerEntry{}, false, f.err
	}
	row, ok := f.rows[sessionID]
	return row, ok, nil
}

// fakeTranscriptEntrypoints is a scripted TranscriptEntrypointReader.
type fakeTranscriptEntrypoints struct {
	entrypoints map[string]string
	unknown     map[string]bool
}

func (f *fakeTranscriptEntrypoints) LastEntrypoint(sessionID string) (string, bool) {
	if f.unknown[sessionID] {
		return "", false
	}
	entrypoint, ok := f.entrypoints[sessionID]
	return entrypoint, ok
}

// NewFakeLedgerRows returns a SessionLedgerRowReader over the given rows.
func NewFakeLedgerRows(rows map[string]SessionLedgerEntry) SessionLedgerRowReader {
	return &fakeLedgerRows{rows: rows}
}

// NewFakeLedgerRowsError returns a SessionLedgerRowReader whose every Get
// fails with err.
func NewFakeLedgerRowsError(err error) SessionLedgerRowReader {
	return &fakeLedgerRows{err: err}
}

// NewFakeTranscriptEntrypoints returns a TranscriptEntrypointReader over the
// given session id → last entrypoint map.
func NewFakeTranscriptEntrypoints(
	entrypoints map[string]string,
) TranscriptEntrypointReader {
	return &fakeTranscriptEntrypoints{entrypoints: entrypoints}
}

// resumeEvidenceCleaner is the one testing method ResumeEvidenceOptions needs;
// GinkgoT() satisfies it while not implementing testing.TB.
type resumeEvidenceCleaner interface {
	Cleanup(func())
}

// ResumeEvidenceOptions builds the ledger + transcript options a headless-arm
// spec needs for one session: a headless ledger row at a real temp directory
// and a transcript whose last entrypoint is sdk-cli.
func ResumeEvidenceOptions(
	t resumeEvidenceCleaner,
	sessionID string,
) []HeadlessAnswerDeliveryOption {
	cwd, err := os.MkdirTemp("", "headless-cwd-")
	if err != nil {
		panic("create headless resume evidence cwd: " + err.Error())
	}
	t.Cleanup(func() { _ = os.RemoveAll(cwd) })
	return ResumeEvidenceOptionsAt(sessionID, cwd)
}

// ResumeEvidenceOptionsAt is ResumeEvidenceOptions with a caller-chosen cwd.
func ResumeEvidenceOptionsAt(
	sessionID string,
	cwd string,
) []HeadlessAnswerDeliveryOption {
	return []HeadlessAnswerDeliveryOption{
		WithHeadlessAnswerLedger(NewFakeLedgerRows(map[string]SessionLedgerEntry{
			sessionID: {SessionID: sessionID, Mode: "headless", Cwd: cwd},
		})),
		WithHeadlessAnswerTranscripts(NewFakeTranscriptEntrypoints(
			map[string]string{sessionID: "sdk-cli"},
		)),
	}
}
