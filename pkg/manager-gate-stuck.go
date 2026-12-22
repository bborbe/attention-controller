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

const (
	managerStuckPermissionFailures = 3
	managerStuckPermChannelMin     = 3
	managerStuckPermChannelWindow  = 15 * time.Minute
	managerPermFailureMark         = "permission request failed"
	managerBlockedPrefix           = "🔴 BLOCKED"
	managerStuckReadMaxBytes       = int64(8 << 20)
)

const (
	managerStuckCauseStreamClosed       = "stream-closed"
	managerStuckCausePermissionChannel  = "permission-channel"
	managerStuckCauseBlockedCloser      = "blocked-closer"
	managerStuckCausePermissionFailures = "permission-failures"
)

// managerStuckStreamClosedMark is the abort wording inside a permission
// failure that proves the permission channel itself is gone.
const managerStuckStreamClosedMark = "Stream closed"

// managerToolResultBlockMark is the block type every permission outcome is read
// from. A transcript line that does not carry these bytes holds no `tool_result`
// block, so it cannot contribute an outcome.
const managerToolResultBlockMark = "tool_result"

// managerStampRecord is the one field managerChannelAborts needs from a record
// that cannot be an abort. Decoding into it lets the decoder skip
// `message.content` instead of copying it into a json.RawMessage.
//
// ⚠️ That copy was the process's largest allocator (measured 2026-12-08 on
// v0.128.0: jsontext.(*Value).UnmarshalJSON 14.35 % of 190 GB allocated in 58
// minutes). The wake job decodes every session's wide tail — up to
// managerStuckReadMaxBytes — once per pass, and nearly every record in it is
// read only for its timestamp.
type managerStampRecord struct {
	Timestamp string `json:"timestamp"`
}

// managerLineStamp returns the record time of one transcript line without
// materialising its message.
func managerLineStamp(line []byte) (time.Time, bool) {
	if len(bytes.TrimSpace(line)) == 0 {
		return time.Time{}, false
	}
	var record managerStampRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return time.Time{}, false
	}
	return managerRecordStamp(record.Timestamp)
}

// managerStuckReadChunkBytes is how much readRecentTail reads per backward step.
// Each chunk boundary splits one record in half, so a larger chunk loses fewer
// records and a smaller one costs more reads; 400 KB matches the tail window the
// closer reader has always used.
const managerStuckReadChunkBytes = int64(400 * 1024)

// managerPermissionOutcome is one `tool_result` reduced to the two facts the
// stuck causes read: was it a permission failure, and did it name a closed
// channel.
type managerPermissionOutcome struct {
	PermissionFailure bool
	StreamClosed      bool
}

// managerPermissionOutcomes walks a decoded tail and returns one outcome per
// `tool_result` block, in transcript order.
//
// ⚠️ Only TOOL RESULTS count, never assistant prose. A worker discussing a closed
// channel — quoting the error, or writing about this very detector — carries the
// words in its text blocks, and a substring match over the whole tail would read
// that worker as stuck and resume a healthy session.
//
// ⚠️ record.Message is nil on every record that carries no message (a `summary`,
// a `system` hook result, a `file-history-snapshot`), and those lines are
// ordinary in a real transcript. The nil check comes BEFORE `.Content` is read:
// one such line would otherwise panic inside the per-session pass and crash the
// whole wake job on its first poll instead of costing that session its gate.
func managerPermissionOutcomes(tail []byte) []managerPermissionOutcome {
	outcomes := make([]managerPermissionOutcome, 0)
	blockMark := []byte(managerToolResultBlockMark)
	failureMark := []byte(managerPermFailureMark)
	for _, line := range bytes.Split(tail, []byte("\n")) {
		// A line without the block type's bytes has no `tool_result` block, so
		// decoding it would only allocate a content copy that is thrown away.
		if !bytes.Contains(line, blockMark) {
			continue
		}
		// A line without the failure wording can only yield outcomes that are not
		// permission failures, and those need the block types alone — not the
		// content copy a full decode makes of every tool's output.
		if !bytes.Contains(line, failureMark) {
			outcomes = appendManagerPlainOutcomes(outcomes, line)
			continue
		}
		record, ok := decodeTranscriptRecord(line)
		if !ok || record.Message == nil {
			continue
		}
		for _, block := range transcriptContentBlocks(record.Message.Content) {
			if block.Type != "tool_result" {
				continue
			}
			text := managerToolResultText(block.Content)
			permissionFailure := block.IsError && strings.Contains(text, managerPermFailureMark)
			outcomes = append(outcomes, managerPermissionOutcome{
				PermissionFailure: permissionFailure,
				StreamClosed: permissionFailure &&
					strings.Contains(text, managerStuckStreamClosedMark),
			})
		}
	}
	return outcomes
}

