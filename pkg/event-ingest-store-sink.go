// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/attnlog"
	"github.com/bborbe/attention-controller/pkg/windows"
)

// eventIngestPayloadLimit bounds the detail forwarded as the item's payload.
// The hook's detail carries prose, and the board renders it as one block; a
// multi-kilobyte detail is a display defect rather than more information.
const eventIngestPayloadLimit = 2000

// CardPayloadLimit is the exported form of eventIngestPayloadLimit: the cap on
// a stored card's rendered `<Tool>: <detail>` payload.
//
// ⚠️ It is exported for the permission-answer hook, whose expect prefix must be
// cut and scrubbed at exactly the same boundary as the payload it matches
// against. A second literal in the hook drifted from this one the moment the
// cap moved; one constant keeps the two sides of the comparison equal.
const CardPayloadLimit = eventIngestPayloadLimit

// questionCardPayloadPrefix is the `<tool>: ` form a question card published as
// a permission card carries in its payload. The permission-tier classifier parses
// a permission payload as `Tool: text` (claude-supervisor `permission-tier.py`
// `tier_for_payload`); a bare question text names no tool and classifies
// `operator tier: payload names no tool`, which makes `attention-answer` refuse
// the gate-answerer's answer (`PermissionTierRefusal`) before the store is
// written. `AskUserQuestion` classifies manager tier.
const questionCardPayloadPrefix = AskUserQuestionTool + ": "

// eventIngestInterruptClass is the interrupt class each event kind declares.
// The values match what the Python watcher sent, so a card's history stays
// continuous across the port rather than showing a class change at the cutover.
var eventIngestInterruptClass = map[string]InterruptClass{
	"permission": "approve",
	"question":   "pick",
}

// eventIngestAnswerMechanism is how the board collects the answer for a kind.
// `permission` is a verdict the board posts back; `question` is content the
// operator types, which is what the store's `message` mechanism means.
var eventIngestAnswerMechanism = map[string]AnswerMechanism{
	"permission": "permission",
	"question":   "message",
}

// EventIngestProducerKindResolver reports whether a session is a worker or a
// manager.
//
// ⚠️ It is a seam because the answer needs the manager registry, which the
// sink has no business reading: "a manager asked" and "a worker asked" are
// different populations on the board, and a sink that guessed `session` for
// every gate would file every manager gate under the wrong kind — the exact
// failure the Python's `_producer_kind_for` exists to prevent.
type EventIngestProducerKindResolver func(ctx context.Context, sessionID string) ProducerKind

// eventIngestStore is the slice of the store this sink needs.
//
// ⚠️ Close is on the concrete store but not on AttentionStore, so this is a
// narrow local interface rather than the full one. The alternative — widening
// AttentionStore for one caller — would regenerate every mock that fakes it.
type eventIngestStore interface {
	Push(ctx context.Context, request PushRequest) (*Item, error)
	ReadBoard(ctx context.Context) (Items, error)
	Close(
		ctx context.Context,
		itemID ItemID,
		answeredBy string,
		answeredClient *AnsweredClient,
	) (*Item, error)
	CloseUndeliveredQuestionEnded(
		ctx context.Context,
		itemID ItemID,
		reason CloseReason,
		expectedAnsweredAt *libtime.DateTime,
	) (*Item, error)
	CloseWithReason(ctx context.Context, itemID ItemID, reason CloseReason) (*Item, error)
	MarkSessionEnded(ctx context.Context, itemID ItemID, at *libtime.DateTime) (*Item, error)
}

// StoreEventSink writes the ingest's records into the attention store.
//
// It is the mapping half of the port: the ingest job owns the tailing rules,
// this owns the schema. Both are tested separately because the tailing rules
// must not change and the schema mapping changes most often.
type StoreEventSink struct {
	store           eventIngestStore
	resolveKind     EventIngestProducerKindResolver
	ledger          eventIngestSessionLedger
	stateDir        string
	prober          eventIngestGateProber
	sessionRecords  eventIngestSessionRecordReader
	recordProjector SessionRecordProjector
	clock           libtime.CurrentDateTimeGetter
	// transcripts resolves a session's transcript by id so a permission card
	// whose hook line carries no tool_use_id can learn its exact id.
	transcripts eventIngestTranscriptLocator
	// toolUseIDs is the test seam replacing the transcript lookup.
	toolUseIDs eventIngestToolUseIDResolver
	// permissionDecisions reports whether the wrapper's permissions log already
	// records a decision for a permission prompt whose park is gone.
	permissionDecisions EventIngestPermissionDecider
	// itemHistory remembers, per session+item id, whether an earlier record was
	// seen and the latest close timestamp. A repeat identical ask's decision row
	// must be newer than the previous prompt's close, or it is a stale row from
	// that earlier ask (the hook writes the same item id for an identical
	// command, so identity alone cannot tell the two asks apart).
	itemHistoryMu sync.Mutex
	itemHistory   map[string]permissionItemHistory
	// questionIDs remembers every question id a card of a session was created
	// carrying, so an ambiguous transcript lookup cannot stamp the same id onto
	// a second card of that session.
	questionIDsMu sync.Mutex
	questionIDs   map[string]bool
}

// permissionItemHistory is what the sink remembers about one event item id.
type permissionItemHistory struct {
	// records counts the open/close records observed for the item. One record is
	// the ask being processed now; more means an earlier ask existed.
	records int
	// closeTS is the latest close timestamp observed (epoch seconds), 0 when no
	// close was seen.
	closeTS float64
	// lastTS is the latest record timestamp observed, used to prune old entries.
	lastTS float64
}

// eventIngestSessionRecordReader is the slice of the session-record store the
// sink reads to stamp a tab question card's `question_id` at creation.
//
// ⚠️ It reads the session record, the question-id authority for a tab session
// (the hook line carries no `tool_use_id` and there is no wrapper park to
// probe). A nil reader leaves the previous behaviour: a tab card is created
// with an empty id and the reconciler closes it as `question_closed`.
type eventIngestSessionRecordReader interface {
	Get(ctx context.Context, sessionID string) (SessionRecord, bool, error)
}

// eventIngestGateProber resolves the wrapper's pending request id for a session,
// so a permission card carries the gate it is about from the moment it is
// created.
//
// ⚠️ The hook event line has no request id — the id is minted inside the
// wrapper's child-facing permission tool, which the hook cannot see. Reading it
// at creation is the only binding available without changing the producer, and
// binding at DELIVERY time is the defect this field removes (gap row R19).
type eventIngestGateProber interface {
	Probe(ctx context.Context, sessionID string) (WrapperProbeState, *WrapperSession)
}

// eventIngestSessionLedger is the slice of the session ledger this sink reads
// to decide whether a question card can be answered by keystroke.
//
// ⚠️ It reads the ledger, NOT the event payload. The payload's `pane` comes
// from WEZTERM_PANE, which a headless worker inherits from its spawner; the
// ledger's `pane_id` is written for the session itself and is empty for a
// headless one.
type eventIngestSessionLedger interface {
	Get(ctx context.Context, sessionID string) (SessionLedgerEntry, bool, error)
}

// StoreEventSinkOption configures an optional collaborator on the sink.
//
// It exists so NewStoreEventSink can grow collaborators without a positional
// parameter that every call site has to be edited to pass nil through.
type StoreEventSinkOption interface {
	applyStoreEventSinkOption(*StoreEventSink)
}

// WithEventIngestSessionLedger attaches the ledger the sink reads before it
// publishes a question card, and the state directory its suppression record is
// written to. A nil ledger leaves every card published.
func WithEventIngestSessionLedger(
	ledger SessionLedgerStore,
	stateDir string,
) StoreEventSinkOption {
	return eventIngestLedgerOption{ledger: ledger, stateDir: stateDir}
}

type eventIngestLedgerOption struct {
	ledger   SessionLedgerStore
	stateDir string
}

func (o eventIngestLedgerOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.ledger == nil && o.ledger != nil {
		sink.ledger = o.ledger
		sink.stateDir = o.stateDir
	}
}

// NewStoreEventSink creates the sink over the store.
//
// A nil resolver files every gate as a session, which is the correct default
// for a deployment with no manager registry: it under-claims rather than
// guessing a kind the session may not have.
func NewStoreEventSink(
	store eventIngestStore,
	resolveKind EventIngestProducerKindResolver,
	options ...StoreEventSinkOption,
) EventIngestSink {
	if resolveKind == nil {
		resolveKind = func(context.Context, string) ProducerKind {
			return SessionProducerKind
		}
	}
	sink := &StoreEventSink{
		store:       store,
		resolveKind: resolveKind,
		clock:       libtime.NewCurrentDateTime(),
	}
	for _, option := range options {
		if option != nil {
			option.applyStoreEventSinkOption(sink)
		}
	}
	return sink
}

// WithEventIngestClock overrides the clock the creation-time bind reads for its
// retry deadlines, so a spec can drive the retry window instead of sleeping
// through it.
func WithEventIngestClock(clock libtime.CurrentDateTimeGetter) StoreEventSinkOption {
	return eventIngestClockOption{clock: clock}
}

type eventIngestClockOption struct {
	clock libtime.CurrentDateTimeGetter
}

