// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// This file holds the continued-session follow for the delivery proof.
//
// A Claude Code session that continues under a new session id writes one
// `continued-in` record to the OLD transcript and keeps the conversation in the
// NEW session's transcript:
//
//	{"type":"continued-in","timestamp":"…","sessionId":"<old>",
//	 "continuedInSessionId":"<new>"}
//
// Measured 2026-12-29: an asking session continued in a new session id; two
// board answers typed into its pane after the continuation landed in the new
// session's transcript while the carrier's proof read the old session's frozen
// transcript and reported "changed before Enter 2 (composer is empty) —
// delivery uncertain". The proof therefore follows the chain.

const (
	// transcriptContinuationMaxSteps caps how many `continued-in` hops are
	// followed. A chain longer than this is treated as unclear.
	transcriptContinuationMaxSteps = 8
	// transcriptContinuationTailBytes is the tail read to find a session's
	// `continued-in` record. The record is appended when the session continues
	// and the old transcript stops growing, so it sits at the end of the file.
	transcriptContinuationTailBytes = 64 * 1024
)

// transcriptSegment is one session transcript in an asker's continuation chain.
type transcriptSegment struct {
	SessionID string
	Path      string
	// ContinuationAt is the timestamp of the `continued-in` record that
	// continued the previous segment into this one; zero for the asker itself.
	ContinuationAt time.Time
}

// transcriptChain is the asker's session plus every session that continued it.
type transcriptChain struct {
	Segments []transcriptSegment
	// Clear is false when the chain could not be followed unambiguously — a
	// loop, several possible successors, a successor with no readable
	// transcript, or the step cap reached. Proof treats an unclear chain
	// conservatively (the known segments still count).
	Clear bool
}

// transcriptProofMark is a transcript byte offset and the session id of the
// file it was read from. A byte offset belongs to one file: it is never applied
// to a different session's transcript.
type transcriptProofMark struct {
	SessionID string
	Offset    int64
	HasOffset bool
}

// continuationProofReader is the optional transcript read the delivery proof
// uses. It is separate from TranscriptReader so callers outside the delivery
// proof (question-ended, the compact trio, the notice cutoff) keep the
// unchanged single-transcript behaviour, and so test fakes that do not
// implement it fall back to HoldsLine/PollAnswered/Offset.
type continuationProofReader interface {
	// HoldsLineAcrossContinuation reports whether the proof holds line in the
	// asker's transcript or any session that continued it. The byte mark
	// (`since`, read from the file of `sinceSessionID`; an empty sinceSessionID
	// is a pre-change mark belonging to the asker's own file) applies only to
	// that file. Every other segment is scanned from its time floor: the
	// continuation time for a continued transcript, and never before notBefore
	// (the answer time).
	HoldsLineAcrossContinuation(
		sessionID string,
		line string,
		since *int64,
		sinceSessionID string,
		notBefore time.Time,
	) bool

	// PollAnsweredAcrossContinuation reports whether the transcript of the asker
	// or a session that continued it holds a poll ANSWERED result for itemID
	// recorded at or after since (and, in a continued transcript, at or after
	// its continuation time).
	PollAnsweredAcrossContinuation(sessionID string, itemID string, since time.Time) bool

	// OffsetAcrossContinuation returns the byte mark of the NEWEST transcript in
	// the chain and the session id whose file it was read from.
	OffsetAcrossContinuation(sessionID string) (transcriptProofMark, bool)
}

// continuationChainReader is the optional chain read for callers that need the
// transcripts themselves, not only a line answer (the question-ended check).
// A reader that does not implement it keeps the single-transcript behaviour.
type continuationChainReader interface {
	ContinuationChain(sessionID string) transcriptChain
}

// ContinuationChain implements continuationChainReader.
func (r *transcriptReader) ContinuationChain(sessionID string) transcriptChain {
	return r.continuationChain(sessionID)
}

// holdsLineAcrossContinuation is the delivery proof's transcript read: it uses
// the continuation-aware reader when the reader implements it and falls back to
// HoldsLine for a reader that does not (test fakes).
func holdsLineAcrossContinuation(
	reader TranscriptReader,
	sessionID string,
	line string,
	since *int64,
	sinceSessionID string,
	notBefore time.Time,
) bool {
	if r, ok := reader.(continuationProofReader); ok {
		return r.HoldsLineAcrossContinuation(sessionID, line, since, sinceSessionID, notBefore)
	}
	return reader.HoldsLine(sessionID, line, since)
}

