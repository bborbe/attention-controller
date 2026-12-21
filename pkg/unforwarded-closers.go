// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// UnforwardedClosersJobName is the job's identity in every log line it writes.
const UnforwardedClosersJobName = "attention-unforwarded-closers"

// UnforwardedClosersInterval is how often the check runs. It matches the 900 s
// StartInterval of the launchd job this replaces, so the port changes where the
// tick runs, not how often it runs.
const UnforwardedClosersInterval = 900 * time.Second

const (
	// defaultUnforwardedWindow is the launchd job's `--hours 24`.
	defaultUnforwardedWindow = 24 * time.Hour
	// defaultUnforwardedGrace is the launchd job's `--grace 120`: a question row
	// younger than this has not had time to be forwarded yet.
	defaultUnforwardedGrace = 120 * time.Second
)

// The waiting-verb contract, written INDEPENDENTLY of the Stop hook's own
// predicate in `~/.claude/hooks/attention-log.py`.
//
// ⚠️ That independence is the whole point of the check: if this matcher were
// derived from the hook's predicate, a regression in the hook would blind the
// hook and this diagnostic together, and a lost gate would read as a clean
// scan. Every rule here is therefore stated from the closer contract, not
// imported from the hook.
var (
	// waitVerbPattern is what makes a closer wait on the operator: a pick menu,
	// an approve, a review, or a command the operator runs.
	waitVerbPattern = regexp.MustCompile(`(?i)^(pick\b|approve\s*:|review\s*:|you\s+run\s*:)`)
	// parkedPattern is a closer that names the event it waits for. It is not a
	// question the operator can answer now, so it is not a loss.
	parkedPattern = regexp.MustCompile(`(?i)^later\s*\(on\b`)
	// noReplyPattern is a closer that explicitly asks for no reply. The trailing
	// clause may be preceded by an em/en dash and may carry one trailing word.
	noReplyPattern = regexp.MustCompile(
		`(?i)(^|[—–]\s*)(no reply( needed)?|nothing needed|no action needed)(\s+\w{1,12})?[.!]?\s*$`,
	)
	// stateGlyphPattern is a closer panel's state line. A fenced block carrying
	// one is a panel, not a quote of another session's closer.
	stateGlyphPattern = regexp.MustCompile(`^[*_\s]*(🟢|🟡|🔴|🔵|⚪|⏰)`)
	// closerPattern is the `👤 You:` line, tolerant of emphasis and of the colon
	// written detached (`👤 You : pick — …`) or the name padded (`👤  You:`).
	closerPattern = regexp.MustCompile(`^[*_\s]*👤\s*You\s*[*_]*\s*:\s*[*_]*\s*:?(.*)$`)
	// closerDecoration is the emphasis a session wraps a closer line in.
	closerDecoration = regexp.MustCompile("[`*_]")
	// postedCardPattern is a closer that names an attention card it already
	// posted. That card IS the delivered item, so counting the closer would
	// report a loss that is not one.
	postedCardPattern = regexp.MustCompile(`(?i)\bcard\s+[0-9a-f]{32}\b`)
)

// UnforwardedOutcome is the three-valued result of one scan.
//
// ⚠️ It is the in-process replacement for the launchd job's exit code: 0 none
// found, 1 found, 2 read error. A read error is a DISTINCT outcome and never a
// zero count, so a crash can never read as "nothing lost".
type UnforwardedOutcome string

const (
	// UnforwardedOutcomeNone means the scan completed and found nothing.
	UnforwardedOutcomeNone UnforwardedOutcome = "none"
	// UnforwardedOutcomeFound means the scan completed and found at least one.
	UnforwardedOutcomeFound UnforwardedOutcome = "found"
	// UnforwardedOutcomeReadError means the scan could not read its inputs.
	UnforwardedOutcomeReadError UnforwardedOutcome = "read-error"
)