func (o eventIngestClockOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if o.clock != nil {
		sink.clock = o.clock
	}
}

// WithEventIngestGateProber attaches the wrapper probe that binds a permission
// card to the request it is about at creation. A nil prober leaves the card with
// no gate id — the delivery arm then fails closed rather than landing the answer
// on whatever the session has parked by the time it delivers.
func WithEventIngestGateProber(prober eventIngestGateProber) StoreEventSinkOption {
	return eventIngestProberOption{prober: prober}
}

type eventIngestProberOption struct {
	prober eventIngestGateProber
}

func (o eventIngestProberOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.prober == nil && o.prober != nil {
		sink.prober = o.prober
	}
}

// WithEventIngestSessionRecordReader attaches the session-record store the
// sink reads to stamp a tab question card's `question_id` at creation. A nil
// reader leaves tab cards as before (empty id).
func WithEventIngestSessionRecordReader(
	reader eventIngestSessionRecordReader,
) StoreEventSinkOption {
	return eventIngestSessionRecordOption{reader: reader}
}

type eventIngestSessionRecordOption struct {
	reader eventIngestSessionRecordReader
}

// WithEventIngestSessionRecordProjector attaches the projector that says
// whether a session record is still live. A nil projector leaves a
// `SupersededByNewItem` close applied as before: the record is not consulted.
func WithEventIngestSessionRecordProjector(
	projector SessionRecordProjector,
) StoreEventSinkOption {
	return eventIngestSessionRecordProjectorOption{projector: projector}
}

type eventIngestSessionRecordProjectorOption struct {
	projector SessionRecordProjector
}

func (o eventIngestSessionRecordProjectorOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.recordProjector == nil && o.projector != nil {
		sink.recordProjector = o.projector
	}
}

// WithEventIngestTranscriptLocator attaches the transcript locator the sink
// reads to resolve a permission card's exact tool_use_id when the hook event
// carries none.
func WithEventIngestTranscriptLocator(
	locator eventIngestTranscriptLocator,
) StoreEventSinkOption {
	return eventIngestTranscriptOption{locator: locator}
}

type eventIngestTranscriptOption struct {
	locator eventIngestTranscriptLocator
}

func (o eventIngestTranscriptOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.transcripts == nil && o.locator != nil {
		sink.transcripts = o.locator
	}
}

// WithEventIngestToolUseIDResolver replaces the transcript lookup with a
// scripted resolver; tests only.
func WithEventIngestToolUseIDResolver(resolver eventIngestToolUseIDResolver) StoreEventSinkOption {
	return eventIngestToolUseIDOption{resolver: resolver}
}

type eventIngestToolUseIDOption struct {
	resolver eventIngestToolUseIDResolver
}

func (o eventIngestToolUseIDOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if o.resolver != nil {
		sink.toolUseIDs = o.resolver
	}
}

// WithEventIngestPermissionDecider attaches the reader that reports whether the
// wrapper's permissions log already records a decision for a permission prompt.
// A nil decider leaves every permission card published, the pre-change
// behaviour.
func WithEventIngestPermissionDecider(
	decider EventIngestPermissionDecider,
) StoreEventSinkOption {
	return eventIngestPermissionDeciderOption{decider: decider}
}

type eventIngestPermissionDeciderOption struct {
	decider EventIngestPermissionDecider
}

func (o eventIngestPermissionDeciderOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.permissionDecisions == nil && o.decider != nil {
		sink.permissionDecisions = o.decider
	}
}

func (o eventIngestSessionRecordOption) applyStoreEventSinkOption(sink *StoreEventSink) {
	if sink.sessionRecords == nil && o.reader != nil {
		sink.sessionRecords = o.reader
	}
}

// NewEventIngestSink builds the sink the ingest job and the hold-release arm
// share, with the session ledger and the wrapper gate probe attached.
//
// ⚠️ The ledger is what keeps a question card from being published for a
// session that has no pane: the card is answered by a keystroke in the asking
// session's pane, so such a session has no channel the card offers. A missing
// ledger row keeps the card — an unprovable pane is kept rather than stripped.
//
// ⚠️ The prober is what gives a permission card its gate request id at
// creation. A nil prober is legal (a host with no wrapper) and leaves permission
// cards unbound, which the delivery arm treats as undeliverable rather than
// guessing.
func NewEventIngestSink(
	store AttentionStore,
	ledger SessionLedgerStore,
	stateDir string,
	resolveKind EventIngestProducerKindResolver,
	options ...StoreEventSinkOption,
) EventIngestSink {
	return NewStoreEventSink(
		store,
		resolveKind,
		append(
			[]StoreEventSinkOption{WithEventIngestSessionLedger(ledger, stateDir)},
			options...,
		)...,
	)
}

// Open forwards one open record as a push.
//
// ⚠️ A `question` card whose producer has no pane is not published — unless the
// wrapper holds a question park that MATCHES this record. Such a card is
// answered by a keystroke in the asking session's pane (`MenuQuestionsOf`), so a
// session with no pane has no channel the card offers — while the store's answer
// path refuses the same card as a hook menu. Publishing it leaves the operator a
// live decision that was already settled by another channel. A matching
// wrapper-held park is the exception: the wrapper owns the child's stdin and
// releases the park on a `deny` carrying the chosen label, so the card is
// published as a permission card the wrapper's answer route delivers. A record
// that does NOT match the held park is suppressed rather than published as an
// unbound card, which would invite an answer the delivery-time rebind could
// attach to the wrong park.
func (s *StoreEventSink) Open(ctx context.Context, record EventIngestRecord) error {
	s.noteItemRecord(record, false)
	answerMechanism := eventIngestAnswerMechanism[record.Kind]
	if s.paneLessQuestion(ctx, record) {
		park := s.wrapperQuestionPark(ctx, record)
		if park == nil || !questionParkMatches(record, park) {
			s.recordPaneLessSuppression(record)
			return nil
		}
		answerMechanism = PermissionAnswerMechanism
	}
	request, decided := s.pushRequest(ctx, record, answerMechanism)
	if decided {
		// The wrapper's permissions log already records a decision for this
		// prompt (the policy or a manager answered it before the card existed), or
		// every matching transcript block already carries its tool_result (the
		// call ran, so the prompt is over). Publishing a card would wake someone
		// for a decision that is over, so the event is consumed without one.
		action := "ingest_skip_decided"
		if request.settledByTranscript {
			action = "ingest_skip_settled"
		}
		glog.V(2).Infof(
			"job=attention-watcher action=%s item=%s kind=%s",
			action,
			record.ItemID,
			record.Kind,
		)
		return nil
	}
	if _, err := s.store.Push(ctx, request); err != nil {
		return errors.Wrapf(ctx, err, "push %s failed", record.ItemID)
	}
	s.rememberQuestionID(record.SessionID, request.QuestionID)
	glog.V(2).Infof(
		"job=attention-watcher action=ingest item=%s kind=%s",
		record.ItemID,
		record.Kind,
	)
	return nil
}

// rememberQuestionID records that a card of the session was created carrying the
// question id, so a later ambiguous transcript lookup cannot stamp the same id
// onto another card of the session.
func (s *StoreEventSink) rememberQuestionID(sessionID, questionID string) {
	if sessionID == "" || questionID == "" {
		return
	}
	s.questionIDsMu.Lock()
	defer s.questionIDsMu.Unlock()
	if s.questionIDs == nil {
		s.questionIDs = make(map[string]bool)
	}
	s.questionIDs[sessionID+"\x00"+questionID] = true
}

// questionIDAlreadyCarried reports whether another card of the session already
// carries the question id — in this sink's memory or on the board. A board read
// error fails closed: an unproven id is left off the card.
func (s *StoreEventSink) questionIDAlreadyCarried(
	ctx context.Context,
	sessionID string,
	questionID string,
) bool {
	s.questionIDsMu.Lock()
	carried := s.questionIDs[sessionID+"\x00"+questionID]
	s.questionIDsMu.Unlock()
	if carried {
		return true
	}
	if s.store == nil {
		return true
	}
	items, err := s.store.ReadBoard(ctx)
	if err != nil {
		return true
	}
	for _, item := range items {
		if item.ProducerID == ProducerID(sessionID) && item.QuestionID == questionID {
			return true
		}
	}
	return false
}

// paneLessReason is the suppression record's reason for a question card whose
// producer has no pane to answer it in.
const paneLessReason = "producer has no pane"

// questionParkMatches reports whether the record is the park the wrapper holds
// — the same tool-use-id, question-text and ask-time join the creation-time
// bind applies. A record that fails it is suppressed rather than published as
// an unbound permission card.
func questionParkMatches(record EventIngestRecord, question *WrapperQuestion) bool {
	if !gateToolUseIDMatches(record.ToolUseID, question.ToolUseID) {
		return false
	}
	if !gateParkMatches(record, question) {
		return false
	}
	return record.TS != nil && gateAskTimeMatches(*record.TS, question.RequestedAt)
}