// managerBlockTypesRecord is the part of a record the plain-outcome path reads:
// the type of each content block, and nothing a block carries.
type managerBlockTypesRecord struct {
	Message *struct {
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	} `json:"message"`
}

// appendManagerPlainOutcomes appends one non-failure outcome per `tool_result`
// block of a line that carries no permission failure wording.
//
// ⚠️ It must agree with the full decode on every line it is given: a bare-string
// content, a nil message and a malformed line yield no outcome there and here.
// Its one assumption is the one managerScanChannelAborts already makes — the
// harness writes the failure wording as one unescaped run, so a line whose bytes
// lack it cannot decode to a text containing it.
func appendManagerPlainOutcomes(
	outcomes []managerPermissionOutcome,
	line []byte,
) []managerPermissionOutcome {
	var record managerBlockTypesRecord
	if err := json.Unmarshal(line, &record); err != nil || record.Message == nil {
		return outcomes
	}
	for _, block := range record.Message.Content {
		if block.Type == "tool_result" {
			outcomes = append(outcomes, managerPermissionOutcome{})
		}
	}
	return outcomes
}

// managerToolResultText renders a tool_result payload as searchable text. The
// harness emits the body either as a bare string or as a block list, and an
// unrecognised shape is kept raw rather than dropped: a dropped abort reads as a
// success.
func managerToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []transcriptBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		texts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		}
		return strings.Join(texts, " ")
	}
	return string(raw)
}

// managerTrailingFailures returns the run of permission failures since the last
// non-permission `tool_result`.
//
// ⚠️ "Consecutive" counts among PERMISSION OUTCOMES, not consecutive records:
// assistant text and attachments between failures do not break the run. Any
// `tool_result` that is not a permission failure means the tool executed, so the
// channel works again and the run resets there — a longest-run reading kept a
// recovered worker stuck until its evidence scrolled out of the window.
func managerTrailingFailures(outcomes []managerPermissionOutcome) int {
	run := 0
	for _, outcome := range outcomes {
		if !outcome.PermissionFailure {
			run = 0
			continue
		}
		run++
	}
	return run
}

// managerChannelAbortFacts is the whole of what the channel read needs from a
// transcript: the record-time anchor and the closed-channel abort stamps inside
// the window. It holds no transcript bytes, which is what lets the wake job cache
// it instead of the tail itself.
type managerChannelAbortFacts struct {
	Anchor      time.Time
	AnchorFound bool
	Aborts      []time.Time
}

// managerScanChannelAborts folds transcript bytes into facts and returns the
// bytes after the last complete line as carry, so a record split across two reads
// is scanned once, whole, by the read that completes it.
//
// ⚠️ Aborts older than the window behind the anchor are dropped here. The window
// is fixed per cache entry, so a dropped stamp can never count again, and the
// retained facts then grow with the abort rate rather than with the transcript.
func managerScanChannelAborts(
	facts managerChannelAbortFacts,
	data []byte,
	window time.Duration,
) (managerChannelAbortFacts, []byte) {
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return facts, managerBoundCarry(data)
	}
	complete, carry := data[:end+1], data[end+1:]
	abortMark := []byte(managerStuckStreamClosedMark)
	for _, line := range bytes.Split(complete, []byte("\n")) {
		stamp, dated, abort := managerLineChannelAbort(line, abortMark)
		if !dated {
			continue
		}
		if !facts.AnchorFound || stamp.After(facts.Anchor) {
			facts.Anchor, facts.AnchorFound = stamp, true
		}
		if abort {
			facts.Aborts = append(facts.Aborts, stamp)
		}
	}
	return managerFilterChannelAborts(facts, window), managerBoundCarry(carry)
}

// managerBoundCarry caps the retained partial record. A record longer than the
// read bound is one the scan could never complete anyway — the old byte cache
// trimmed it away at the same bound — and an unbounded carry would re-retain
// megabytes in the live heap this cache exists to empty.
func managerBoundCarry(carry []byte) []byte {
	if len(carry) == 0 {
		return nil
	}
	if int64(len(carry)) > managerStuckReadMaxBytes {
		return nil
	}
	// ⚠️ COPY, never keep the sub-slice. carry arrives as data[end+1:] of the read
	// buffer, so retaining it as-is pins that buffer's whole backing array — up to
	// 8 MiB per session — the very transcript-byte retention this cache exists to
	// remove. A fresh slice also keeps the cached carry independent of a buffer the
	// caller still holds.
	return append([]byte(nil), carry...)
}