// UnforwardedFinding is one attention item that should have reached the store
// but did not.
type UnforwardedFinding struct {
	// Item is the item id's first eight characters.
	Item string
	// Session is the session that recorded the row, when it carries one.
	Session string
	// Kind is the recorded row kind: `idle`, `question` or `permission`.
	Kind string
	// Why says which detector found it.
	Why string
	// Ask is the waiting closer's text, for an idle row.
	Ask string
}

// UnforwardedScan is one pass over the attention state directory.
type UnforwardedScan struct {
	// Scanned is how many `open` rows fell inside the window.
	Scanned int
	// Findings is what the two detectors counted.
	Findings []UnforwardedFinding
	// Err is the read error, when the scan could not complete.
	Err error
}

// Outcome maps the scan onto the three-outcome contract.
func (s UnforwardedScan) Outcome() UnforwardedOutcome {
	if s.Err != nil {
		return UnforwardedOutcomeReadError
	}
	if len(s.Findings) > 0 {
		return UnforwardedOutcomeFound
	}
	return UnforwardedOutcomeNone
}

// UnforwardedClosersConfig is the scanner's inputs.
type UnforwardedClosersConfig struct {
	// StateDir holds the producers' `*.events.jsonl` files, `suppressed.jsonl`
	// and the per-session `<sid>.posted.json` files.
	StateDir string
	// Store is the attention store the forwarded lookup reads.
	//
	// ⚠️ It replaced `WatcherLog` on 2026-11-16. The lookup used to parse the
	// watcher's ` open <kind> <item8> ->` lines, but that log stopped being
	// written at 2026-11-15T15:44:20 and the Go ingest writes to the
	// controller's own stderr log instead — so the lookup matched nothing and
	// every row in the window read as unforwarded (`unforwarded` climbed
	// 0 → 948 over one day). A nil store is a read error, never a clean scan:
	// a scan with no forwarded source would report every row as lost.
	Store AttentionStore
	// TranscriptRoot bounds which transcripts may be read: a path outside it is
	// ignored, so a poisoned state file cannot aim this reader at any local file.
	TranscriptRoot string
	// Window is how far back the scan looks. Zero means 24 h.
	Window time.Duration
	// Grace is how long a question row must exist before it is due. Zero means
	// 120 s.
	Grace time.Duration
	// Now is the clock. Nil means the real clock.
	Now libtime.CurrentDateTimeGetter
}

// unforwardedForwardedMargin widens the forwarded lookup's time bound below the
// scan window, to absorb clock skew between the hook that stamps an event row and
// the store that stamps the item it became.
//
// ⚠️ The lookup is bounded by TIME, and the bound is exact rather than a trade.
// A row is forwarded when the store holds an item whose dedup_key is that row's
// id, and that item is CREATED by ingesting that row — the store stamps its own
// `Now()` at push, and a suppressed re-push only moves it forward. So no item
// created before the window can forward a row inside it, and reading only items
// created since `window.since - margin` misses nothing.
//
// Both earlier bounds were the wrong shape. A 20000-item page (v0.91.4) is a
// COUNT bound on a time question: measured 2026-11-16 it read `unforwarded=67`
// against a full reconciliation's 56, because more than 20000 items were created
// inside the window. Unbounded (v0.91.5) fixed that but decoded every row ever
// written on every scan — ~1.8 GB of allocation per pass — and History's page
// cache then kept the whole store on the heap between scans.
//
// Both clocks run on the same host, so the skew is milliseconds; five minutes is
// a wide safety margin that costs a few hundred extra decodes, not a lifetime.
const unforwardedForwardedMargin = 5 * time.Minute

// UnforwardedClosersScanner counts attention items that should have reached the
// store but did not.
type UnforwardedClosersScanner struct {
	stateDir       string
	store          AttentionStore
	transcriptRoot string
	window         time.Duration
	grace          time.Duration
	now            libtime.CurrentDateTimeGetter
	transcripts    *transcriptMessagesCache
	eventFiles     *unforwardedEventFileCache
}