// continuationPromptReader is the optional at-prompt read the delivery proof
// uses: the at-prompt state of the NEWEST transcript in the asker's
// continuation chain. It is separate from TranscriptReader so callers outside
// the delivery proof keep the unchanged single-transcript AtPrompt, and so
// test fakes that do not implement it fall back to AtPrompt.
type continuationPromptReader interface {
	// AtPromptAcrossContinuation reports whether the NEWEST transcript in the
	// session's continuation chain proves it is sitting at its prompt. A chain
	// that cannot be followed unambiguously refuses (false): the delivery is
	// then retried rather than decided from a transcript that may not be the
	// live one.
	AtPromptAcrossContinuation(sessionID string) bool
}

// AtPromptAcrossContinuation implements continuationPromptReader: the
// at-prompt state of the newest transcript in the session's continuation
// chain. A session that never continued reads its own transcript, exactly as
// AtPrompt does.
func (r *transcriptReader) AtPromptAcrossContinuation(sessionID string) bool {
	chain := r.continuationChain(sessionID)
	if !chain.Clear || len(chain.Segments) == 0 {
		return false
	}
	seg := chain.Segments[len(chain.Segments)-1]
	tail, midFile, ok := turnBoundaryTailAtPath(seg.Path)
	if !ok {
		return false
	}
	return transcriptTailAtPrompt(tail, midFile)
}

// atPromptAcrossContinuation is the delivery proof's at-prompt read: it uses
// the continuation-aware reader when the reader implements it and falls back
// to AtPrompt for a reader that does not (test fakes).
func atPromptAcrossContinuation(reader TranscriptReader, sessionID string) bool {
	if r, ok := reader.(continuationPromptReader); ok {
		return r.AtPromptAcrossContinuation(sessionID)
	}
	return reader.AtPrompt(sessionID)
}

// transcriptMarkFor returns the byte mark of the newest transcript in the
// chain, with the session id of the file it was read from.
func transcriptMarkFor(reader TranscriptReader, sessionID string) transcriptProofMark {
	if r, ok := reader.(continuationProofReader); ok {
		mark, ok := r.OffsetAcrossContinuation(sessionID)
		if !ok {
			return transcriptProofMark{}
		}
		return mark
	}
	offset, ok := reader.Offset(sessionID)
	if !ok {
		return transcriptProofMark{}
	}
	return transcriptProofMark{SessionID: sessionID, Offset: offset, HasOffset: true}
}

// continuationChain resolves the asker's session and every session that
// continued it.
func (r *transcriptReader) continuationChain(sessionID string) transcriptChain {
	first := r.Path(sessionID)
	if first == "" {
		return transcriptChain{
			Clear:    true,
			Segments: []transcriptSegment{{SessionID: sessionID}},
		}
	}
	chain := transcriptChain{
		Clear:    true,
		Segments: []transcriptSegment{{SessionID: sessionID, Path: first}},
	}
	seen := map[string]bool{sessionID: true}
	current := first
	for step := 0; step < transcriptContinuationMaxSteps; step++ {
		nextID, at, ok, unclear := r.continuedInFrom(current)
		if unclear {
			chain.Clear = false
			return chain
		}
		if !ok {
			return chain
		}
		if seen[nextID] {
			chain.Clear = false
			return chain
		}
		nextPath := r.Path(nextID)
		if nextPath == "" {
			chain.Clear = false
			return chain
		}
		seen[nextID] = true
		chain.Segments = append(chain.Segments, transcriptSegment{
			SessionID:      nextID,
			Path:           nextPath,
			ContinuationAt: at,
		})
		current = nextPath
	}
	// The step cap was reached: the chain may continue further, so it is not
	// proven clear.
	chain.Clear = false
	return chain
}

// continuedInFrom reads the tail of one transcript and returns the session that
// continued it, the continuation time, whether a continuation was found, and
// whether the chain is unclear (several distinct successors, a continuation
// record with no readable timestamp, or an unreadable transcript).
func (r *transcriptReader) continuedInFrom(path string) (string, time.Time, bool, bool) {
	tail, ok := readTranscriptTail(path, transcriptContinuationTailBytes)
	if !ok {
		return "", time.Time{}, false, true
	}
	return parseContinuedIn(tail)
}

// readTranscriptTail reads up to maxBytes from the end of path. ok is false
// when the file cannot be read.
func readTranscriptTail(path string, maxBytes int64) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	size := info.Size()
	start := size - maxBytes
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, 0); err != nil {
		return nil, false
	}
	buf := make([]byte, size-start)
	n, err := file.Read(buf)
	if err != nil && n == 0 {
		return nil, false
	}
	lines := bytes.Split(buf[:n], []byte("\n"))
	if start > 0 && len(lines) > 0 {
		lines = lines[1:] // the first line of a mid-file read is partial
	}
	return bytes.Join(lines, []byte("\n")), true
}

