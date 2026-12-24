// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// managerHeartbeatTTL is how long a session heartbeat reads live. A headless
// worker re-stamps every 30 s and reads live until 60 s; the TTL is a constant,
// never a config knob.
const managerHeartbeatTTL = 60 * time.Second

// managerSessionStatusesTTL bounds how stale the cached session-registry
// statuses may be. The wake pass runs once per 10 s tick; reading the registry
// directory every pass measured 0.06 s (1.04 % of samples) in the after5
// profile (45 passes). A status change is still seen within 120 s, twelve ticks.
const managerSessionStatusesTTL = 120 * time.Second

// managerGateDetailMax bounds the detail a gate carries, in runes, so one long
// closer body cannot paste a page into a manager's composer.
const managerGateDetailMax = 150

// ManagerTranscriptSource is the wake job's second source: the registry, the
// heartbeat store and the transcripts, read once per pass for a manager's
// tracked set.
//
// ⚠️ It is a SECOND SOURCE on the one wake job, not a second job: a mid-turn
// `👤 You:` closer never reaches the store, so the store source cannot carry
// it, and two writers typing into the same manager pane is the dual-writer
// failure the port exists to avoid.
type ManagerTranscriptSource interface {
	// GateStates returns one reading per session, in the order given.
	//
	// openItems is the set of sessions holding at least one open store item,
	// read once per pass by the caller. A nil set means the store was NOT
	// consulted and must reproduce the rows as they were before the set
	// existed — an unread store is never evidence that nothing is open.
	//
	// answeredItems is the subset of openItems whose cards are ALL answered,
	// read from the same store read. Row 1 splits on it: a dead session whose
	// card was answered owes a CLEARED, not a HELD that can never clear. A nil
	// set means "not all answered" — never the reverse — so an unpopulated
	// field can only leave a gate HELD.
	GateStates(
		ctx context.Context,
		sessionIDs []string,
		openItems map[string]struct{},
		answeredItems map[string]struct{},
	) (ManagerGateStates, error)
}

// ManagerTranscriptSourceOption customises the transcript source at construction.
type ManagerTranscriptSourceOption func(*managerTranscriptSource)

// WithManagerTranscriptSourceSessionRecords attaches the session-record store
// the source reads the pending question's stable id from, so a park card carries
// the same question id as the hook card for the same question. Nil leaves the
// park card's question id empty (the pre-change behaviour).
func WithManagerTranscriptSourceSessionRecords(
	sessionRecords SessionRecordStore,
) ManagerTranscriptSourceOption {
	return func(source *managerTranscriptSource) {
		source.sessionRecords = sessionRecords
	}
}

// NewManagerTranscriptSource creates the source over the registry directory, the
// heartbeat store and the transcript reader.
func NewManagerTranscriptSource(
	registryDir string,
	heartbeats SessionHeartbeatStore,
	transcripts TranscriptReader,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
	options ...ManagerTranscriptSourceOption,
) ManagerTranscriptSource {
	source := &managerTranscriptSource{
		registryDir:           registryDir,
		heartbeats:            heartbeats,
		transcripts:           transcripts,
		currentDateTimeGetter: currentDateTimeGetter,
	}
	for _, option := range options {
		option(source)
	}
	return source
}

type managerTranscriptSource struct {
	registryDir           string
	heartbeats            SessionHeartbeatStore
	transcripts           TranscriptReader
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	// sessionRecords is the question-id authority for a tab question, and the
	// same source the hook card's question id is stamped from.
	sessionRecords SessionRecordStore
	// statuses caches readSessionStatuses for managerSessionStatusesTTL. The
	// clock is the injected one, so the boundary is testable.
	statusesMu     sync.Mutex
	statuses       map[string]string
	statusesAt     libtime.DateTime
	statusesLoaded bool
}

// sessionStatuses returns the session-registry statuses, reusing a read younger
// than managerSessionStatusesTTL. A read error is returned uncached so the next
// pass retries rather than serving a stale failure.
func (s *managerTranscriptSource) sessionStatuses(ctx context.Context) (map[string]string, error) {
	now := s.currentDateTimeGetter.Now()
	s.statusesMu.Lock()
	age := now.Sub(s.statusesAt)
	if s.statusesLoaded && age >= 0 && age < libtime.Duration(managerSessionStatusesTTL) {
		cached := s.statuses
		s.statusesMu.Unlock()
		return cached, nil
	}
	s.statusesMu.Unlock()
	statuses, err := readSessionStatuses(ctx, s.registryDir)
	if err != nil {
		return statuses, err
	}
	s.statusesMu.Lock()
	s.statuses = statuses
	s.statusesAt = now
	s.statusesLoaded = true
	s.statusesMu.Unlock()
	return statuses, nil
}