// NewUnforwardedClosersScanner builds a scanner over the given inputs.
func NewUnforwardedClosersScanner(config UnforwardedClosersConfig) *UnforwardedClosersScanner {
	window := config.Window
	if window <= 0 {
		window = defaultUnforwardedWindow
	}
	grace := config.Grace
	if grace <= 0 {
		grace = defaultUnforwardedGrace
	}
	now := config.Now
	if now == nil {
		now = libtime.NewCurrentDateTime()
	}
	return &UnforwardedClosersScanner{
		stateDir:       config.StateDir,
		store:          config.Store,
		transcriptRoot: config.TranscriptRoot,
		window:         window,
		grace:          grace,
		now:            now,
		transcripts:    newTranscriptMessagesCache(),
		eventFiles:     newUnforwardedEventFileCache(),
	}
}

// Scan performs one pass and returns what it counted.
func (s *UnforwardedClosersScanner) Scan(ctx context.Context) UnforwardedScan {
	if err := s.checkStateDir(ctx); err != nil {
		return UnforwardedScan{Err: err}
	}
	current := s.now.Now()
	forwarded, err := s.readForwarded(
		ctx,
		libtime.DateTime(current.Time().Add(-s.window-unforwardedForwardedMargin)),
	)
	if err != nil {
		return UnforwardedScan{Err: err}
	}
	suppressed, err := s.readSuppressed(ctx)
	if err != nil {
		return UnforwardedScan{Err: err}
	}
	now := unixSeconds(current)
	window := unforwardedWindow{
		since:      now - s.window.Seconds(),
		until:      now,
		now:        now,
		forwarded:  forwarded,
		suppressed: suppressed,
	}
	findings, scanned, err := s.scanEventFiles(ctx, window)
	if err != nil {
		return UnforwardedScan{Err: err}
	}
	return UnforwardedScan{Scanned: scanned, Findings: findings}
}

// checkStateDir refuses a missing or non-directory state dir. It is the read
// that turns a bad `--state-dir` into a loud error instead of an empty scan.
func (s *UnforwardedClosersScanner) checkStateDir(ctx context.Context) error {
	info, err := os.Stat(s.stateDir)
	if err != nil {
		return errors.Wrapf(ctx, err, "state dir %s", s.stateDir)
	}
	if !info.IsDir() {
		return errors.Errorf(ctx, "state dir %s is not a directory", s.stateDir)
	}
	return nil
}

// unforwardedWindow carries one scan's bounds and read inputs.
type unforwardedWindow struct {
	since      float64
	until      float64
	now        float64
	forwarded  map[string]struct{}
	suppressed map[string][]float64
}

// unforwardedTranscriptMessage is one assistant text message from a transcript.
type unforwardedTranscriptMessage struct {
	At   float64
	Text string
}

// unforwardedForwardedLedger is the append-only delivery ledger the ingest writes
// on every successful push, inside the same state dir the scan reads.
//
// ⚠️ It exists because the store is NOT a durable delivery record. An open item
// is removed once its `expires_at` passes (the store's 24 h default), and the
// retired pre-v0.90 liveness prune removed items regardless of expiry.
// `readForwarded` reads that same store, so a gate that WAS delivered and whose
// item was later pruned read as lost — 25 of the 26 question/permission findings
// on 2026-11-17 were exactly this. The ledger is written at push success and is
// never pruned, so the delivery evidence outlives the item it describes.
const unforwardedForwardedLedger = "forwarded.jsonl"

// unforwardedRepresentationPrefix is the dedup-key prefix the job itself uses when
// it re-presents a lost gate as a card. The suffix is the row's own item id.
const unforwardedRepresentationPrefix = "unforwarded:"