// managerChannelAbortsFromFacts counts the aborts inside the last `window` of the
// facts' own record time.
//
// ⚠️ The anchor is the MAXIMUM stamp in the transcript, never the last stamp and
// never the last abort: records can be out of order, and anchoring on the aborts
// themselves would make the window self-referential — three aborts an hour ago
// would always sit inside "the last 15 minutes of abort time" and the cause would
// never clear. Recency is measured against the transcript's own now.
//
// It returns 0 when no stamp parses: an undated transcript cannot establish
// recency, and firing on one would mark every transcript whose clock field failed
// to parse.
func managerChannelAbortsFromFacts(
	facts managerChannelAbortFacts,
	window time.Duration,
) int {
	if !facts.AnchorFound {
		return 0
	}
	earliest := facts.Anchor.Add(-window)
	count := 0
	for _, abort := range facts.Aborts {
		if !abort.Before(earliest) {
			count++
		}
	}
	return count
}

// managerChannelAborts counts the `Stream closed` aborts inside the last `window`
// of the tail's own record time. It is the byte form of the facts read; the wake
// job uses the facts cache instead.
func managerChannelAborts(tail []byte, window time.Duration) int {
	facts, _ := managerScanChannelAborts(managerChannelAbortFacts{}, tail, window)
	return managerChannelAbortsFromFacts(facts, window)
}

// managerLineChannelAbort reads one transcript line for managerChannelAborts:
// its record time, whether it has one, and whether it is a closed-channel abort.
//
// ⚠️ Every dated line still reports its stamp — only the message decode is
// skipped. The harness writes an abort's closed-channel wording as one unescaped
// run inside a single string, so a line without those bytes contributes only its
// stamp. The prefilter rests on that shape: wording split across two text blocks
// or spelled with JSON escapes would not be seen.
func managerLineChannelAbort(line []byte, abortMark []byte) (time.Time, bool, bool) {
	if !bytes.Contains(line, abortMark) {
		stamp, dated := managerLineStamp(line)
		return stamp, dated, false
	}
	record, ok := decodeTranscriptRecord(line)
	if !ok {
		return time.Time{}, false, false
	}
	stamp, dated := managerRecordStamp(record.Timestamp)
	if !dated || record.Message == nil {
		return stamp, dated, false
	}
	return stamp, true, managerRecordHasChannelAbort(
		transcriptContentBlocks(record.Message.Content),
	)
}

// managerRecordStamp parses a transcript record's timestamp.
func managerRecordStamp(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	stamp, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	return stamp, true
}

// managerRecordHasChannelAbort reports whether any block is a permission failure
// naming a closed channel.
func managerRecordHasChannelAbort(blocks []transcriptContentBlock) bool {
	for _, block := range blocks {
		if block.Type != "tool_result" || !block.IsError {
			continue
		}
		text := managerToolResultText(block.Content)
		if strings.Contains(text, managerPermFailureMark) &&
			strings.Contains(text, managerStuckStreamClosedMark) {
			return true
		}
	}
	return false
}

// managerStuckReason returns why a worker reads stuck, or "" when it does not.
// Four causes, in a load-bearing order — the most specific wins, so a lost
// permission channel is named as such rather than as a generic retry run.
func managerStuckReason(closerText string, tail []byte, channelTail []byte) string {
	if channelTail == nil {
		// The source's default: a caller with no wider read keeps the exact
		// reading the narrow tail gives.
		channelTail = tail
	}
	facts, _ := managerScanChannelAborts(
		managerChannelAbortFacts{},
		channelTail,
		managerStuckPermChannelWindow,
	)
	return managerStuckReasonFacts(closerText, tail, facts)
}