// wrapperQuestionPark returns the wrapper's pending question park for the
// record's session, or nil when there is none.
//
// ⚠️ It is the one exception to the pane-less suppression: a headless worker
// has no pane to type an answer into, but the wrapper holds its AskUserQuestion
// park and releases it with a `deny` carrying the chosen label — the same
// delivery arm a permission gate takes. A producer the wrapper does not hold
// (no record, no pending question, or a permission park) has no such channel
// and keeps the suppression.
func (s *StoreEventSink) wrapperQuestionPark(
	ctx context.Context,
	record EventIngestRecord,
) *WrapperQuestion {
	if s.prober == nil || record.Kind != "question" || record.SessionID == "" {
		return nil
	}
	state, session := s.prober.Probe(ctx, record.SessionID)
	if state != WrapperProbeOK || session == nil || session.Question == nil {
		return nil
	}
	if !isQuestionPark(session.Question) {
		return nil
	}
	return session.Question
}

// isQuestionPark reports whether the wrapper's park is an AskUserQuestion
// park.
//
// ⚠️ The tool name is checked beside the kind because a park that carries no
// kind still names the tool it is about, and a question park's detail is the
// question text — which the permission-shaped tool-name guard rejects for any
// colon-bearing text (`AskUserQuestion: ` is never its prefix). A park whose
// kind is `permission` keeps its permission handling even if its tool name is
// AskUserQuestion, so the kind is read first.
func isQuestionPark(question *WrapperQuestion) bool {
	if question.Kind != "" {
		return question.Kind == "question"
	}
	return question.ToolName == AskUserQuestionTool
}

// paneLessQuestion reports whether the record is a question card whose producer
// has no pane.
//
// ⚠️ It answers true only on POSITIVE evidence — a ledger row that exists and
// carries an empty `pane_id`. A missing row, an unreadable ledger or a nil
// reader keeps the card, matching the owned-pane rule: an unprovable pane is
// kept rather than stripped.
func (s *StoreEventSink) paneLessQuestion(
	ctx context.Context,
	record EventIngestRecord,
) bool {
	if record.Kind != "question" || s.ledger == nil || record.SessionID == "" {
		return false
	}
	entry, found, err := s.ledger.Get(ctx, record.SessionID)
	if err != nil || !found {
		return false
	}
	return entry.PaneID == ""
}

// recordPaneLessSuppression appends the suppression to the state directory's
// `suppressed.jsonl` — the same file the Stop branch writes — so the
// unforwarded-closer diagnostic can see a deliberate non-publication.
//
// Best effort: the card is already not published, so a failed record must not
// fail the ingest and re-queue the batch.
func (s *StoreEventSink) recordPaneLessSuppression(record EventIngestRecord) {
	if s.stateDir == "" {
		glog.V(2).Infof(
			"job=attention-watcher action=suppress item=%s reason=%s (no state dir)",
			record.ItemID,
			paneLessReason,
		)
		return
	}
	line, err := json.Marshal(map[string]any{
		"session_id": record.SessionID,
		"closer":     record.Detail,
		"reason":     paneLessReason,
		"ts":         float64(libtime.NewCurrentDateTime().Now().Time().Unix()),
	})
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=suppress item=%s marshal failed: %v",
			record.ItemID,
			err,
		)
		return
	}
	file, err := os.OpenFile(
		filepath.Join(s.stateDir, "suppressed.jsonl"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY,
		0o600,
	)
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=suppress item=%s open failed: %v",
			record.ItemID,
			err,
		)
		return
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=suppress item=%s write failed: %v",
			record.ItemID,
			err,
		)
		return
	}
	glog.V(2).Infof(
		"job=attention-watcher action=suppress item=%s kind=%s reason=%s",
		record.ItemID,
		record.Kind,
		paneLessReason,
	)
}

// Close closes the open item the record's dedup key names.
//
// ⚠️ The store id is resolved by reading the board and matching on the dedup
// key, not by a book this sink keeps. The Python watcher needed a book because
// it held local state; the store is the book, and a second copy of it is a
// second answer to "which item is this event" — the divergence a book makes
// possible. A close with no matching open item is a no-op: the item may already
// have been closed by its producer, and that is not an error.
func (s *StoreEventSink) Close(ctx context.Context, record EventIngestRecord) error {
	s.noteItemRecord(record, true)
	items, err := s.store.ReadBoard(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "read board failed")
	}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if item.DedupKey.String() != record.ItemID {
			continue
		}
		return s.closeMatchedItem(ctx, record, item)
	}
	glog.V(3).Infof(
		"job=attention-watcher action=close_skip item=%s (no open item)",
		record.ItemID,
	)
	return nil
}

// supersededByNewItemClosedBy is the hook's close cause for an item the open
// slot replaced. Unlike the envelope close it carries no `forward: false`, so
// the ingest forwards it — and the session record decides whether it ends a
// question.
const supersededByNewItemClosedBy = "SupersededByNewItem"

// closeMatchedItem closes the open item a close record names.
func (s *StoreEventSink) closeMatchedItem(
	ctx context.Context,
	record EventIngestRecord,
	item Item,
) error {
	// ⚠️ A `SupersededByNewItem` close is the hook slot moving on, not the
	// question ending: a machine message that starts a new turn writes exactly
	// this close while the record writer keeps the question open (measured
	// 2026-12-24 on a live card). The session record is the question-id
	// authority, so while a live record still names this card's question open
	// the close is skipped — the same rule the reconciler applies. Every
	// legitimate ending leaves the record not naming the question open, so it
	// closes here as before.
	if s.recordKeepsQuestionOpen(ctx, record, item) {
		glog.V(2).Infof(
			"job=attention-watcher action=close_skip_record_open item=%s question=%s (record still names the question open)",
			item.ItemID,
			item.QuestionID,
		)
		return nil
	}
	// ⚠️ A HELD card — open with answered_at set — is an answer the delivery
	// arm has not carried yet. A close event whose `closed_by` is SessionEnd is
	// the SESSION ending, not the question being answered: the session can be
	// started again and its SessionStart drain takes the open answer once, so
	// the card stays open and the wait for the session's return starts here
	// (measured 2026-12-23 on a card: a restart destroyed an answer the
	// operator had already given). Every other close source — the menu gone, the
	// question answered in the session, the gate cleared — still closes it.
	if heldCard(item) && record.SessionEndedClose() {
		at := s.sessionEndedAt(record)
		if _, err := s.store.MarkSessionEnded(ctx, item.ItemID, at); err != nil {
			return errors.Wrapf(
				ctx, err, "mark session ended for held card %s failed", item.ItemID,
			)
		}
		glog.V(2).Infof(
			"job=attention-watcher action=keep_held_answer item=%s reason=session_ended",
			item.ItemID,
		)
		return nil
	}
	// ⚠️ A HELD card the Stop-hook pointer route owns stays OPEN for the hook:
	// the turn that ended the question is exactly when the hook runs. The
	// question reconciler keeps a pointer-ready held card open too
	// (heldCardCloseAction) and bounds the wait with the 2 h pointer fallback;
	// this close path is the second closer and used to close the card on the
	// hook's close record, racing the pointer the hook had already claimed
	// (measured 2026-12-25 on item 0373809b: the hook pointed and claimed at
	// 09:36:26, this close landed 09:36:34 and the session's poll at 09:36:34.87
	// still read the answer — the card was recorded lost and a false notice
	// raised). Leaving it open hands the card to the reconciler, which closes a
	// moved-on card with MovedOnCloseReason, settles a read answer as delivered
	// from the transcript, and closes an unclaimed one after the 2 h fallback.
	if heldCard(item) && s.pointerCardKeepsOpen(ctx, record, item) {
		glog.V(2).Infof(
			"job=attention-watcher action=keep_pointer_ready item=%s", item.ItemID,
		)
		return nil
	}
	// ⚠️ A HELD card — open with answered_at set — is an answer the delivery
	// arm has not carried yet. This close event says the question's gate
	// CLEARED: the question is over, so there is no menu left to type the
	// answer into and the hold can only retry to the bound and reopen a card
	// nobody can answer. Close it as undelivered with the answer preserved
	// instead of skipping it (measured 2026-12-16 on item 7fb12c2e…).
	if heldCard(item) {
		if _, err := s.store.CloseUndeliveredQuestionEnded(
			ctx, item.ItemID, QuestionClosedCloseReason, item.AnsweredAt,
		); err != nil {
			return errors.Wrapf(
				ctx, err, "close undelivered question-ended %s failed", item.ItemID,
			)
		}
		glog.V(2).Infof(
			"job=attention-watcher action=close_question_ended item=%s",
			item.ItemID,
		)
		return nil
	}
	// ⚠️ A HELD permission card whose prompt ended before its park registered
	// closes with a reason — never silently, and never left for a prune to
	// drop without one.
	if item.GateWaiting() {
		if _, err := s.store.CloseWithReason(
			ctx, item.ItemID, GateEndedCloseReason,
		); err != nil {
			return errors.Wrapf(ctx, err, "close gate-ended %s failed", item.ItemID)
		}
		glog.V(2).Infof(
			"job=attention-watcher action=close_gate_ended item=%s",
			item.ItemID,
		)
		return nil
	}
	if _, err := s.store.Close(ctx, item.ItemID, "", nil); err != nil {
		// A manager-tier gate the store refuses to close before dispatch is a
		// deliberate no-op, not a store fault: the card stays open for its
		// manager. Keep it out of the job's error log, as the held-card skip
		// above does.
		if errors.Is(err, ErrManagerTierCloseBeforeDispatch) {
			glog.V(3).Infof(
				"job=attention-watcher action=close_skip_manager_tier item=%s (held for manager, undispatched)",
				item.ItemID,
			)
			return nil
		}
		return errors.Wrapf(ctx, err, "close %s failed", item.ItemID)
	}
	glog.V(2).Infof(
		"job=attention-watcher action=close item=%s",
		item.ItemID,
	)
	return nil
}