// readForwarded collects the item ids that are known delivered, keyed by the same
// eight-character prefix the scan compares against.
//
// Three sources, unioned, because each covers a case the others cannot:
//   - the STORE — an item whose `dedup_key` is the row's item id, in ANY state.
//     This is the independent proof the ingest carried the row. The previous
//     implementation read the watcher's log instead, and when that log stopped
//     being written the lookup silently matched nothing: every row read as
//     unforwarded and the count climbed without plateau.
//   - the LEDGER — a row the ingest delivered whose store item has since been
//     pruned. The store can no longer speak for it, so the delivery mark does.
//   - the JOB'S OWN re-presentation — a row this arm already put on the board as
//     an `unforwarded:<item>` card. Carding IS delivery, so counting the row
//     afterwards would make the check count its own recovery as a loss forever.
//
// ⚠️ A nil store is an error, not an empty set. An empty set is exactly what the
// retired log produced, so returning one here would restore the defect this
// check exists to fix — and it would do it silently, because an empty forwarded
// set looks the same as a store with nothing in it. The ledger is the opposite:
// a missing ledger is an empty set, because every deployment predates it and a
// scan that errored until the first push would report a read-error on a healthy
// board.
func (s *UnforwardedClosersScanner) readForwarded(
	ctx context.Context,
	since libtime.DateTime,
) (map[string]struct{}, error) {
	if s.store == nil {
		return nil, errors.Errorf(ctx, "no store configured for the forwarded lookup")
	}
	items, err := s.store.HistoryCreatedSince(ctx, since)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "read forwarded items from store")
	}
	forwarded := make(map[string]struct{}, len(items))
	for _, item := range items {
		key := string(item.DedupKey)
		if key == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(key, unforwardedRepresentationPrefix); ok {
			forwarded[firstEight(rest)] = struct{}{}
			continue
		}
		forwarded[firstEight(key)] = struct{}{}
	}
	delivered, err := s.readForwardedLedger(ctx, unixSeconds(since))
	if err != nil {
		return nil, err
	}
	for item := range delivered {
		forwarded[item] = struct{}{}
	}
	return forwarded, nil
}

// readForwardedLedger collects the item ids the ingest recorded as delivered at
// or after `since`, keyed by the same eight-character prefix the scan compares.
//
// A malformed line is skipped for the same reason readSuppressed skips one: the
// ledger is best-effort evidence, and a single unparseable line must not turn the
// whole scan into a read error.
func (s *UnforwardedClosersScanner) readForwardedLedger(
	ctx context.Context,
	since float64,
) (map[string]struct{}, error) {
	path := filepath.Join(s.stateDir, unforwardedForwardedLedger)
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]struct{}{}, nil
		}
		return nil, errors.Wrapf(ctx, err, "read forwarded ledger %s", path)
	}
	defer fh.Close()
	delivered := make(map[string]struct{})
	scanner := newLineScanner(fh)
	for scanner.Scan() {
		if err := checkCanceled(ctx); err != nil {
			return nil, err
		}
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		item, ok := record["item"].(string)
		if !ok || item == "" {
			continue
		}
		at, ok := asFloat(record["ts"])
		if !ok || at < since {
			continue
		}
		delivered[firstEight(item)] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrapf(ctx, err, "read forwarded ledger %s", path)
	}
	return delivered, nil
}

// readSuppressed collects the hook's own suppression records, keyed by session.
//
// A malformed line is skipped: the record is best-effort evidence, and a single
// unparseable line must not turn the whole scan into a read error.
func (s *UnforwardedClosersScanner) readSuppressed(
	ctx context.Context,
) (map[string][]float64, error) {
	path := filepath.Join(s.stateDir, "suppressed.jsonl")
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string][]float64{}, nil
		}
		return nil, errors.Wrapf(ctx, err, "read suppressed %s", path)
	}
	defer fh.Close()
	suppressed := make(map[string][]float64)
	scanner := newLineScanner(fh)
	for scanner.Scan() {
		if err := checkCanceled(ctx); err != nil {
			return nil, err
		}
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		session, ok := record["session_id"].(string)
		if !ok {
			continue
		}
		at, ok := asFloat(record["ts"])
		if !ok {
			continue
		}
		suppressed[session] = append(suppressed[session], at)
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrapf(ctx, err, "read suppressed %s", path)
	}
	return suppressed, nil
}