// GateStates runs one pass over the given session ids.
//
// ⚠️ Fail-open is split by input, and the split falls out of managerGateVerdict's
// order rather than a special case here: an unreadable TRANSCRIPT leaves
// CloserKnown false, Stuck "", PendingTool "" and Frozen false, so a `waiting`
// session is still gated by the registry half and a session whose only evidence
// was the transcript contributes no gate. An unreadable REGISTRY leaves Status
// nil, so a session WITHOUT a fresh heartbeat reads `unregistered` (held) while a
// headless-live session reads the transcript half alone. The registry error is
// therefore consumed here, never returned: returning it would skip the whole arm
// and reverse the split.
func (s *managerTranscriptSource) GateStates(
	ctx context.Context,
	sessionIDs []string,
	openItems map[string]struct{},
	answeredItems map[string]struct{},
) (ManagerGateStates, error) {
	statuses, registryErr := s.sessionStatuses(ctx)
	registryReadable := registryErr == nil
	now := s.currentDateTimeGetter.Now()
	// ⚠️ ONE heartbeat snapshot read for every session, from the store's in-memory
	// snapshot (List). managerHeartbeatLive used to call Get per session, which
	// os.ReadFile'd one heartbeat file per tracked session per pass — measured
	// 2026-12-16 in the after4 profile: 0.18 s (2.25 % of samples) across 66 passes.
	heartbeats := managerHeartbeatSnapshot(ctx, s.heartbeats)
	// ⚠️ ONE scan for every session, resolved before the loop. Resolving a path
	// inside gateState cost four whole-tree filepath.Glob walks per session per
	// pass (LastAssistantText, PendingToolCall, ModifiedAt and transcriptTails
	// each resolved their own), which measured 63.3 % of process CPU on the live
	// daemon at the 10 s wake interval (2026-11-26). Paths() answers every session
	// from a single walk — the same reason the interface documents it.
	paths := s.transcripts.Paths()
	states := make(ManagerGateStates, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		states = append(
			states,
			s.gateState(
				ctx,
				sessionID,
				paths[sessionID],
				statuses,
				registryReadable,
				heartbeats,
				now,
				openItems,
				answeredItems,
			),
		)
	}
	return states, nil
}

// gateState reads one session's two halves and computes its verdict.
func (s *managerTranscriptSource) gateState(
	ctx context.Context,
	sessionID string,
	path string,
	statuses map[string]string,
	registryReadable bool,
	heartbeats map[string]SessionHeartbeat,
	now libtime.DateTime,
	openItems map[string]struct{},
	answeredItems map[string]struct{},
) ManagerGateState {
	status := managerRegisteredStatus(statuses, sessionID, registryReadable)
	headlessLive := managerHeartbeatLive(heartbeats, sessionID, now)
	// ⚠️ One evidence read for all four facts, from the path already resolved.
	evidence := s.transcripts.GateEvidence(path)
	closerBody, _ := managerCloserBody(evidence.LastAssistantText)
	frozen := managerTranscriptFrozen(
		evidence.ModifiedAt,
		evidence.ModifiedAtKnown,
		now.Time(),
		managerLiveWindow,
	)
	// ⚠️ The verdict is normally derived inside GateEvidence, because the
	// evidence cache holds facts: on a cache hit the tail bytes are nil, and
	// recomputing from them would silently report "not stuck" for every
	// unchanged transcript. The fallback keeps any source that supplies only
	// the tail working — it is unreachable for the real reader, which always
	// sets StuckReason on a miss and returns nil CloserTail on a hit.
	stuck := evidence.StuckReason
	if stuck == "" {
		stuck = managerStuckReasonFacts(
			evidence.LastAssistantText,
			evidence.CloserTail,
			evidence.ChannelFacts,
		)
	}
	decision, reason := managerGateVerdict(managerGateInput{
		Status:        status,
		HeadlessLive:  headlessLive,
		Stuck:         stuck,
		CloserKnown:   evidence.AssistantTextKnown,
		CloserBody:    closerBody,
		PendingTool:   evidence.PendingToolCall,
		Frozen:        frozen,
		SessionID:     sessionID,
		OpenItems:     openItems,
		AnsweredItems: answeredItems,
	})
	content := s.parkPrompt(ctx, path, sessionID, decision, reason, openItems)
	return ManagerGateState{
		SessionID:   sessionID,
		Label:       sessionID,
		Decision:    decision,
		Reason:      reason,
		Detail:      managerGateDetail(reason, closerBody),
		Prompt:      content.Prompt,
		AskTool:     content.AskTool,
		Options:     content.Options,
		Cardinality: content.Cardinality,
		QuestionID:  content.QuestionID,
	}
}