// parseContinuedIn returns the session a transcript tail's `continued-in`
// records name. Several distinct successors or a record with no readable
// timestamp make the chain unclear.
func parseContinuedIn(tail []byte) (string, time.Time, bool, bool) {
	var (
		nextID string
		at     time.Time
		seen   = map[string]bool{}
	)
	for _, raw := range bytes.Split(tail, []byte("\n")) {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || !bytes.Contains(raw, []byte("continued-in")) {
			continue
		}
		id, ts, ok, unclear := parseContinuedInRecord(raw)
		if unclear {
			return "", time.Time{}, false, true
		}
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		if nextID != "" && nextID != id {
			return "", time.Time{}, false, true
		}
		nextID = id
		at = ts
	}
	if nextID == "" {
		return "", time.Time{}, false, false
	}
	return nextID, at, true, false
}

// parseContinuedInRecord decodes one transcript line as a `continued-in`
// record. ok is false for a line that is not one; unclear is true for a record
// with no readable timestamp (its copied history cannot be bounded).
func parseContinuedInRecord(raw []byte) (string, time.Time, bool, bool) {
	var record struct {
		Type                 string `json:"type"`
		Timestamp            string `json:"timestamp"`
		ContinuedInSessionID string `json:"continuedInSessionId"`
	}
	if err := json.Unmarshal(raw, &record); err != nil || record.Type != "continued-in" {
		return "", time.Time{}, false, false
	}
	id := strings.TrimSpace(record.ContinuedInSessionID)
	if id == "" {
		return "", time.Time{}, false, false
	}
	ts, err := time.Parse(time.RFC3339Nano, record.Timestamp)
	if err != nil {
		return "", time.Time{}, false, true
	}
	return id, ts, true, false
}

// continuationEndReader is the optional read: whether a session's transcript
// ends with a `continued-in` record to nextID and has no later events. A
// reader that does not implement it leaves the parked-session proof off.
type continuationEndReader interface {
	ContinuationEndsAt(sessionID string, nextID string) bool
}

// ContinuationEndsAt implements continuationEndReader: the session's transcript
// ends with a `continued-in` record naming nextID and no record follows it.
func (r *transcriptReader) ContinuationEndsAt(sessionID string, nextID string) bool {
	if sessionID == "" || nextID == "" {
		return false
	}
	path := r.Path(sessionID)
	if path == "" {
		return false
	}
	tail, ok := readTranscriptTail(path, transcriptContinuationTailBytes)
	if !ok {
		return false
	}
	return transcriptEndsWithContinuedIn(tail, nextID)
}

// transcriptEndsWithContinuedIn reports whether the transcript tail's last
// record is a `continued-in` naming nextID: the transcript stopped at the
// continuation and has no later events. A torn or non-continued-in last record
// answers false — the caller then refuses rather than redirecting.
func transcriptEndsWithContinuedIn(tail []byte, nextID string) bool {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		raw := bytes.TrimSpace(lines[i])
		if len(raw) == 0 {
			continue
		}
		id, _, ok, _ := parseContinuedInRecord(raw)
		if !ok {
			return false
		}
		return id == nextID
	}
	return false
}

// HoldsLineAcrossContinuation implements continuationProofReader.
func (r *transcriptReader) HoldsLineAcrossContinuation(
	sessionID string,
	line string,
	since *int64,
	sinceSessionID string,
	notBefore time.Time,
) bool {
	chain := r.continuationChain(sessionID)
	markSession := sinceSessionID
	if markSession == "" {
		// A pre-change mark has no session id: it was read from the asker's own
		// file.
		markSession = sessionID
	}
	for i, seg := range chain.Segments {
		if r.holdsLineInSegment(seg, i, line, since, markSession, notBefore) {
			return true
		}
	}
	return false
}

// holdsLineInSegment checks one transcript segment. A positive byte mark applies
// only to the file of the session it was read from; every other segment is read
// from its time floor (the continuation time, and never before notBefore).
func (r *transcriptReader) holdsLineInSegment(
	seg transcriptSegment,
	index int,
	line string,
	since *int64,
	markSession string,
	notBefore time.Time,
) bool {
	if seg.Path == "" {
		return false
	}
	if since != nil && *since > 0 && seg.SessionID == markSession {
		// The byte mark belongs to this file only.
		return r.holdsLineAt(seg.Path, line, since)
	}
	if index == 0 {
		// ⚠️ The asker's own transcript keeps its unchanged read: the byte mark
		// (zero for the wide tail) or the narrow tail when since is nil, with NO
		// timestamp floor. A mid-turn delivery can be recorded in a record with
		// no timestamp at all (api-request-blob), and a floor would reject it —
		// hiding a delivery that already landed and re-typing it.
		// ⚠️ A POSITIVE mark that belongs to ANOTHER session's file (the guard
		// above did not take it) must not be applied to this file: the asker's
		// transcript is read from its tail instead.
		if since != nil && *since > 0 {
			return r.holdsLineAt(seg.Path, line, nil)
		}
		return r.holdsLineAt(seg.Path, line, since)
	}
	floor := notBefore
	if !seg.ContinuationAt.IsZero() && seg.ContinuationAt.After(floor) {
		floor = seg.ContinuationAt
	}
	return r.holdsLineAtFrom(seg.Path, line, floor)
}