// recordKeepsQuestionOpen reports whether a `SupersededByNewItem` close must be
// left to the session record: the record is live and still names this card's
// question as its open question.
//
// ⚠️ Only a `SupersededByNewItem` close is checked. An envelope close already
// carries `forward: false` and never reaches the sink; a tool-event close or
// `SessionEnd` is the hook's own statement that the gate cleared, not the slot
// moving on. A stale record is a snapshot, not a statement about now, so it
// never keeps a card open; a read error leaves today's close applied rather
// than inventing a keep.
//
// ⚠️ The match is against the card's own ids, never the close record's `ts`.
// The card carries its question id from creation: a closer's is
// `<session>:closer:<turn-key>` derived from the OPEN line's `ts` (see
// `bindGateRequestIDFromWrapper`), a hook card's is the open line's item id
// (its dedup key). The close line's `ts` is the close's own time and never
// names the question — comparing it can never match a closer id.
func (s *StoreEventSink) recordKeepsQuestionOpen(
	ctx context.Context,
	record EventIngestRecord,
	item Item,
) bool {
	if record.ClosedBy != supersededByNewItemClosedBy ||
		s.sessionRecords == nil || s.recordProjector == nil {
		return false
	}
	rec, found, err := s.sessionRecords.Get(ctx, record.SessionID)
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=record_close_check item=%s session=%s get failed: %v",
			item.ItemID,
			record.SessionID,
			err,
		)
		return false
	}
	if !found {
		return false
	}
	read := s.recordProjector.Project(rec)
	if !read.Live || read.Question == nil || !read.Question.IsOpen() ||
		read.Question.ID == "" {
		return false
	}
	if item.QuestionID != "" && read.Question.ID == item.QuestionID {
		return true
	}
	return read.Question.ID == string(item.DedupKey)
}

// pointerCardKeepsOpen reports whether a held card is one the Stop-hook pointer
// route owns, so this question-ended close must leave it open.
//
// A live answer claim is enough on its own: the hook claims the answer
// generation before it prints the pointer, so the session may be polling it
// right now. A pointer-ready card without a claim needs a live session record,
// because the reconciler — which owns the card once this close is skipped: it
// closes a moved-on card with MovedOnCloseReason, settles a read answer from
// the transcript, and closes an unclaimed one after the 2 h pointer fallback —
// only acts on a live record, and the hook only points when the record is
// readable. Without a live record the close applies as before.
func (s *StoreEventSink) pointerCardKeepsOpen(
	ctx context.Context,
	record EventIngestRecord,
	item Item,
) bool {
	if claimer, ok := s.store.(answerClaimReader); ok && s.clock != nil {
		claim, err := claimer.AnswerClaimFor(ctx, item.ItemID)
		if err == nil && claim != nil && claim.AnswerID == item.AnswerID &&
			claim.Live(s.clock.Now()) {
			return true
		}
	}
	if !PointerReady(item) {
		return false
	}
	return s.liveSessionRecord(ctx, record.SessionID)
}

// liveSessionRecord reports whether a live session record exists for the
// session — the precondition both the Stop-hook pointer (its sessionType read
// fails open on an unreadable record) and the reconciler's held-card branch
// need before they can act on a pointer-ready card.
func (s *StoreEventSink) liveSessionRecord(ctx context.Context, sessionID string) bool {
	if s.sessionRecords == nil || s.recordProjector == nil {
		return false
	}
	rec, found, err := s.sessionRecords.Get(ctx, sessionID)
	if err != nil || !found {
		return false
	}
	return s.recordProjector.Project(rec).Live
}

// SessionEndedClose reports whether the record is a close written because the
// asking session ended — the close line attnlog writes with
// `closed_by: SessionEnd`. The older `event` field is accepted as a fallback so
// a record that names the event there reads the same way.
func (r EventIngestRecord) SessionEndedClose() bool {
	if r.ClosedBy != "" {
		return r.ClosedBy == "SessionEnd"
	}
	return r.Event == "SessionEnd"
}

// sessionEndedAtSkew is how far ahead of the sink's clock a close record's `ts`
// may sit before it is rejected as bogus (a clock-skewed writer is within
// seconds; an hour is generous and still keeps a far-future timestamp from
// stretching the 24-hour wait).
const sessionEndedAtSkew = time.Hour

// sessionEndedAt is the instant the session ended: the close record's own `ts`
// when it carries a usable one, else the sink's clock. It is the start of the
// wait for the session to come back, so it is the record's time rather than the
// time the ingest happened to read it. A zero, negative or far-future `ts` is
// not usable — the wait falls back to the clock rather than a bogus instant.
func (s *StoreEventSink) sessionEndedAt(record EventIngestRecord) *libtime.DateTime {
	now := s.clock.Now()
	if record.TS != nil {
		// ⚠️ Validate the float BEFORE converting: a value in (0,1) truncates
		// to epoch 0, a huge value overflows int64, and NaN compares false.
		// Accept only a finite value in [1, now + skew] seconds.
		ts := *record.TS
		limit := float64(now.Time().Add(sessionEndedAtSkew).Unix())
		if !math.IsNaN(ts) && ts >= 1 && ts <= limit {
			ended := libtime.DateTime(time.Unix(int64(ts), 0))
			return &ended
		}
		glog.Warningf(
			"job=attention-watcher action=session_ended_ts_rejected ts=%v using=clock",
			ts,
		)
	}
	return &now
}

// pushRequest maps one record onto the store's schema.
//
// decided is true when the wrapper's permissions log already records a decision
// for this permission prompt: the caller consumes the event without publishing
// a card.
func (s *StoreEventSink) pushRequest(
	ctx context.Context,
	record EventIngestRecord,
	answerMechanism AnswerMechanism,
) (PushRequest, bool) {
	// ⚠️ The manager kind applies to CLOSER questions only. A permission gate is
	// tiered by the permission-tier classifier, and relabelling a manager's
	// permission card `manager` would change the board's manager-kind view for a
	// class this change does not own. A permission record stays `session`, which
	// is exactly what it was before.
	producerKind := SessionProducerKind
	if record.Kind == "question" {
		producerKind = s.resolveKind(ctx, record.SessionID)
	}
	payloadDetail := record.Detail
	if record.Kind == "question" && answerMechanism == PermissionAnswerMechanism {
		// The permission-tier classifier reads a permission payload as `Tool: text`
		// and fails closed to operator tier on a bare question text, so the card
		// carries the AskUserQuestion tool prefix the answer path classifies as
		// manager tier.
		payloadDetail = questionCardPayloadPrefix + payloadDetail
	}
	request := PushRequest{
		ProducerID:      ProducerID(record.SessionID),
		ProducerKind:    producerKind,
		ProvenanceClass: "hook",
		// The store's own liveness model, not the Python's heartbeat file: the
		// Go store probes the session registry, so `session:<id>` is the ref it
		// can actually resolve.
		LivenessRef:     LivenessRef("session:" + record.SessionID),
		DedupKey:        DedupKey(record.ItemID),
		InterruptClass:  eventIngestInterruptClass[record.Kind],
		Payload:         Payload(truncateRunes(payloadDetail, eventIngestPayloadLimit)),
		AnswerMechanism: answerMechanism,
	}
	// ⚠️ The stored payload is cut at eventIngestPayloadLimit, but the
	// permission-tier classifier must rate the full text the producer wrote.
	// Carry the uncut detail in-process only when the record is a permission card,
	// the store would cut it, and the producer's own detail is not already cut at
	// attnlog.DetailLimit. A detail at or past that limit, an empty detail, or a
	// short payload leaves the field empty so the store keeps today's capped call
	// and fails closed to the operator.
	if record.Kind == "permission" &&
		record.Detail != "" &&
		len([]rune(record.Detail)) > eventIngestPayloadLimit &&
		len([]rune(record.Detail)) < attnlog.DetailLimit {
		request.fullPayload = Payload(record.Detail)
	}
	if record.TS != nil {
		// The gate's own ask time, forwarded from the hook. Omitted when the
		// line carries no usable ts — defaulting it to the store's created_at
		// would report a zero forward lag and hide the very gap it measures.
		askedAt := libtime.DateTime(time.Unix(int64(*record.TS), 0))
		request.AskedAt = &askedAt
	}
	// ⚠️ A permission card's lifetime is bound to its park's, so the store removes
	// the card when the park it belongs to is gone. Without this the card carried
	// the store's 24 h default and outlived its park by ~23 h: an operator who
	// answered it after the park's timeout had their answer silently discarded
	// (`claude-wrapper:board:park-gone`) — a card that invites an answer it cannot
	// apply. The deadline is the ask time plus `windows.Default.HeadlessPark()`,
	// the SAME value the wrapper uses for its permission timeout
	// (`claude-supervisor/pkg/supervisor.go` `DefaultPermissionTimeout`), so the
	// two cannot drift. The ask time is the hook's own `ts`; the wrapper registers
	// the park milliseconds later, so the card expires at or just before the park
	// deadline — the safe direction. A `question` record is left untouched: its
	// park is the child tool's own hold, not the wrapper timeout.
	if record.Kind == "permission" && request.AskedAt != nil {
		deadline := request.AskedAt.Add(libtime.Duration(windows.Default.HeadlessPark()))
		request.ExpiresAt = &deadline
	}
	s.applyCarriedFields(record, &request)
	// ⚠️ A question card published as `permission` is always an AskUserQuestion
	// park the wrapper holds, so its tool name is stamped here even when the
	// hook line carried no `tool_name` (a Notification-derived question record
	// carries none). The delivery arm and the routing exemption both key on it.
	if record.Kind == "question" && answerMechanism == PermissionAnswerMechanism {
		request.AskTool = AskUserQuestionTool
	}
	decided := s.bindGateRequestID(ctx, record, &request)
	if !decided && s.gateSettledByTranscript(ctx, record, &request) {
		request.settledByTranscript = true
		decided = true
	}
	// ⚠️ A headless permission card whose park did not match at creation is
	// HELD: its prompt is queued behind another permission prompt of the same
	// session, so no answer can be bound to it until its own park registers.
	// The board offers no decision and the answer endpoint refuses one.
	if request.AnswerMechanism == PermissionAnswerMechanism &&
		request.RequestID == "" && request.WorkerMode == HeadlessWorkerMode {
		request.GateHeld = true
	}
	return request, decided
}