// managerStuckReasonFacts is managerStuckReason for a caller that already holds
// the channel facts — the wake job, which caches them instead of the tail. Empty
// facts fall back to the narrow tail, the same default the byte form takes for a
// nil channel tail.
func managerStuckReasonFacts(
	closerText string,
	tail []byte,
	channel managerChannelAbortFacts,
) string {
	if !channel.AnchorFound && len(channel.Aborts) == 0 {
		channel, _ = managerScanChannelAborts(
			managerChannelAbortFacts{},
			tail,
			managerStuckPermChannelWindow,
		)
	}
	outcomes := managerPermissionOutcomes(tail)
	run := managerTrailingFailures(outcomes)
	if run > 0 && managerRunHasStreamClosed(outcomes, run) {
		return managerStuckCauseStreamClosed
	}
	if managerChannelAbortsFromFacts(
		channel,
		managerStuckPermChannelWindow,
	) >= managerStuckPermChannelMin {
		return managerStuckCausePermissionChannel
	}
	if managerBlockedCloser(closerText) {
		return managerStuckCauseBlockedCloser
	}
	if run >= managerStuckPermissionFailures {
		return managerStuckCausePermissionFailures
	}
	return ""
}

// managerRunHasStreamClosed reports whether the trailing run of outcomes carries
// a closed channel.
func managerRunHasStreamClosed(outcomes []managerPermissionOutcome, run int) bool {
	for _, outcome := range outcomes[len(outcomes)-run:] {
		if outcome.StreamClosed {
			return true
		}
	}
	return false
}

// managerBlockedCloser reports a `🔴 BLOCKED` state line whose closer is not an
// answerable ask.
//
// ⚠️ That is the verb discriminator: a `🔴 BLOCKED` line accompanied by an
// answerable `👤 You:` verb is a worker that reached its own closer and told the
// operator where to answer — parked, not stuck. Only a panel that reads
// `nothing` (or carries no panel at all) means nobody was told.
func managerBlockedCloser(closerText string) bool {
	if !managerHasBlockedLine(closerText) {
		return false
	}
	// The body tested is the one managerCloserBody returns: the whole message
	// contains the panel's heading and prose, so the ask test must not run on the
	// raw text — that reads every panel as an ask. managerIsAsk normalizes
	// internally, so the body is passed through unwrapped.
	body, _ := managerCloserBody(closerText)
	return !managerIsAsk(body)
}

// managerHasBlockedLine reports a line starting with the blocked prefix. It is a
// line PREFIX, not a substring: a worker discussing the phrase also quotes it.
func managerHasBlockedLine(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), managerBlockedPrefix) {
			return true
		}
	}
	return false
}

// managerStuckGateReason forms the gate reason for a stuck cause, or "" for an
// empty cause. It is the only place the two prefixes are formed: `stuck:` is a
// headless worker, `stuck-tab:` a registered one, and the discriminator is
// registry presence.
func managerStuckGateReason(cause string, registered bool) string {
	if cause == "" {
		return ""
	}
	if registered {
		return "stuck-tab:" + cause
	}
	return "stuck:" + cause
}

// readRecentTail returns the transcript tail spanning at least `window` of its
// OWN record time, walking backward in chunks.
//
// ⚠️ A fixed byte window is the wrong unit for the channel read: on a long, busy
// transcript the aborts sit near the middle of the file while a 400 KB tail
// reaches only the last few tool results, so the count is zero and a session
// whose writes are aborting reads clean. Recency is measured in the unit the
// question is actually about, bounded by maxBytes and the file start.
//
// It takes a path rather than a session id and is a package function, not a
// TranscriptReader method: the reader's interface must not grow a third read for
// this.
func readRecentTail(path string, window time.Duration) ([]byte, bool) {
	tail, ok := readRecentTailWithInfo(path, window)
	return tail, ok
}

// readRecentTailWithInfo reads a transcript's tail spanning at least `window`
// of its own record time, walking backward in chunks.
func readRecentTailWithInfo(
	path string,
	window time.Duration,
) ([]byte, bool) {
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
	chunks := make([][]byte, 0)
	stamps := managerStampRange{}
	end := size
	for end > 0 && size-end < managerStuckReadMaxBytes {
		start := end - managerStuckReadChunkBytes
		if start < 0 {
			start = 0
		}
		if _, err := file.Seek(start, 0); err != nil {
			return nil, false
		}
		buffer := make([]byte, end-start)
		read, err := file.Read(buffer)
		if err != nil && read == 0 {
			return nil, false
		}
		chunks = append(chunks, buffer[:read])
		end = start
		stamps = stamps.extend(buffer[:read])
		if stamps.spans(window) {
			break
		}
	}
	return managerJoinChunks(chunks), true
}