// holdsLineAtFrom is holdsLineAt with a time floor: a record whose timestamp is
// earlier than floor never counts. A record with NO timestamp still counts — it
// quotes the exact delivered line (item id and answer stamp), and rejecting it
// would hide an already-landed mid-turn delivery recorded as an
// api-request-blob and re-type the answer. floor zero means no floor.
//
// ⚠️ The narrow tail is tried first; the wide tail is the fallback, so a
// continued transcript is not read 16 MiB deep on every retry tick.
func (r *transcriptReader) holdsLineAtFrom(path string, line string, floor time.Time) bool {
	want := strings.TrimSpace(line)
	if want == "" {
		return false
	}
	readWindow := r.readWindow
	if readWindow == nil {
		readWindow = readTranscriptWindow
	}
	raw, ok := readWindow(path, nil)
	if ok && transcriptWindowQuotesFrom(raw, want, floor) {
		return true
	}
	zero := int64(0)
	raw, ok = readWindow(path, &zero)
	if !ok {
		return false
	}
	return transcriptWindowQuotesFrom(raw, want, floor)
}

// transcriptWindowQuotesFrom scans one transcript window for a record that
// quotes want and is not timestamped before floor.
func transcriptWindowQuotesFrom(raw []byte, want string, floor time.Time) bool {
	for _, chunk := range bytes.Split(raw, []byte("\n")) {
		if transcriptRecordQuotesFrom(string(chunk), want, floor) {
			return true
		}
	}
	return false
}

// transcriptRecordQuotesFrom is transcriptRecordQuotes with a time floor: a
// record with a timestamp earlier than floor is excluded; a record with no
// timestamp counts (see holdsLineAtFrom).
func transcriptRecordQuotesFrom(chunk string, want string, floor time.Time) bool {
	if !transcriptRecordQuotes(chunk, want) {
		return false
	}
	if floor.IsZero() {
		return true
	}
	ts, ok := transcriptRecordTimestamp(chunk)
	if !ok {
		return true
	}
	return !ts.Before(floor)
}

// transcriptRecordTimestamp reads a record's own timestamp (`timestamp`, or
// `written_at` for the records that carry that field).
func transcriptRecordTimestamp(chunk string) (time.Time, bool) {
	chunk = strings.TrimSpace(chunk)
	if chunk == "" {
		return time.Time{}, false
	}
	var record struct {
		Timestamp string `json:"timestamp"`
		WrittenAt string `json:"written_at"`
	}
	if err := json.Unmarshal([]byte(chunk), &record); err != nil {
		return time.Time{}, false
	}
	raw := record.Timestamp
	if raw == "" {
		raw = record.WrittenAt
	}
	if raw == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// OffsetAcrossContinuation implements continuationProofReader: the byte mark of
// the NEWEST transcript in the chain, with the session id whose file it is.
func (r *transcriptReader) OffsetAcrossContinuation(
	sessionID string,
) (transcriptProofMark, bool) {
	chain := r.continuationChain(sessionID)
	if len(chain.Segments) == 0 {
		return transcriptProofMark{}, false
	}
	seg := chain.Segments[len(chain.Segments)-1]
	if seg.Path == "" {
		return transcriptProofMark{}, false
	}
	info, err := os.Stat(seg.Path)
	if err != nil {
		return transcriptProofMark{}, false
	}
	return transcriptProofMark{SessionID: seg.SessionID, Offset: info.Size(), HasOffset: true}, true
}

// PollAnsweredAcrossContinuation implements continuationProofReader.
//
// ⚠️ One scanner walks the chain in order, so a background poll started in the
// asker's transcript can be matched by the read of its output file in a later
// transcript of the chain. The scan reads each segment's wide tail only: a
// background start notice that has fallen outside the wide tail is not seen,
// and the receipt is then not recognised.
func (r *transcriptReader) PollAnsweredAcrossContinuation(
	sessionID string,
	itemID string,
	since time.Time,
) bool {
	if itemID == "" {
		return false
	}
	chain := r.continuationChain(sessionID)
	scanner := newPollReceiptScanner(itemID)
	for i, seg := range chain.Segments {
		if seg.Path == "" {
			continue
		}
		floor := since
		if i > 0 && seg.ContinuationAt.After(floor) {
			floor = seg.ContinuationAt
		}
		raw, ok := r.pollTranscriptWindow(seg.Path)
		if !ok {
			continue
		}
		if scanner.scan(raw, floor) {
			return true
		}
	}
	return false
}