// gateAskSkew is how far a park may PREDATE the event's own ask time and still
// be the ask that event describes.
//
// The two timestamps are written by different processes on the same host, so an
// exact ordering cannot be asserted. The window is small on purpose: it exists
// to reject a park registered for an EARLIER gate, which is the direction the
// wrapper's own board reader already guards (`FreshnessSkew` in
// claude-wrapper/pkg/board.go).
const gateAskSkew = 5 * time.Second

// gateAskLag is how long after its ask a park may still be registered and still
// be that ask.
//
// ⚠️ This is the half that closes the binding race. The child calls the
// wrapper's permission tool only after the harness has emitted the event, so a
// legitimate park trails its ask by milliseconds — the wrapper's own register
// retry tops out at 2 s. A park trailing by more than this belongs to a LATER
// gate, and copying its request id onto an earlier event's card is exactly the
// mis-delivery this join prevents: the card would display ask A while
// `/answer` released park B.
const gateAskLag = 30 * time.Second

// bindGateRequestID stamps the wrapper's pending-request id on a permission
// card at creation.
//
// ⚠️ Without this the card carries no gate id, and the delivery arm — which
// refuses to land an answer on an unbound card — could never release a
// headless permission prompt. The probe is best-effort by design: a wrapper
// that is unreachable, holds no record, or reports no pending question leaves
// the card unbound, and the arm fails closed on it. That is the honest
// outcome; the alternative is delivering to whatever the session has parked at
// delivery time, which is the mis-delivery this binding exists to prevent.
//
// ⚠️ The probe alone is NOT enough. A late event A consumed while gate B is
// parked would copy B's id onto A's card — the card shows A and the answer
// releases B. Two independent checks reject that: the exact `tool_use_id` when
// the producer wrote one, and the ask-time window (a park must not predate the
// ask by more than gateAskSkew nor trail it by more than gateAskLag). A card
// that fails either check is left UNBOUND, never bound to "the current park".
func (s *StoreEventSink) bindGateRequestID(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
) bool {
	// ⚠️ One deadline shared by both binds: the wrapper probe and the tab
	// record re-read run in sequence on the serial ingest pass, so separate
	// windows would hold it for up to twice gateBindRetryBound on an event whose
	// park and record are both absent.
	deadline := s.clock.Now().Time().Add(gateBindRetryBound)
	if s.bindGateRequestIDFromWrapper(ctx, record, request, deadline) {
		return true
	}
	if request.QuestionID == "" && record.ToolUseID == "" && record.Kind == "permission" &&
		s.transcriptIDAllowed(ctx, record, request) {
		// ⚠️ Only a WRAPPER-MANAGED headless permission card resolves its exact
		// id from the transcript: that is the held card whose gate has not
		// registered yet. A tab/interactive card keeps the documented session-
		// record join below; the transcript's pending block is not its question
		// id, and stamping one lets question-reconcile close the card while its
		// prompt is still live.
		id, full := s.resolveGateToolUseIDWithRetry(ctx, record)
		request.QuestionID = id
		request.proveFullPayload(record, full)
	}
	if request.QuestionID == "" {
		s.bindQuestionIDFromRecord(ctx, record, request, deadline)
	}
	return false
}

// gateSettledByTranscript reports whether the prompt a gate event describes is
// already over: every transcript block matching the event at the ask already
// carries its tool_result, so the tool call ran (or was refused) and no
// matching ask is still open. The card is then not created.
//
// ⚠️ Positive proof only, and an open question always keeps its card:
//   - the transcript must be readable and at least one matching block must sit at
//     the ask (within gateAskSkew either side); any fitting block without its
//     tool_result keeps the card;
//   - a park the wrapper probe saw keeps the card;
//   - a permission event also keeps its card while the session record names an
//     open question, or the record is unreadable.
//
// ⚠️ A `question` event does NOT read the session-record guard: a tab record's
// question is derived from the hook event log, which never sees a PreToolUse
// refusal's ending (the harness emits no PostToolUse for a refused call), so
// the record still names the refused question open after the transcript
// already holds the refusal tool_result. The transcript is the authority for
// an AskUserQuestion call: a refusal, a cancel, a timeout and an answer all
// write its tool_result, and a still-open menu has none.
func (s *StoreEventSink) gateSettledByTranscript(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
) bool {
	if record.SessionID == "" || record.Detail == "" || record.TS == nil {
		return false
	}
	if request.RequestID != "" || request.parkSeen {
		return false
	}
	if record.Kind == "question" {
		return questionAskSettled(
			ctx, s.transcripts, record, func() time.Time { return s.clock.Now().Time() },
		)
	}
	if record.Kind != "permission" {
		return false
	}
	if s.sessionRecords == nil {
		return false
	}
	rec, found, err := s.sessionRecords.Get(ctx, record.SessionID)
	if err != nil {
		return false
	}
	if found && rec.Question != nil && rec.Question.IsOpen() {
		return false
	}
	return transcriptAskSettled(s.transcripts, record)
}

// transcriptIDAllowed reports whether the event's session is a headless worker
// whose permission card may resolve its tool_use_id from the transcript.
//
// ⚠️ The wrapper probe is the usual evidence (`request.WorkerMode` stamped from
// its session state), but a probe that fails leaves the mode empty — measured
// 2026-12-26 on card d9cd921b: the wrapper was unreachable at creation, the mode
// was never stamped and the headless transcript lookup never ran, leaving the
// card with no question id. The session record is the second source: a headless
// record proves the session has no pane; a tab record never qualifies. A
// declared INTERACTIVE mode is never overridden.
func (s *StoreEventSink) transcriptIDAllowed(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
) bool {
	if request.WorkerMode == HeadlessWorkerMode {
		return true
	}
	if request.WorkerMode != "" {
		return false
	}
	if s.sessionRecords == nil || record.SessionID == "" {
		return false
	}
	rec, found, err := s.sessionRecords.Get(ctx, record.SessionID)
	if err != nil || !found {
		return false
	}
	return rec.SessionType == HeadlessSessionRecordSessionType
}

// bindQuestionIDFromRecord stamps the question id a tab session's record
// carries when the hook line and the wrapper probe could not supply one.
//
// ⚠️ A tab session is not wrapper-managed (there is no park to probe) and its
// hook line carries no `tool_use_id`, so before this fallback a tab question
// card was created with an empty `question_id` (27 of the 49 mismatches in the
// 2026-12-19 SC5 reading). The session record IS the question-id authority for
// a tab (`docs/session-record.md` § The question id — the CS record writer
// reads it from the transcript), and this sink reads it at creation.
//
// ⚠️ The join is an EXACT IDENTITY, never "the record's current question" and
// never a time window. The record's question id for a tab question whose hook
// line carries no `tool_use_id` is the open line's own item id
// (`claude-supervisor` `pkg/tab_record.go` `tabQuestionIDForOpen`), which is
// this event's `ItemID`; the closed question's id is the same open line's item
// id (`tabQuestionIDForOpen`). A lagging record that still shows an earlier
// question — or has already moved on to a later one — carries a different id
// and lends nothing. A window cannot tell those apart: a question opened
// seconds either side of the ask sits inside any practical window, and
// stamping another question's id onto a card makes the reconciler retire a
// live card. A non-nil `question` object with kind `none` is not an open
// question (`IsOpen`), so the closed question still stamps.
func (s *StoreEventSink) bindQuestionIDFromRecord(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
	deadline time.Time,
) {
	if s.sessionRecords == nil || record.SessionID == "" || request.QuestionID != "" {
		return
	}
	// ⚠️ The record can LAG the hook event. A tab's record is written by its own
	// writer on a 500 ms poll (`claude-supervisor` `DefaultTabPollInterval`), so
	// at card creation the record may still show the previous question: measured
	// 2026-12-21, 6 tab `AskUserQuestion` cards were created 0.13–1.2 s after the
	// hook event while the record had not yet named the event's item id, and
	// each carried an empty `question_id` for its whole life. Re-read for the
	// shared bounded window while the record is catching up — the same
	// lag-tolerance the wrapper probe retry gives a headless park.
	for {
		bound, retry := s.tryBindQuestionIDFromRecord(ctx, record, request)
		if bound || !retry || !gateBindRetryWorthwhile(record, s.clock.Now().Time()) ||
			!s.clock.Now().Time().Before(deadline) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gateBindRetryInterval):
		}
	}
}