// readRecentChannelAbortFacts reads a transcript's tail spanning at least
// `window` of its own record time and folds it into the closed-channel facts
// in ONE pass: a single buffer holds the tail (no per-chunk slice, no join
// copy), and each line is stamped and tested for an abort once.
//
// It answers the same facts as readRecentTailWithInfo followed by
// managerScanChannelAborts: a record split at a chunk boundary is malformed in
// both and is skipped, and an unterminated trailing line at EOF is the carry,
// not a counted record. The full-scan path of recentChannelAborts uses it; the
// tail bytes are never returned because no caller of that path keeps them.
func readRecentChannelAbortFacts(
	path string,
	window time.Duration,
) (managerChannelAbortFacts, []byte, os.FileInfo, bool) {
	file, err := os.Open(path)
	if err != nil {
		return managerChannelAbortFacts{}, nil, nil, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return managerChannelAbortFacts{}, nil, nil, false
	}
	tail, facts, ok := readBackwardChannelAbortTail(file, info.Size(), window)
	if !ok {
		return managerChannelAbortFacts{}, nil, nil, false
	}
	return managerFilterChannelAborts(facts, window), channelAbortCarry(tail), info, true
}

// readBackwardChannelAbortTail reads the transcript tail spanning at least
// `window` of its own record time into ONE buffer, folding the stamp range and
// the closed-channel facts as each backward chunk arrives.
//
// ⚠️ The read bound is checked BEFORE each chunk, exactly as
// readRecentTailWithInfo checks it, so the chunk that crosses the bound is read
// whole: the buffer holds up to maxBytes + one chunk.
func readBackwardChannelAbortTail(
	file *os.File,
	size int64,
	window time.Duration,
) ([]byte, managerChannelAbortFacts, bool) {
	if size <= 0 {
		return nil, managerChannelAbortFacts{}, true
	}
	limit := size
	if limit > managerStuckReadMaxBytes+managerStuckReadChunkBytes {
		limit = managerStuckReadMaxBytes + managerStuckReadChunkBytes
	}
	buf := make([]byte, limit)
	abortMark := []byte(managerStuckStreamClosedMark)
	stamps := managerStampRange{}
	facts := managerChannelAbortFacts{}
	end := size
	offset := len(buf)
	for end > 0 && size-end < managerStuckReadMaxBytes && offset > 0 {
		start := end - managerStuckReadChunkBytes
		if start < 0 {
			start = 0
		}
		if end-start > int64(offset) {
			start = end - int64(offset)
		}
		n := int(end - start)
		offset -= n
		if _, err := file.ReadAt(buf[offset:offset+n], start); err != nil {
			return nil, managerChannelAbortFacts{}, false
		}
		stamps, facts = managerFoldChannelAbortChunk(
			stamps, facts, buf[offset:offset+n], abortMark, end == size,
		)
		end = start
		if stamps.spans(window) {
			break
		}
	}
	return buf[offset:], facts, true
}

// channelAbortCarry returns the bytes after the tail's last complete line,
// copied so a cached carry never pins the read buffer.
func channelAbortCarry(tail []byte) []byte {
	return managerBoundCarry(tail[bytes.LastIndexByte(tail, '\n')+1:])
}

// managerFilterChannelAborts drops aborts older than the window behind the
// anchor. A fresh slice, never `facts.Aborts[:0]`: the cache hands facts values
// out by value and the array is shared, so an in-place compaction would rewrite
// a slice another reader still holds.
func managerFilterChannelAborts(
	facts managerChannelAbortFacts,
	window time.Duration,
) managerChannelAbortFacts {
	if !facts.AnchorFound {
		return facts
	}
	earliest := facts.Anchor.Add(-window)
	kept := make([]time.Time, 0, len(facts.Aborts))
	for _, abort := range facts.Aborts {
		if !abort.Before(earliest) {
			kept = append(kept, abort)
		}
	}
	facts.Aborts = kept
	return facts
}