// managerParkContent is what a park card can say and offer about a park.
type managerParkContent struct {
	// Prompt is the operator-facing text (question + option labels, or the
	// permission park's tool and command).
	Prompt string
	// AskTool is the pending tool's name when it is an AskUserQuestion, so the
	// card can be answered from the board. Empty for every other park.
	AskTool string
	// Options are the pending question's option labels.
	Options AnswerOptions
	// Cardinality is the pending question's own pick count — multiple when the
	// ask declared `multiSelect: true`. Carried so the card and the menu arm
	// agree; dropping it makes a multi-select answer impossible.
	Cardinality AnswerCardinality
	// QuestionID is the pending question's stable id, read from the session
	// record. The hook card carries the same id, so answering either card closes
	// the other as a duplicate instead of leaving two delivery attempts.
	QuestionID string
	// QuestionText is the pending AskUserQuestion's own question text, carried
	// only for a single-question ask. It proves the record's open question is
	// this pending one before its id is stamped.
	QuestionText string
}

// parkPrompt renders what an ack-class park is waiting on, for the park card.
//
// ⚠️ It reads the transcript a SECOND time, so it runs only when that read can
// change a card: the session is gated on an ack-class reason AND holds no open
// store item. Once the park card is posted its producer is this session, the
// session is in openItems, and the read stops — so a long park costs one read,
// not one per pass.
func (s *managerTranscriptSource) parkPrompt(
	ctx context.Context,
	path string,
	sessionID string,
	decision ManagerGateDecision,
	reason string,
	openItems map[string]struct{},
) managerParkContent {
	if decision != ManagerGateGated || managerRepostMechanism(reason, "") != AckAnswerMechanism {
		return managerParkContent{}
	}
	if _, open := openItems[sessionID]; open {
		return managerParkContent{}
	}
	pending, ok := s.transcripts.PendingToolInput(path)
	if !ok {
		return managerParkContent{}
	}
	content := managerPendingContent(pending)
	if content.AskTool == AskUserQuestionTool {
		content.QuestionID = s.pendingQuestionID(ctx, sessionID, content.QuestionText)
	}
	return content
}

// pendingQuestionID reads the session record's open question id — the same
// value the hook card for the question carries as its question id.
//
// ⚠️ It stamps the id ONLY when the record's open question is provably the
// pending AskUserQuestion: the record belongs to this session and its open
// question text equals the pending question text exactly. Doubt means no id —
// a wrong id would close a card of a different question — and BindQuestionID
// binds the park card later under the same proof.
func (s *managerTranscriptSource) pendingQuestionID(
	ctx context.Context,
	sessionID string,
	questionText string,
) string {
	if s.sessionRecords == nil || sessionID == "" || questionText == "" {
		return ""
	}
	record, found, err := s.sessionRecords.Get(ctx, sessionID)
	if err != nil {
		glog.V(2).Infof(
			"manager-transcript: session record read for %s failed: %v", sessionID, err,
		)
		return ""
	}
	if !found || record.SessionID != sessionID ||
		record.Question == nil || !record.Question.IsOpen() ||
		record.Question.ID == "" {
		return ""
	}
	if record.Question.Text != questionText {
		return ""
	}
	return record.Question.ID
}

// managerRegisteredStatus returns the registry status for a session, or nil when
// the registry was unreadable or does not list the session. The nil is
// load-bearing: an unlisted session and an idle one must stay different facts.
func managerRegisteredStatus(
	statuses map[string]string,
	sessionID string,
	registryReadable bool,
) *string {
	if !registryReadable {
		return nil
	}
	value, ok := statuses[sessionID]
	if !ok {
		return nil
	}
	return &value
}

// managerHeartbeatSnapshot reads the store's in-memory snapshot once per
// GateStates call, keyed by session id. A nil store, a List error or an empty
// snapshot all read as no heartbeats, the same fail-open answer Get gave for an
// absent or unreadable row.
func managerHeartbeatSnapshot(
	ctx context.Context,
	store SessionHeartbeatStore,
) map[string]SessionHeartbeat {
	if store == nil {
		return nil
	}
	rows, err := store.List(ctx)
	if err != nil {
		return nil
	}
	bySession := make(map[string]SessionHeartbeat, len(rows))
	for _, row := range rows {
		bySession[row.SessionID] = row
	}
	return bySession
}

// managerHeartbeatLive reports whether a session has a fresh heartbeat. Absent
// or not-fresh both read false, which is the safe direction: a stuck headless
// worker then reads `unregistered` rather than `stuck:`.
func managerHeartbeatLive(
	heartbeats map[string]SessionHeartbeat,
	sessionID string,
	now libtime.DateTime,
) bool {
	heartbeat, ok := heartbeats[sessionID]
	if !ok {
		return false
	}
	return heartbeat.IsFresh(now, libtime.Duration(managerHeartbeatTTL))
}

// managerGateDetail renders the detail a gate carries: the reason, plus the
// closer body when there is one, bounded to managerGateDetailMax runes.
func managerGateDetail(reason, closerBody string) string {
	detail := reason
	if closerBody != "" {
		detail = reason + " — " + closerBody
	}
	runes := []rune(detail)
	if len(runes) > managerGateDetailMax {
		return string(runes[:managerGateDetailMax])
	}
	return detail
}

// Compile-time guard: the source must satisfy its own interface.
var _ ManagerTranscriptSource = (*managerTranscriptSource)(nil)