// tryBindQuestionIDFromRecord reads the session record once and stamps the
// question id when the record names this event's item id. retry reports whether
// a later read could still name it: a tab record that does not yet carry the id
// is lag from its writer, while a non-tab record or a read error is final.
func (s *StoreEventSink) tryBindQuestionIDFromRecord(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
) (bound bool, retry bool) {
	rec, found, err := s.sessionRecords.Get(ctx, record.SessionID)
	if err != nil {
		glog.V(2).Infof(
			"job=attention-watcher action=tab_question_record item=%s session=%s get failed: %v",
			record.ItemID,
			record.SessionID,
			err,
		)
		return false, false
	}
	if !found {
		return false, true
	}
	if rec.SessionType != TabSessionRecordSessionType {
		return false, false
	}
	if rec.Question != nil && rec.Question.IsOpen() {
		if rec.Question.ID == record.ItemID {
			request.QuestionID = rec.Question.ID
			return true, false
		}
		// A question opened AFTER the ask is the record moving on, not lag —
		// waiting cannot make it name this item. One opened before the ask may
		// still be the previous question its writer has not yet replaced.
		// ⚠️ Compare at the ask's own precision: truncating the ask's float
		// seconds to a whole second makes a question opened earlier in the same
		// second read as "after", which stops the retry before the lag clears.
		if rec.Question.OpenedAt != nil && record.TS != nil &&
			rec.Question.OpenedAt.Time().After(
				time.Unix(0, int64(*record.TS*float64(time.Second))),
			) {
			return false, false
		}
		return false, true
	}
	if rec.Closed != nil && rec.Closed.QuestionID == record.ItemID {
		request.QuestionID = rec.Closed.QuestionID
		return true, false
	}
	return false, true
}

// gateBindRetryInterval is how long the creation-time bind waits between
// wrapper probes while the park for a permission ask is not visible yet.
//
// ⚠️ The wrapper registers a park when its permission tool receives the call,
// which the harness makes AFTER it emits the PermissionRequest hook event. The
// event ingest can therefore consume the event before the park is registered:
// measured 2026-12-20 on v0.168.9, a headless permission card was created 0.36 s
// after the ask while the wrapper still held the previous park, so the bind
// missed and the card carried an empty `question_id` for its whole life (1
// mismatch in the first 2.6 h of the 24 h SC5 window). The bind is the card's
// only chance to learn the park's `tool_use_id`, so a miss is retried for a
// short bounded window before the card is created unbound.
const gateBindRetryInterval = 250 * time.Millisecond

// gateBindRetryBound bounds the re-probe wait (and the tab record re-read wait)
// measured from the START of the bind, never from the ask. The wrapper registers
// a park right after the ask, so a park that has not appeared within this window
// is not this ask's. It is a wait from now because the event ingest can consume
// a permission event 1–3 s after the ask, while the wrapper's park can trail
// the ask by far more: measured 2026-12-22 (v0.170.9, 24 h SC5 reading), 18 of
// 20 empty-`question_id` cards were headless permission cards whose ingest ran
// ~1 s after the ask and whose park became visible ~9.4 s after the ask — the
// 5 s bound expired ~3.5 s before the park appeared (e.g. card a4b93b17: ask
// 21:13:30.094Z, bind 21:13:31 → 21:13:35.97Z, park seen 21:13:39.53Z). 15 s
// covers that lag while the ask-age bound (gateAskLag, 30 s) still refuses a
// park that belongs to a later gate.
const gateBindRetryBound = 15 * time.Second

// bindGateRequestIDFromWrapper stamps the wrapper's pending-request id and the
// harness tool-use id on the request from the wrapper's own park state.
//
// decided is true when the wrapper answered and its permissions log already
// records a decision for this prompt — the prompt is over, so no card may be
// created. An unreachable wrapper, a nil prober, or a park that belongs to a
// different ask never sets it: a card is only dropped on positive evidence that
// the prompt was decided.
func (s *StoreEventSink) bindGateRequestIDFromWrapper(
	ctx context.Context,
	record EventIngestRecord,
	request *PushRequest,
	deadline time.Time,
) bool {
	// The harness's own id for the gated call is the question's stable id, and
	// it is the same value the session record carries as `question.id`
	// (`docs/session-record.md` § The question id). It is stamped for EVERY kind
	// that has one — a permission prompt and an AskUserQuestion alike — because
	// the card must carry its question from creation, not learn it at answer
	// time. A closer has no tool call: its id is `<session_id>:closer:<turn-key>`,
	// derived from the open line's own `ts` — the same turn key the session side
	// uses (`claude-supervisor` `pkg/tab_record.go` `tabCloserID`).
	if record.ToolUseID != "" {
		request.QuestionID = record.ToolUseID
	} else if isCloserRecord(record) {
		request.QuestionID = closerQuestionID(record.SessionID, *record.TS)
	}
	if request.AnswerMechanism != PermissionAnswerMechanism || s.prober == nil {
		return false
	}
	for {
		state, session := s.prober.Probe(ctx, record.SessionID)
		if state != WrapperProbeOK || session == nil {
			return false
		}
		// The wrapper's own statement about the session is a declaration, not a
		// guess: stamp it whenever the wrapper knows the session at all, so the
		// claimless-answer predicate has a value to read even for a card that
		// cannot be bound.
		s.stampWorkerMode(session, request)
		if session.Question != nil {
			request.parkSeen = true
		}
		if bindQuestionFromPark(record, request, session.Question) {
			return false
		}
		// ⚠️ Suppress ONLY when the wrapper holds NO park at all: a prompt
		// queued behind another park has not registered its own park yet, so it
		// cannot have been decided — a permissions-log row matching its command
		// is a STALE row from an earlier identical ask, not proof of this one.
		// An unreadable question field is treated the same way: we cannot tell
		// whether a park is held, so the card is kept (fail-closed). When the
		// wrapper holds no park, a decision row for this exact prompt proves the
		// policy or a manager already decided it — no park will ever appear, so
		// the card is suppressed and the retry sleep is skipped (which also
		// stops the 15 s bind wait that would delay every later card in the
		// serial ingest pass).
		if session.Question == nil && !session.QuestionUnreadable &&
			s.permissionDecided(ctx, record) {
			return true
		}
		// The park may still be registering — the wrapper's permission tool
		// registers it right after the hook event — so re-probe for a short
		// bounded window while the ask is still fresh. An old event, or one with
		// no ask time, has no park to wait for.
		if !gateBindRetryWorthwhile(record, s.clock.Now().Time()) ||
			!s.clock.Now().Time().Before(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(gateBindRetryInterval):
		}
	}
}

// permissionDecided reports whether the wrapper's permissions log already
// records a decision for this permission prompt. A nil reader answers false.
//
// ⚠️ When an earlier record for the same item id was seen (an identical command
// was asked before), a matching row must be newer than that prompt's close; if
// no close was seen, the earlier prompt may still be open and the card is kept
// (fail-closed). A first-seen ask has no earlier record to bound it.
func (s *StoreEventSink) permissionDecided(
	ctx context.Context,
	record EventIngestRecord,
) bool {
	if s.permissionDecisions == nil {
		return false
	}
	notBefore, ok := s.permissionNotBefore(record)
	if !ok {
		return false
	}
	return s.permissionDecisions.Decided(ctx, record, notBefore)
}

// permissionNotBefore returns the instant a matching decision row must not
// predate: the previous identical prompt's close. ok is false when an earlier
// record for this item id was seen but no close was (fail-closed).
func (s *StoreEventSink) permissionNotBefore(record EventIngestRecord) (time.Time, bool) {
	if record.SessionID == "" || record.ItemID == "" {
		return time.Time{}, true
	}
	key := permissionItemKey(record)
	s.itemHistoryMu.Lock()
	history, seen := s.itemHistory[key]
	s.itemHistoryMu.Unlock()
	if !seen || (history.records <= 1 && history.closeTS == 0) {
		// No earlier record for this item: this is a first ask.
		return time.Time{}, true
	}
	if history.closeTS == 0 {
		// An earlier record exists but no close was seen: the earlier prompt may
		// still be open, so a matching row cannot be proven to be this ask's.
		return time.Time{}, false
	}
	return time.Unix(0, int64(history.closeTS*float64(time.Second))), true
}