// scanEventFiles walks every producer's event log.
func (s *UnforwardedClosersScanner) scanEventFiles(
	ctx context.Context,
	window unforwardedWindow,
) ([]UnforwardedFinding, int, error) {
	paths, err := filepath.Glob(filepath.Join(s.stateDir, "*.events.jsonl"))
	if err != nil {
		return nil, 0, errors.Wrapf(ctx, err, "glob attention state %s", s.stateDir)
	}
	findings := make([]UnforwardedFinding, 0, 4)
	scanned := 0
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if err := checkCanceled(ctx); err != nil {
			return nil, 0, err
		}
		seen[path] = true
		fileFindings, fileScanned, err := s.scanEventFile(ctx, path, window)
		if err != nil {
			return nil, 0, err
		}
		findings = append(findings, fileFindings...)
		scanned += fileScanned
	}
	s.eventFiles.prune(seen)
	return findings, scanned, nil
}

// scanEventFile reads one producer's event log through the parsed-record cache,
// so an unchanged file costs a stat and a grown file parses only the appended
// lines.
func (s *UnforwardedClosersScanner) scanEventFile(
	ctx context.Context,
	path string,
	window unforwardedWindow,
) ([]UnforwardedFinding, int, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, 0, scanError(ctx, path, err)
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil {
		return nil, 0, scanError(ctx, path, err)
	}
	records, ok := s.eventFiles.records(ctx, path, fh, info, window.since)
	if !ok {
		if err := checkCanceled(ctx); err != nil {
			return nil, 0, err
		}
		return nil, 0, scanError(ctx, path, errors.Errorf(ctx, "incomplete event-file read"))
	}
	findings := make([]UnforwardedFinding, 0, 4)
	scanned := 0
	for i := range records {
		if err := checkCanceled(ctx); err != nil {
			return nil, 0, err
		}
		finding, counted := s.scanEvent(ctx, records[i], window)
		if !counted {
			continue
		}
		scanned++
		if finding != nil {
			findings = append(findings, *finding)
		}
	}
	return findings, scanned, nil
}

// scanEvent classifies one event record. It returns the finding (nil when the
// row is not a loss) and whether the row counted toward `scanned`.
func (s *UnforwardedClosersScanner) scanEvent(
	ctx context.Context,
	record unforwardedEventRecord,
	window unforwardedWindow,
) (*UnforwardedFinding, bool) {
	at := float64(record.Ts)
	if at < window.since || at > window.until {
		return nil, false
	}
	item := firstEight(record.ItemID)
	kind := record.Kind
	switch kind {
	case "question", "permission":
		return s.questionFinding(at, item, kind, record, window), true
	case "idle":
		if record.Event != "Stop" {
			return nil, true
		}
		return s.idleFinding(ctx, at, item, record, window), true
	default:
		return nil, true
	}
}

// questionFinding reports a question or permission row with no forward line,
// once it is older than the grace window.
func (s *UnforwardedClosersScanner) questionFinding(
	at float64,
	item string,
	kind string,
	record unforwardedEventRecord,
	window unforwardedWindow,
) *UnforwardedFinding {
	if window.now-at < s.grace.Seconds() {
		return nil
	}
	if _, ok := window.forwarded[item]; ok {
		return nil
	}
	// ⚠️ The ask is the row's own `detail`, carried whole. It used to be
	// omitted, so the push fell back to the literal `lost <kind> gate — no
	// forward line` and the operator was handed a decision about a question
	// nobody could read. A row with no captured ask is recorded here and
	// never posted: a card whose payload is a placeholder is worse than no
	// card, because it costs a wake and cannot be answered.
	ask := strings.TrimSpace(record.Detail)
	if ask == "" {
		glog.V(2).Infof(
			"job=%s action=skip_no_ask item=%s kind=%s — recorded, not carded",
			UnforwardedClosersJobName,
			item,
			kind,
		)
		return nil
	}
	return &UnforwardedFinding{
		Item:    item,
		Session: record.SessionID,
		Kind:    kind,
		Why:     "no forward line",
		Ask:     ask,
	}
}