// managerFoldChannelAbortChunk folds one chunk of transcript bytes into the
// stamp range and the closed-channel facts in one walk: the chunk-local half
// of managerScanChannelAborts, without the whole-tail split. A line that ends
// at the chunk's last newline or at the chunk's end is the same line
// managerScanChannelAborts sees after managerJoinChunks inserts the boundary
// newline, so a record split at a chunk boundary is skipped by both.
func managerFoldChannelAbortChunk(
	stamps managerStampRange,
	facts managerChannelAbortFacts,
	chunk []byte,
	abortMark []byte,
	eofChunk bool,
) (managerStampRange, managerChannelAbortFacts) {
	for len(chunk) > 0 {
		line := chunk
		terminated := false
		if index := bytes.IndexByte(chunk, '\n'); index >= 0 {
			line, chunk = chunk[:index], chunk[index+1:]
			terminated = true
		} else {
			chunk = nil
		}
		stamp, dated, abort := managerLineChannelAbort(line, abortMark)
		if !dated {
			continue
		}
		if !stamps.found || stamp.Before(stamps.earliest) {
			stamps.earliest = stamp
		}
		if !stamps.found || stamp.After(stamps.latest) {
			stamps.latest = stamp
		}
		stamps.found = true
		// ⚠️ An unterminated trailing line at EOF is the carry, not a counted
		// record: the tail-then-scan pair left it unscanned, so the next delta
		// fold (which prepends the carry) counts it once instead of this scan
		// counting it and the fold counting it again.
		if !terminated && eofChunk {
			continue
		}
		if !facts.AnchorFound || stamp.After(facts.Anchor) {
			facts.Anchor, facts.AnchorFound = stamp, true
		}
		if abort {
			facts.Aborts = append(facts.Aborts, stamp)
		}
	}
	return stamps, facts
}

// managerJoinChunks joins backward-read chunks in file order with one newline
// between them, so both halves of a record split at a chunk boundary fail to
// parse rather than one being miscounted.
//
// ⚠️ The destination is sized up front. Growing it with append alone re-copies
// the whole accumulated tail on every doubling — 39.6 MB allocated to build one
// 8 MB tail, five times the result — and a full tail read runs once per pass
// over every session that misses the channel-abort cache.
func managerJoinChunks(chunks [][]byte) []byte {
	total := 0
	for _, chunk := range chunks {
		total += len(chunk)
	}
	if len(chunks) > 1 {
		total += len(chunks) - 1
	}
	joined := make([]byte, 0, total)
	for index := len(chunks) - 1; index >= 0; index-- {
		if len(joined) > 0 {
			joined = append(joined, '\n')
		}
		joined = append(joined, chunks[index]...)
	}
	return joined
}

// managerStampRange is the earliest and latest record stamp of the chunks read
// so far. The read loop folds one chunk into it per backward step, so the tail's
// recency is answered in O(bytes) — each byte is decoded exactly once.
//
// ⚠️ The fold is incremental on purpose. The previous shape called a
// spans-window helper over the ACCUMULATED chunk list once per step, so every
// chunk was decoded again on every later step: up to
// managerStuckReadMaxBytes/400 KB = 20 passes over the same bytes. With a full
// decode that measured 146 MB allocated for one 8 MB tail read; with a
// stamp-only decode it is still 49 MB, because the timestamp string is decoded
// 20 times over. Folding one chunk per step removes the multiplier instead of
// shaving it.
//
// ⚠️ It reads the stamp through managerLineStamp, never decodeTranscriptRecord.
// A full decode copies `message.content` for every record, and only the stamp is
// read here. The two agree on every line: both reject a blank or malformed line,
// and a record without a parseable timestamp contributes nothing to either.
//
// ⚠️ The lines are walked with bytes.IndexByte, never bytes.Split. Split
// materialises a [][]byte header per line — ~10 000 per 400 KB chunk — and none
// of it outlives the walk.
//
// ⚠️ A record split across a chunk boundary is skipped by both halves, which can
// only stop the loop one chunk late, never early; the final managerJoinChunks
// still inserts the newline that makes the split record fail to parse in the
// tail.
type managerStampRange struct {
	earliest time.Time
	latest   time.Time
	found    bool
}

// extend folds one chunk's record stamps into the range.
func (r managerStampRange) extend(chunk []byte) managerStampRange {
	for len(chunk) > 0 {
		line := chunk
		if index := bytes.IndexByte(chunk, '\n'); index >= 0 {
			line, chunk = chunk[:index], chunk[index+1:]
		} else {
			chunk = nil
		}
		stamp, parsed := managerLineStamp(line)
		if !parsed {
			continue
		}
		if !r.found || stamp.Before(r.earliest) {
			r.earliest = stamp
		}
		if !r.found || stamp.After(r.latest) {
			r.latest = stamp
		}
		r.found = true
	}
	return r
}

// spans reports whether the folded stamps cover at least window.
func (r managerStampRange) spans(window time.Duration) bool {
	return r.found && r.latest.Sub(r.earliest) >= window
}