// noteItemRecord remembers an open or close record for its item id.
func (s *StoreEventSink) noteItemRecord(record EventIngestRecord, closeRecord bool) {
	if record.SessionID == "" || record.ItemID == "" {
		return
	}
	key := permissionItemKey(record)
	s.itemHistoryMu.Lock()
	defer s.itemHistoryMu.Unlock()
	if s.itemHistory == nil {
		s.itemHistory = make(map[string]permissionItemHistory)
	}
	history := s.itemHistory[key]
	history.records++
	if record.TS != nil {
		if *record.TS > history.lastTS {
			history.lastTS = *record.TS
		}
		if closeRecord && *record.TS > history.closeTS {
			history.closeTS = *record.TS
		}
	}
	s.itemHistory[key] = history
	if len(s.itemHistory) > permissionItemHistoryLimit {
		s.pruneItemHistoryLocked()
	}
}

// permissionItemHistoryLimit bounds the in-memory item history; past it, entries
// older than permissionDecisionRetention are dropped.
const permissionItemHistoryLimit = 4096

// pruneItemHistoryLocked drops entries whose latest record is older than the
// decision retention window.
func (s *StoreEventSink) pruneItemHistoryLocked() {
	cutoff := s.clock.Now().Time().Add(-permissionDecisionRetention).
		UnixNano()
	for key, history := range s.itemHistory {
		if int64(history.lastTS*float64(time.Second)) < cutoff {
			delete(s.itemHistory, key)
		}
	}
}

// permissionItemKey identifies one event item in the sink's history map.
func permissionItemKey(record EventIngestRecord) string {
	return record.SessionID + "\x00" + record.ItemID
}

// bindQuestionFromPark stamps the wrapper's request id and harness tool-use id
// when the park is this ask's, and reports whether it bound.
func bindQuestionFromPark(
	record EventIngestRecord,
	request *PushRequest,
	question *WrapperQuestion,
) bool {
	if record.TS == nil || question == nil {
		// No ask time: the park cannot be proven to be this ask, and guessing
		// is the defect. Leave it unbound; the arm fails closed.
		return false
	}
	if question.RequestID == "" || question.RequestID == request.RequestID {
		return false
	}
	if !gateToolUseIDMatches(record.ToolUseID, question.ToolUseID) {
		return false
	}
	if !gateParkMatches(record, question) {
		return false
	}
	if !gateAskTimeMatches(*record.TS, question.RequestedAt) {
		return false
	}
	request.RequestID = question.RequestID
	if full, ok := fullDetailFromInput(record, question.ToolName, question.Input); ok {
		request.proveFullPayload(record, full)
	}
	// ⚠️ The park's own `tool_use_id` is the value the record's `question.id` is
	// derived from, so it fills the question id whenever the hook line carried
	// none — the case `gateToolUseIDMatches` lets through. A hook line that DID
	// carry an id keeps it: the guard above refuses a present id that differs, so
	// by here the two either agree or only the park has one.
	if question.ToolUseID != "" {
		request.QuestionID = question.ToolUseID
	}
	return true
}

// gateBindRetryWorthwhile reports whether the ask is young enough that its
// wrapper park may still be registering.
//
// ⚠️ The age bound is the ask-time gate's own upper bound (`gateAskLag`), not
// the probe deadline. A park that trails the ask by up to gateAskLag is still
// this ask's park (`gateAskTimeMatches` accepts it), so a re-probe may wait for
// it as long as the ask is inside that window. With the probe deadline as the
// age bound, an event consumed 2–3 s after the ask had already exhausted the
// window before the first retry: measured 2026-12-21, 9 headless permission
// cards were created with an empty `question_id` and every one of them was
// created 2.1–3.2 s after its ask. A park trailing by more than gateAskLag
// belongs to a later gate and the gate refuses it anyway.
func gateBindRetryWorthwhile(record EventIngestRecord, now time.Time) bool {
	if record.TS == nil {
		return false
	}
	return now.Sub(time.Unix(int64(*record.TS), 0)) <= gateAskLag
}

// isCloserRecord reports whether the record is a Stop closer: a question item
// the Stop walker opened at the end of a turn. It carries no tool call — the
// `event` names Stop and the `ts` is the turn key.
func isCloserRecord(record EventIngestRecord) bool {
	return record.Kind == "question" &&
		record.Event == "Stop" &&
		record.TS != nil &&
		record.SessionID != ""
}

// closerQuestionID synthesises the stable id a closer's record carries:
// `<session_id>:closer:<turn-key>`, where the turn key is the open line's own
// `ts` (the hook carries no transcript entry id). It matches the session side's
// `tabCloserID` (`claude-supervisor` `pkg/tab_record.go`) byte for byte, so the
// card and the record name the same id.
func closerQuestionID(sessionID string, turnKey float64) string {
	return sessionID + ":closer:" + strconv.FormatFloat(turnKey, 'f', 6, 64)
}

// stampWorkerMode records the wrapper's own statement about the session.
//
// An unrecognised mode is left undeclared rather than stored: the field is read
// by the claimless-answer predicate, and an unknown value would be treated as a
// declaration the store does not understand.
func (s *StoreEventSink) stampWorkerMode(session *WrapperSession, request *PushRequest) {
	mode := WorkerMode(session.Mode)
	if mode == HeadlessWorkerMode || mode == InteractiveWorkerMode {
		request.WorkerMode = mode
	}
}

// gateToolUseIDMatches reports whether the event and the park name the same
// tool call.
//
// ⚠️ An ABSENT id on either side is not a mismatch: the hook line carries the
// field only when its producer forwards it, and treating absence as a failure
// would leave every card from such a hook unbound and therefore undeliverable.
// The ask-time window covers those lines. A PRESENT id that differs is a
// definite mismatch and the card is left unbound.
func gateToolUseIDMatches(recordID string, questionID string) bool {
	if recordID == "" || questionID == "" {
		return true
	}
	return recordID == questionID
}

// gateToolNameMatches reports whether the event's detail names the tool the
// park is about.
//
// The hook writes a permission detail as `"<tool>: <detail>"`; the Notification
// arm writes the harness's prompt text instead, which carries no tool prefix and
// is skipped rather than failed. A park with no tool name is likewise skipped.
func gateToolNameMatches(detail string, toolName string) bool {
	if toolName == "" {
		return true
	}
	if !strings.HasPrefix(detail, toolName+": ") {
		// A detail that names a DIFFERENT tool is a definite mismatch. One that
		// names no tool at all is the Notification shape, not a contradiction.
		return !strings.Contains(detail, ": ")
	}
	return true
}

// gateParkMatches reports whether the record describes the SAME park as the
// wrapper's pending question.
//
// ⚠️ The record kind and the park kind must AGREE: a question record's detail
// is the question text itself (the hook writes `question_text()`), not a
// `<tool>: <detail>` pair, so the permission-shaped tool-name and command
// guards do not apply to it — and a permission record must never bind to a
// question park. A question park carrying no question text fails closed unless
// a present tool-use-id proves identity.
func gateParkMatches(record EventIngestRecord, question *WrapperQuestion) bool {
	if (record.Kind == "question") != isQuestionPark(question) {
		return false
	}
	if isQuestionPark(question) {
		if len(questionParkTexts(question)) == 0 {
			return record.ToolUseID != "" && question.ToolUseID != "" &&
				record.ToolUseID == question.ToolUseID
		}
		return gateQuestionTextMatches(record.Detail, question)
	}
	return gateToolNameMatches(record.Detail, question.ToolName) &&
		(gateCommandMatches(record.Detail, question.Input) || gateFullDetailProven(record, question))
}

// gateFullDetailProven reports whether the event's id is the hash of the park's
// uncut command — the proof for a detail the hook cut, or masked differently
// than ScrubDetail does.
func gateFullDetailProven(record EventIngestRecord, question *WrapperQuestion) bool {
	_, ok := fullDetailFromInput(record, question.ToolName, question.Input)
	return ok
}

// gateQuestionTextMatches reports whether the event's detail is a question the
// park asks.
//
// ⚠️ The detail is the hook writer's redacted question text cut at
// attnlog.DetailLimit runes, while the park carries the raw question — so both
// sides are compared after the same credential masking. Two detail shapes are
// produced by the two writers and both must match: the Go writer joins ALL
// question texts with "\n" (`pkg/attnlog/gate.go` `questionDetail`), while the
// Python hook writes only the first question's text. The text is read from the
// park's `input.questions` AND its top-level `questions` array. A park carrying
// no question text fails closed.
func gateQuestionTextMatches(detail string, question *WrapperQuestion) bool {
	return gateQuestionDetailMatches(detail, question, attnlog.DetailLimit)
}

// gateQuestionDetailMatches is gateQuestionTextMatches for a detail that may
// have been cut at detailCut runes: the event detail is cut at
// attnlog.DetailLimit, while a stored card's payload is cut at
// eventIngestPayloadLimit. A detail at or beyond the cut matches on its prefix.
//
// The candidate is scrubbed then cut at DetailLimit before normalizing, so the
// cut lands where the writer's cut landed — normalizing first would let the
// cut fall inside a credential assignment and change both sides differently.
func gateQuestionDetailMatches(detail string, question *WrapperQuestion, detailCut int) bool {
	texts := questionParkTexts(question)
	if len(texts) == 0 {
		return false
	}
	candidates := make([]string, 0, len(texts)+1)
	candidates = append(candidates, texts...)
	if len(texts) > 1 {
		candidates = append(candidates, strings.Join(texts, "\n"))
	}
	normDetail := normalizeQuestionForJoin(detail)
	detailRunes := len([]rune(detail))
	for _, candidate := range candidates {
		cut := truncateRunes(attnlog.ScrubDetail(candidate), attnlog.DetailLimit)
		normText := normalizeQuestionForJoin(cut)
		if normDetail == normText {
			return true
		}
		if detailRunes >= detailCut && strings.HasPrefix(normText, normDetail) {
			return true
		}
	}
	return false
}