// idleFinding reports an idle row whose turn's final assistant message carries
// a waiting closer, after subtracting the four hook-contract exemptions.
//
// ⚠️ A row already DELIVERED is not reported, and that is the same check
// questionFinding applies — its absence here was the re-mint loop this arm
// carried into 2026-11-23: one idle row (`f5fef254…`, a `you run:` closer for an
// already-merged PR) was re-presented as 33 `unforwarded:f5fef254` cards across
// 22 hours, one per scan cycle.
//
// ⚠️ The evidence must come from the store's history, not from an open card.
// The store dedups a re-push only while the item is OPEN, so DISMISSING a card
// frees its dedup key for the next push — a scan that asked "is a card open?"
// would re-mint right after every dismissal, which is the operator-visible
// loop. `readForwarded` reads the history in ANY state, so a dismissed card
// still marks its row delivered and the loop is cut at the generator.
func (s *UnforwardedClosersScanner) idleFinding(
	ctx context.Context,
	at float64,
	item string,
	record unforwardedEventRecord,
	window unforwardedWindow,
) *UnforwardedFinding {
	if _, ok := window.forwarded[item]; ok {
		return nil
	}
	session := record.SessionID
	if suppressedWithin(window.suppressed[session], at) {
		return nil
	}
	transcript := s.safeTranscript(record.Transcript)
	ask := finalAssistantAsk(ctx, transcript, at, s.transcripts)
	if ask == "" {
		return nil
	}
	if normalizeCloser(ask) == s.postedCloser(session) {
		return nil
	}
	return &UnforwardedFinding{
		Item:    item,
		Session: session,
		Kind:    "idle",
		Why:     "waiting closer recorded idle",
		Ask:     ask,
	}
}

// waitingAsk returns the ask a message's final closer would own if it waits.
//
// Decoration-tolerant, and deliberately written from the closer contract rather
// than from the hook's predicate. It mirrors the hook's three ownership rules,
// because reporting a loss the hook never owed is as wrong as missing one:
//   - an UNFENCED `👤 You:` line wins; fenced closers are considered only when
//     there is no unfenced one;
//   - a fenced block counts only when it is a one-line closer, or a closer panel
//     (a state glyph beside the closer);
//   - blank lines are not content, and an unterminated fence is dropped.
func waitingAsk(message string) string {
	if message == "" {
		return ""
	}
	unfenced := make([]string, 0, 2)
	fenced := make([]string, 0, 2)
	block := make([]string, 0, 4)
	inFence := false
	for _, line := range strings.Split(message, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if inFence {
				if closer, ok := blockCloser(block); ok {
					fenced = append(fenced, closer)
				}
			}
			inFence = !inFence
			block = block[:0]
			continue
		}
		if inFence {
			block = append(block, trimmed)
			continue
		}
		if match := closerPattern.FindStringSubmatch(trimmed); match != nil {
			unfenced = append(unfenced, match[1])
		}
	}
	asks := unfenced
	if len(asks) == 0 {
		asks = fenced
	}
	if len(asks) == 0 {
		return ""
	}
	ask := strings.Trim(closerDecoration.ReplaceAllString(asks[len(asks)-1], ""), " :")
	if !waitVerbPattern.MatchString(ask) ||
		parkedPattern.MatchString(ask) ||
		noReplyPattern.MatchString(ask) ||
		postedCardPattern.MatchString(ask) {
		return ""
	}
	return ask
}

// blockCloser returns the last closer in a fenced block when the block is a
// one-line closer or a closer panel, and false otherwise.
func blockCloser(block []string) (string, bool) {
	lines := make([]string, 0, len(block))
	for _, line := range block {
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "", false
	}
	panel := false
	closers := make([]string, 0, 1)
	for _, line := range lines {
		if stateGlyphPattern.MatchString(line) {
			panel = true
		}
		if match := closerPattern.FindStringSubmatch(line); match != nil {
			closers = append(closers, match[1])
		}
	}
	if len(closers) == 0 || (len(lines) != 1 && !panel) {
		return "", false
	}
	return closers[len(closers)-1], true
}

// postedCloser returns the closer this session already posted a card for.
//
// The hook's `echoes_posted_card` exemption, mirrored: `<sid>.posted.json` is
// written when a closer is deliberately posted, and counting it here would
// report a loss that is not one. An unreadable or malformed file returns "" —
// i.e. the closer is counted, the safe direction for a check whose job is to
// make losses visible.
func (s *UnforwardedClosersScanner) postedCloser(session string) string {
	if !safeSessionID(session) {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(s.stateDir, session+".posted.json"))
	if err != nil {
		return ""
	}
	var record map[string]any
	if json.Unmarshal(data, &record) != nil {
		return ""
	}
	closer, ok := record["closer"].(string)
	if !ok {
		return ""
	}
	return normalizeCloser(closer)
}

// safeSessionID refuses a session id that would aim a read outside the state
// dir. The id is read verbatim from an events record.
func safeSessionID(session string) bool {
	return session != "" &&
		!strings.HasPrefix(session, ".") &&
		!strings.ContainsAny(session, "/\\")
}

// normalizeCloser is the comparison form: punctuation-insensitive and
// whitespace-collapsed. Applied to BOTH sides of the posted-closer comparison,
// because the ask has its decoration stripped while `<sid>.posted.json` stores
// the closer verbatim.
func normalizeCloser(value string) string {
	cleaned := closerDecoration.ReplaceAllString(value, "")
	return strings.Join(strings.Fields(cleaned), " ")
}

// safeTranscript returns `path` when it resolves under the transcript root, and
// "" otherwise. The path is read verbatim from an events record, and a
// corrupted or poisoned state file would otherwise aim this reader at any local
// file.
func (s *UnforwardedClosersScanner) safeTranscript(path string) string {
	if path == "" {
		return ""
	}
	root := s.transcriptRoot
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
		return ""
	}
	return resolved
}

// finalAssistantAsk returns the waiting ask of the last assistant message at or
// before `at` (+1 s slack), or "" when the transcript cannot be read or that
// message owns no waiting ask.
func finalAssistantAsk(
	ctx context.Context,
	path string,
	at float64,
	transcripts *transcriptMessagesCache,
) string {
	if path == "" {
		return ""
	}
	return transcripts.FinalAsk(ctx, path, at)
}

// readAssistantMessagesFrom parses one open transcript's assistant text
// messages, sorted by timestamp. It parses only complete lines (those ending in
// a newline): a trailing partial line is left for the next read, so a full read
// and an incremental tail read of the same file agree on what a line is.
//
// ⚠️ `complete` is false when the scan could not finish — a canceled context or
// a read error. The caller still receives the messages parsed so far, but must
// not retain them: a partial reading cached under a `(size, mtime)` stamp would
// answer every later pass with an incomplete list, and a truncated list reads as
// "nothing was lost", which is the one failure this job exists to prevent.
func readAssistantMessagesFrom(
	ctx context.Context,
	fh *os.File,
) ([]unforwardedTranscriptMessage, bool) {
	messages, _, complete := readAssistantMessagesTail(ctx, fh, 0)
	if !complete {
		return messages, false
	}
	sort.SliceStable(messages, func(i int, j int) bool {
		return messages[i].At < messages[j].At
	})
	return messages, true
}