// questionCardDetail strips the `AskUserQuestion: ` prefix a question card
// published as a permission card carries for the permission-tier classifier and
// returns the detail cut that matches the payload it came from.
func questionCardDetail(payload string) (string, int) {
	if strings.HasPrefix(payload, questionCardPayloadPrefix) {
		return strings.TrimPrefix(payload, questionCardPayloadPrefix),
			eventIngestPayloadLimit - len([]rune(questionCardPayloadPrefix))
	}
	return payload, eventIngestPayloadLimit
}

// questionParkTexts returns every question text an AskUserQuestion park
// carries — from the tool input's `questions` array and from the park's own
// top-level `questions` array — deduplicated in order.
//
// ⚠️ The wrapper mirrors the prompts in BOTH places, so without the dedupe a
// multi-question park would yield [q1, q2, q1, q2] and the joined candidate
// would never match the writer's "q1\nq2" detail.
func questionParkTexts(question *WrapperQuestion) []string {
	texts := make([]string, 0, len(question.Questions))
	seen := make(map[string]bool, len(question.Questions))
	add := func(text string) {
		if text == "" || seen[text] {
			return
		}
		seen[text] = true
		texts = append(texts, text)
	}
	if len(question.Input) > 0 {
		var parsed struct {
			Questions []WrapperQuestionPrompt `json:"questions"`
		}
		if err := json.Unmarshal(question.Input, &parsed); err == nil {
			for _, prompt := range parsed.Questions {
				add(prompt.Question)
			}
		}
	}
	for _, prompt := range question.Questions {
		add(prompt.Question)
	}
	return texts
}

// questionSecretPattern and questionBareBearerPattern cover BOTH writers'
// credential redaction — the Go writer's `pkg/attnlog.ScrubDetail` (assignment
// form `NAME=value` for names containing TOKEN/SECRET/PASSWORD/PASSWD/APIKEY/
// API_KEY/ACCESS_KEY/PRIVATE_KEY) and the Python hook's broader `_SECRET`
// (`name: value` / `name=value` / bare bearer). Each side is masked through the
// same normalizer, so a producer-redacted value and its raw counterpart land on
// the same `<redacted>` token and compare equal. The alternation is bounded to
// credential words — a bare `auth` substring would collapse ordinary words like
// `author: Alice` and let two distinct questions normalize alike.
var (
	questionSecretPattern = regexp.MustCompile(
		`(?i)\b([A-Za-z0-9_-]*(?:authorization|cookie|api[-_]?key|apikey|token|bearer` +
			`|password|passwd|secret|private[-_]?key|access[-_]?key)` +
			`[A-Za-z0-9_-]*)\s*[:=]\s*(?:Bearer\s+|Basic\s+)?\S+`)
	questionBareBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+\S+`)
)

// normalizeQuestionForJoin masks the credential-shaped forms both writers redact
// so the writer's redacted detail and the raw question text compare equal.
func normalizeQuestionForJoin(text string) string {
	text = attnlog.ScrubDetail(text)
	text = questionSecretPattern.ReplaceAllString(text, "<redacted>")
	text = questionBareBearerPattern.ReplaceAllString(text, "<redacted>")
	return text
}

// gateCommandMatches reports whether the park is asking about the SAME command
// the event describes.
//
// ⚠️ This is the guard that makes two concurrent parks of one session safe, and
// it exists because the two cheaper guards cannot: the harness's permission
// payload carries no `tool_use_id` in the common case (the hook's own note says
// so), and the ask-time window is a heuristic with a 30 s margin — two Bash
// calls a few seconds apart both fall inside it. The wrapper's question does
// carry the call's `input`, so the command itself is an exact join: a card whose
// event names one command must never be bound to a park asking about another.
//
// An unreadable or empty input is not a mismatch: the tool-name and
// tool-use-id guards have already run, and refusing here would leave every
// non-Bash gate unbound and therefore undeliverable.
//
// The comparison is exact, never a prefix. Two long commands in one session
// routinely share a leading `set +e\necho "=== …"` stanza, so a prefix test
// would accept exactly the pair this guard exists to separate — the shape every
// reported instance had. A detail the record truncated therefore cannot prove
// identity and the card is left UNBOUND: undeliverable is the fail-closed
// direction this whole binding already takes, while a prefix match is the defect.
//
// ⚠️ Both sides must be scrubbed the same way. The event's detail is scrubbed
// before it is stored; the wrapper's park carries the command RAW. Comparing a
// scrubbed detail against a raw command makes every credential-bearing command
// look like a different command, which leaves its card unbound and undeliverable.
func gateCommandMatches(detail string, input json.RawMessage) bool {
	if len(input) == 0 {
		return true
	}
	subjects := toolInputSubjects(input)
	if len(subjects) == 0 {
		return true
	}
	// The event's detail is `<tool>: <detail>`; the park's input carries the
	// detail alone.
	_, detailBody, found := strings.Cut(detail, ": ")
	if !found {
		return true
	}
	if len([]rune(detail)) >= attnlog.DetailLimit {
		// The detail was cut, so equality with it proves nothing: a park whose
		// whole command equals the cut text is a different call.
		return false
	}
	for _, subject := range subjects {
		if detailBody == attnlog.ScrubDetail(subject) {
			return true
		}
	}
	return false
}

// gateAskTimeMatches reports whether the park was registered around the event's
// own ask time.
//
// ⚠️ The upper bound is the load-bearing one. A park registered long AFTER the
// ask belongs to a later gate: the event was consumed late, and its card must
// not inherit that gate's request id.
func gateAskTimeMatches(askUnix float64, requestedAt time.Time) bool {
	if requestedAt.IsZero() {
		// The wrapper reports no registration time: nothing to compare, and the
		// tool-use-id and tool-name checks above have already run.
		return true
	}
	ask := time.Unix(int64(askUnix), 0)
	return !requestedAt.Before(ask.Add(-gateAskSkew)) &&
		!requestedAt.After(ask.Add(gateAskLag))
}

// applyCarriedFields forwards the fields the hook built and this port must not
// rebuild: a rebuilt copy can disagree with the hook's, and a disagreement is a
// 400 that drops the whole card.
func (s *StoreEventSink) applyCarriedFields(
	record EventIngestRecord,
	request *PushRequest,
) {
	var carried struct {
		Context           *string         `json:"context"`
		AnswerCardinality *string         `json:"answer_cardinality"`
		Options           json.RawMessage `json:"options"`
		Questions         json.RawMessage `json:"questions"`
		// ToolName is the harness tool whose call raised this event. ⚠️ It is
		// load-bearing, not decoration: without it the store cannot tell a
		// single-question AskUserQuestion (which has an open menu to type into)
		// from a `Stop` closer carrying options for rendering alone, and the menu
		// arm waits 15 cycles for a menu that never opens.
		ToolName string `json:"tool_name"`
	}
	if len(record.Raw) == 0 {
		return
	}
	if err := json.Unmarshal(record.Raw, &carried); err != nil {
		return
	}
	// Omitted rather than sent empty: an absent context reads as a pre-change
	// item, while "" is a present field holding nothing.
	if carried.Context != nil && *carried.Context != "" {
		request.Context = ItemContext(*carried.Context)
	}
	// ⚠️ A question card published as `permission` (a wrapper-held park) cannot
	// carry `options`, `answer_cardinality` or `questions`: the store refuses
	// them on any item whose mechanism is not `message` (validateOptions,
	// validateAnswerCardinality, validateQuestions), and a refused push drops the
	// whole card. The gate-answerer reads the options from the wrapper's park,
	// not from the item, so nothing is lost. Every other record keeps the fields
	// it always carried.
	questionAsPermission := record.Kind == "question" &&
		request.AnswerMechanism == PermissionAnswerMechanism
	if !questionAsPermission && carried.AnswerCardinality != nil &&
		*carried.AnswerCardinality != "" {
		request.AnswerCardinality = AnswerCardinality(*carried.AnswerCardinality)
	}
	if !questionAsPermission && len(carried.Options) > 0 {
		var options AnswerOptions
		if err := json.Unmarshal(carried.Options, &options); err == nil {
			request.Options = options
		}
	}
	if !questionAsPermission && len(carried.Questions) > 0 {
		var questions Questions
		if err := json.Unmarshal(carried.Questions, &questions); err == nil {
			request.Questions = questions
		}
	}
	request.AskTool = carried.ToolName
}

// truncateRunes bounds a string to limit runes, leaving multi-byte text intact.
func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// Compile-time guard: the sink must satisfy the ingest's own interface.
var _ EventIngestSink = (*StoreEventSink)(nil)