// parseAssistantMessageLine parses one transcript line into its assistant text
// message, reporting false for any other record.
func parseAssistantMessageLine(line []byte) (unforwardedTranscriptMessage, bool) {
	if !bytes.Contains(line, []byte(`"assistant"`)) || !bytes.Contains(line, []byte(`"text"`)) {
		return unforwardedTranscriptMessage{}, false
	}
	var record map[string]any
	if json.Unmarshal(line, &record) != nil {
		return unforwardedTranscriptMessage{}, false
	}
	if asString(record["type"]) != "assistant" {
		return unforwardedTranscriptMessage{}, false
	}
	at, ok := transcriptEpoch(record["timestamp"])
	if !ok {
		return unforwardedTranscriptMessage{}, false
	}
	text := messageText(record["message"])
	if strings.TrimSpace(text) == "" {
		return unforwardedTranscriptMessage{}, false
	}
	return unforwardedTranscriptMessage{At: at, Text: text}, true
}

// messageText joins a transcript record's assistant text content blocks.
func messageText(message any) string {
	record, ok := message.(map[string]any)
	if !ok {
		return ""
	}
	content, ok := record["content"].([]any)
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(content))
	for _, entry := range content {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if asString(block["type"]) != "text" {
			continue
		}
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// transcriptEpoch parses a transcript timestamp into epoch seconds.
func transcriptEpoch(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case string:
		return parseISOEpoch(typed)
	default:
		return 0, false
	}
}

// parseISOEpoch parses an ISO-8601 timestamp into epoch seconds. A timestamp
// with no zone is read in local time, matching the launchd job's behaviour.
func parseISOEpoch(value string) (float64, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return unixSecondsFromTime(parsed), true
		}
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", value, time.Local); err == nil {
		return unixSecondsFromTime(parsed), true
	}
	return 0, false
}

// unixSeconds converts a libtime reading to epoch seconds.
func unixSeconds(value libtime.DateTime) float64 {
	return unixSecondsFromTime(value.Time())
}

// unixSecondsFromTime converts a time instant to epoch seconds.
func unixSecondsFromTime(value time.Time) float64 {
	return float64(value.UnixNano()) / float64(time.Second)
}

// unforwardedSuppressionWindow is how far before an open row a suppression
// record still explains it.
//
// ⚠️ 6 s, not the one second this replaced. The hook writes the suppression and
// then opens the idle row in the SAME turn, and the gap between the two writes
// is the mint attempt's own I/O. Measured 2026-11-17 over the suppression→open
// pairs on disk: 45 fell within 1 s and 3 at 5.005–5.006 s. The 1 s window read
// all three slow pairs as losses — three of the findings behind the
// `unforwarded=37` reading that filed this repair. 6 s covers the measured
// maximum with ~1 s headroom and stays bounded: a 30 s-old suppression is NOT
// exempted (pinned by a spec), so a real closer minted in a later turn is still
// counted.
const unforwardedSuppressionWindow = 6 * time.Second

// suppressedWithin reports whether a suppression record falls in the window
// before the open that its own turn's mint wrote.
func suppressedWithin(timestamps []float64, at float64) bool {
	lower := at - unforwardedSuppressionWindow.Seconds()
	for _, candidate := range timestamps {
		if lower <= candidate && candidate <= at {
			return true
		}
	}
	return false
}

// newLineScanner builds a scanner whose buffer holds the long lines a
// transcript can carry.
func newLineScanner(fh *os.File) *bufio.Scanner {
	scanner := bufio.NewScanner(fh)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	return scanner
}

// checkCanceled returns a cancellation error when ctx is done.
//
// ⚠️ The live scan walks thousands of records and can take seconds, so each
// loop checks it: without this a shutdown waits for the whole walk, and a
// cancelled context would be ignored until the scan finished anyway.
func checkCanceled(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return errors.Wrap(ctx, ctx.Err(), "scan cancelled")
	default:
		return nil
	}
}

// asString renders a decoded JSON value as a string. A non-string value renders
// the way Python's `str()` did, so a malformed record cannot crash the scan.
func asString(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

// asFloat decodes a JSON number or numeric string.
func asFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// firstEight returns the first eight characters of an item id.
func firstEight(value string) string {
	runes := []rune(value)
	if len(runes) > 8 {
		runes = runes[:8]
	}
	return string(runes)
}
