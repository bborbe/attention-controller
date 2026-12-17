// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
)

// SessionRecordComparisonClass names one class of disagreement: the pair of
// stores that disagreed and the field they disagreed about.
//
// ⚠️ The class is `<store>.<field>`, never a prose sentence, because it is a
// metric label. A free-text label would mint a new series per distinct wording
// and the counter would answer nothing. The closed set lives in
// AvailableSessionRecordComparisonClasses and every class in it is
// pre-initialised to zero, so a class that never fires still reports 0 rather
// than being absent from the scrape.
type SessionRecordComparisonClass string

const (
	// HeartbeatActivitySessionRecordComparisonClass is the heartbeat's `state`
	// against the record's `activity`.
	HeartbeatActivitySessionRecordComparisonClass SessionRecordComparisonClass = "heartbeat.activity"
	// HeartbeatTaskSessionRecordComparisonClass is the heartbeat's `task`/`vault`
	// against the record's.
	HeartbeatTaskSessionRecordComparisonClass SessionRecordComparisonClass = "heartbeat.task"
	// HeartbeatRecordAbsentSessionRecordComparisonClass is a live heartbeat row
	// with no record at all.
	HeartbeatRecordAbsentSessionRecordComparisonClass SessionRecordComparisonClass = "heartbeat.record_absent"
	// LedgerRoleSessionRecordComparisonClass is the ledger's `role` against the
	// record's.
	LedgerRoleSessionRecordComparisonClass SessionRecordComparisonClass = "ledger.role"
	// LedgerSessionTypeSessionRecordComparisonClass is the ledger's `mode` against
	// the record's `session_type`.
	LedgerSessionTypeSessionRecordComparisonClass SessionRecordComparisonClass = "ledger.session_type"
	// LedgerTaskSessionRecordComparisonClass is the ledger's `task`/`vault` against
	// the record's.
	LedgerTaskSessionRecordComparisonClass SessionRecordComparisonClass = "ledger.task"
	// LedgerRecordAbsentSessionRecordComparisonClass is a ledger row the ledger
	// still believes is live that has no record at all. A finished row with no
	// record is retention asymmetry, not drift, and is not counted.
	LedgerRecordAbsentSessionRecordComparisonClass SessionRecordComparisonClass = "ledger.record_absent"
	// AttentionQuestionSessionRecordComparisonClass is the number of open
	// attention cards for a session against the record's one open question.
	AttentionQuestionSessionRecordComparisonClass SessionRecordComparisonClass = "attention.question"
	// WrapperActivitySessionRecordComparisonClass is the wrapper's own session
	// state against the record's `activity`, headless sessions only.
	WrapperActivitySessionRecordComparisonClass SessionRecordComparisonClass = "wrapper.activity"
)

// SessionRecordComparisonClasses is a collection of
// SessionRecordComparisonClass.
type SessionRecordComparisonClasses []SessionRecordComparisonClass

// AvailableSessionRecordComparisonClasses is the closed set of classes the
// comparison can emit.
//
// ⚠️ It is the metric's label domain AND its pre-initialisation list. A class
// added here appears on /metrics at zero immediately, which is what makes "the
// counter is 0" a reading rather than an absence.
var AvailableSessionRecordComparisonClasses = SessionRecordComparisonClasses{
	HeartbeatActivitySessionRecordComparisonClass,
	HeartbeatTaskSessionRecordComparisonClass,
	HeartbeatRecordAbsentSessionRecordComparisonClass,
	LedgerRoleSessionRecordComparisonClass,
	LedgerSessionTypeSessionRecordComparisonClass,
	LedgerTaskSessionRecordComparisonClass,
	LedgerRecordAbsentSessionRecordComparisonClass,
	AttentionQuestionSessionRecordComparisonClass,
	WrapperActivitySessionRecordComparisonClass,
}

// String returns the class as a string.
func (c SessionRecordComparisonClass) String() string { return string(c) }

// SessionRecordDisagreement is one session and one class that disagreed, with
// both sides quoted so a class table can name a cause without re-running the
// comparison.
type SessionRecordDisagreement struct {
	// SessionID is the session both stores claim to describe.
	SessionID string
	// Class is the store pair and field that disagreed.
	Class SessionRecordComparisonClass
	// RecordValue is what the record said, rendered for the log line.
	RecordValue string
	// StoreValue is what the other store said, rendered for the log line.
	StoreValue string
}

// SessionRecordDisagreements is a collection of SessionRecordDisagreement.
type SessionRecordDisagreements []SessionRecordDisagreement

// CountByClass returns the number of disagreements per class.
//
// ⚠️ A class with no disagreement is absent from the map, not present as zero —
// the metric's pre-initialised zero is what reports it. Folding the two would
// let a class that silently stopped being evaluated read as agreement.
func (d SessionRecordDisagreements) CountByClass() map[SessionRecordComparisonClass]int {
	counts := make(map[SessionRecordComparisonClass]int, len(d))
	for _, disagreement := range d {
		counts[disagreement.Class]++
	}
	return counts
}

// SessionRecordComparisonInput is everything one comparison pass reads. It is
// passed whole rather than the comparison reading the stores itself, so the
// comparison is a pure function a spec can drive with four literal listings.
type SessionRecordComparisonInput struct {
	// Records is every record the record store holds, stale ones included — the
	// freshness verdict is the comparison's to make.
	Records SessionRecords
	// Heartbeats is every heartbeat row the heartbeat store holds.
	Heartbeats SessionHeartbeats
	// Ledger is every spawn-ledger row.
	Ledger SessionLedgerEntries
	// OpenItems is the attention store's open, unexpired items — the set an arm
	// would render now.
	OpenItems Items
	// Wrappers is the wrapper's own record for each headless session the probe
	// answered for, keyed by session id. A session absent from this map was not
	// probed or could not be reached; `unreachable` is never a disagreement.
	Wrappers map[string]WrapperSession
}

// SessionRecordComparison is one pass's whole result.
type SessionRecordComparison struct {
	// Disagreements is every session/class pair that disagreed this pass.
	Disagreements SessionRecordDisagreements
	// HeadlessSessions and TabSessions count the DISTINCT sessions compared,
	// split by the record's own session type. They are what makes the 72-hour
	// window's coverage quotable: "N sessions compared" is a reading of these,
	// not a guess.
	HeadlessSessions int
	TabSessions      int
	// HeadlessSessionIDs and TabSessionIDs are those same distinct sessions by
	// id. They exist so the job can count a session ONCE for the whole process
	// and expose a cumulative counter: the two ints above describe one pass, and
	// a 72-hour window cannot be read from a gauge that only ever holds the last
	// pass's fleet.
	HeadlessSessionIDs []string
	TabSessionIDs      []string
}

// CompareSessionRecords compares the record against the four stores it
// duplicates, and returns every disagreement it finds.
//
// ⚠️ **Only a LIVE row on both sides is compared for the observed fields.** A
// stale heartbeat row is not a claim about now, and a stale record's activity
// projects to `unknown` at the read — comparing either would report the
// freshness window's own boundary as a disagreement, which is the noise that
// buries the drift this pass exists to find. The spawn facts (`role`,
// `session_type`) are compared regardless: they do not go stale.
//
// ⚠️ The record is treated as the reference only in the SENSE that a
// disagreement is reported with the record on one side and the store on the
// other. Which side is wrong is a per-class decision recorded in the class
// table, never assumed here — that assumption is exactly what the comparison
// window exists to test.
func CompareSessionRecords(
	ctx context.Context,
	now libtime.DateTime,
	window libtime.Duration,
	input SessionRecordComparisonInput,
) SessionRecordComparison {
	heartbeats := heartbeatsBySessionID(input.Heartbeats)
	ledger := ledgerBySessionID(input.Ledger)
	openQuestions := openQuestionCountBySessionID(ctx, input.OpenItems)
	records := recordsBySessionID(input.Records)

	comparison := SessionRecordComparison{}
	for _, record := range input.Records {
		if !record.IsLive(now, window) {
			// A stale record's observed half is `unknown` at the read, so there is
			// nothing to compare it against.
			continue
		}
		switch record.SessionType {
		case HeadlessSessionRecordSessionType:
			comparison.HeadlessSessions++
			comparison.HeadlessSessionIDs = append(
				comparison.HeadlessSessionIDs, record.SessionID,
			)
		case TabSessionRecordSessionType:
			comparison.TabSessions++
			comparison.TabSessionIDs = append(comparison.TabSessionIDs, record.SessionID)
		}
		comparison.Disagreements = append(
			comparison.Disagreements,
			compareOneRecord(
				record,
				heartbeats,
				ledger,
				openQuestions,
				input.Wrappers,
				now,
				window,
			)...,
		)
	}

	// A store row with no record at all is its own class, and it is the drift
	// most worth seeing: it is a session the record has never heard of.
	for _, heartbeat := range input.Heartbeats {
		if !heartbeat.IsFresh(now, window) {
			continue
		}
		if _, found := records[heartbeat.SessionID]; found {
			continue
		}
		comparison.Disagreements = append(
			comparison.Disagreements,
			SessionRecordDisagreement{
				SessionID:   heartbeat.SessionID,
				Class:       HeartbeatRecordAbsentSessionRecordComparisonClass,
				RecordValue: "absent",
				StoreValue:  "state=" + heartbeat.State.String(),
			},
		)
	}
	for _, entry := range input.Ledger {
		if _, found := records[entry.SessionID]; found {
			continue
		}
		// ⚠️ Only a ledger row the ledger still believes is live can disagree
		// with the record. The ledger is append-only spawn history — thousands of
		// rows, most of them finished long before the record existed — so
		// counting every record-less row would make this class a measure of
		// retention asymmetry, not drift, and drown the live rows the class
		// exists to find. A finished session having no record is expected.
		if !ledgerEntryIsLive(entry) {
			continue
		}
		comparison.Disagreements = append(
			comparison.Disagreements,
			SessionRecordDisagreement{
				SessionID:   entry.SessionID,
				Class:       LedgerRecordAbsentSessionRecordComparisonClass,
				RecordValue: "absent",
				StoreValue:  "mode=" + entry.Mode + " status=" + entry.Status,
			},
		)
	}
	return comparison
}

// ledgerEntryIsLive reports whether the ledger itself still believes the
// session is running: it recorded no end, no deliberate stop and no supervisor
// exit. Any of the three means the row is history, and history is not drift.
func ledgerEntryIsLive(entry SessionLedgerEntry) bool {
	return entry.EndedAt == nil && entry.StoppedAt == nil && entry.SupervisorExitedAt == nil
}

// compareOneRecord compares one live record against every store that holds a
// row for it.
//
// ⚠️ Split by store, not by field, because each store needs its own freshness
// and vocabulary rule: folding them into one function puts four independent
// conditions in a single branch tree, and a reader then cannot tell which rule
// a line belongs to.
func compareOneRecord(
	record SessionRecord,
	heartbeats map[string]SessionHeartbeat,
	ledger map[string]SessionLedgerEntry,
	openQuestions map[string]int,
	wrappers map[string]WrapperSession,
	now libtime.DateTime,
	window libtime.Duration,
) SessionRecordDisagreements {
	var disagreements SessionRecordDisagreements
	appendDisagreement := func(
		class SessionRecordComparisonClass,
		recordValue string,
		storeValue string,
	) {
		disagreements = append(disagreements, SessionRecordDisagreement{
			SessionID:   record.SessionID,
			Class:       class,
			RecordValue: recordValue,
			StoreValue:  storeValue,
		})
	}

	compareHeartbeat(record, heartbeats, now, window, appendDisagreement)
	compareLedger(record, ledger, appendDisagreement)
	compareAttentionQuestion(record, openQuestions, appendDisagreement)
	compareWrapper(record, wrappers, appendDisagreement)
	return disagreements
}

// disagreementAppender adds one disagreement for the record under comparison.
type disagreementAppender func(
	class SessionRecordComparisonClass,
	recordValue string,
	storeValue string,
)

// compareHeartbeat compares the record's activity and anchor against a live
// heartbeat row.
func compareHeartbeat(
	record SessionRecord,
	heartbeats map[string]SessionHeartbeat,
	now libtime.DateTime,
	window libtime.Duration,
	add disagreementAppender,
) {
	heartbeat, found := heartbeats[record.SessionID]
	if !found || !heartbeat.IsFresh(now, window) {
		return
	}
	if !heartbeatStateAgreesWithRecordActivity(heartbeat.State, record.Activity) {
		add(
			HeartbeatActivitySessionRecordComparisonClass,
			record.Activity.String(),
			heartbeat.State.String(),
		)
	}
	if heartbeat.Task != record.Task || heartbeat.Vault != record.Vault {
		add(
			HeartbeatTaskSessionRecordComparisonClass,
			record.Vault+"/"+record.Task,
			heartbeat.Vault+"/"+heartbeat.Task,
		)
	}
}

// compareLedger compares the record's spawn facts and anchor against a ledger
// row.
func compareLedger(
	record SessionRecord,
	ledger map[string]SessionLedgerEntry,
	add disagreementAppender,
) {
	entry, found := ledger[record.SessionID]
	if !found {
		return
	}
	if role := ledgerRoleAsRecordRole(entry.Role); role != "" && role != record.Role {
		add(LedgerRoleSessionRecordComparisonClass, record.Role.String(), entry.Role)
	}
	if sessionType := ledgerModeAsRecordSessionType(entry.Mode); sessionType != "" &&
		record.SessionType != "" && sessionType != record.SessionType {
		add(
			LedgerSessionTypeSessionRecordComparisonClass,
			record.SessionType.String(),
			entry.Mode,
		)
	}
	if entry.Task != record.Task || entry.Vault != record.Vault {
		add(
			LedgerTaskSessionRecordComparisonClass,
			record.Vault+"/"+record.Task,
			entry.Vault+"/"+entry.Task,
		)
	}
}

// compareAttentionQuestion compares the record's one open question against the
// number of open cards attributed to the session.
func compareAttentionQuestion(
	record SessionRecord,
	openQuestions map[string]int,
	add disagreementAppender,
) {
	open := openQuestions[record.SessionID]
	if open == recordOpenQuestionCount(record) {
		return
	}
	add(
		AttentionQuestionSessionRecordComparisonClass,
		itoa(recordOpenQuestionCount(record))+" open",
		itoa(open)+" open",
	)
}

// compareWrapper compares the record's activity against the wrapper's own state.
//
// ⚠️ Headless only. The wrapper owns a headless child's stdin and holds its
// state; it holds nothing for a tab, so probing one would compare the record
// against a store that was never meant to describe it.
func compareWrapper(
	record SessionRecord,
	wrappers map[string]WrapperSession,
	add disagreementAppender,
) {
	if record.SessionType != HeadlessSessionRecordSessionType {
		return
	}
	wrapper, found := wrappers[record.SessionID]
	if !found {
		return
	}
	activity := wrapperStateAsRecordActivity(wrapper.State)
	if activity == "" || wrapperActivityAgreesWithRecordActivity(activity, record.Activity) {
		return
	}
	add(
		WrapperActivitySessionRecordComparisonClass,
		record.Activity.String(),
		wrapper.State,
	)
}

// heartbeatStateAgreesWithRecordActivity reports whether the heartbeat's state
// is a truthful description of the record's activity.
//
// ⚠️ The two vocabularies are not the same length and the mapping is not
// one-to-one. `waiting-on-operator` is `busy` on the record, because the
// contract defines `busy` as "a turn in progress, including a session blocked on
// an open question". `idle` covers `starting` too: the heartbeat's own comment
// says `idle` is also the state before any hook has fired, which is precisely a
// session that has not begun its first turn.
func heartbeatStateAgreesWithRecordActivity(
	state SessionHeartbeatState,
	activity SessionRecordActivity,
) bool {
	switch activity {
	case BusySessionRecordActivity:
		return state == BusySessionHeartbeatState ||
			state == WaitingOnOperatorSessionHeartbeatState
	case IdleSessionRecordActivity:
		return state == IdleSessionHeartbeatState
	case StartingSessionRecordActivity:
		return state == IdleSessionHeartbeatState
	case ExitedSessionRecordActivity:
		// A fresh heartbeat row says the session is alive, which contradicts an
		// `exited` record. No heartbeat state agrees with it.
		return false
	default:
		// Empty or `unknown` on the record side: nothing was claimed, so nothing
		// can disagree.
		return true
	}
}

// ledgerRoleAsRecordRole translates the ledger's wider role vocabulary onto the
// record's narrower one.
//
// ⚠️ An unknown role translates to empty, which the caller skips. Guessing
// `worker` for a word neither store defines would manufacture agreement.
func ledgerRoleAsRecordRole(role string) SessionRecordRole {
	switch role {
	case "agent", "human":
		return WorkerSessionRecordRole
	case "manager":
		return ManagerSessionRecordRole
	default:
		return ""
	}
}

// ledgerModeAsRecordSessionType translates the ledger's spawn mode onto the
// record's session type.
//
// ⚠️ `cluster` translates to empty — NOT to `tab`. A cluster worker runs as a
// pod: it has no pane, so `tab` would be false, and the record's vocabulary has
// no third value for it. That gap is a finding for the class table, not
// something to paper over with the nearest legal word.
func ledgerModeAsRecordSessionType(mode string) SessionRecordSessionType {
	switch mode {
	case "headless":
		return HeadlessSessionRecordSessionType
	case "interactive":
		return TabSessionRecordSessionType
	default:
		return ""
	}
}

// wrapperStateAsRecordActivity translates the wrapper's own state onto the
// record's activity vocabulary.
//
// ⚠️ `generating` is `busy` and there is no third busy word: the record's
// contract folds "turn in progress" and "blocked on a question" into `busy`,
// while the wrapper keeps them apart by carrying the question separately.
func wrapperStateAsRecordActivity(state string) SessionRecordActivity {
	switch state {
	case "starting":
		return StartingSessionRecordActivity
	case "generating":
		return BusySessionRecordActivity
	case "idle":
		return IdleSessionRecordActivity
	case "exited":
		return ExitedSessionRecordActivity
	default:
		return ""
	}
}

// wrapperActivityAgreesWithRecordActivity reports whether the wrapper's
// translated state describes the record's activity.
//
// ⚠️ `starting` and `idle` agree in ONE direction only: the wrapper says `idle`
// for a child whose first turn has not begun, so a record that still reads
// `starting` is not a disagreement. The reverse is not true — a wrapper that
// says `starting` while the record claims `idle` is a session the wrapper has
// not seen start, which is exactly the drift worth counting.
func wrapperActivityAgreesWithRecordActivity(
	fromWrapper SessionRecordActivity,
	fromRecord SessionRecordActivity,
) bool {
	if fromRecord == "" {
		return true
	}
	if fromWrapper == fromRecord {
		return true
	}
	return fromRecord == StartingSessionRecordActivity && fromWrapper == IdleSessionRecordActivity
}

// recordOpenQuestionCount is how many questions the record claims are open: 0
// or 1, because the record holds exactly one.
func recordOpenQuestionCount(record SessionRecord) int {
	if record.Question != nil && record.Question.IsOpen() {
		return 1
	}
	return 0
}

// openQuestionCountBySessionID counts the open attention items per session.
//
// ⚠️ **Each item is counted ONCE.** An item routinely names the same session
// twice — `producer_id` is the session id AND the liveness ref is
// `session:<id>` — so incrementing on both would read two open cards where the
// operator sees one, and every single-question session would report a
// disagreement against its own record. The liveness ref wins when it names a
// session, because a card raised by a job carries a job id as its producer and
// only the ref names the session whose survival it follows.
func openQuestionCountBySessionID(ctx context.Context, items Items) map[string]int {
	counts := make(map[string]int, len(items))
	for _, item := range items {
		if item.State != OpenState && item.State != AwaitingEvidenceState {
			continue
		}
		sessionID := ""
		if model, value, err := item.LivenessRef.Parse(ctx); err == nil &&
			model == SessionLivenessModel {
			sessionID = value
		}
		if sessionID == "" {
			sessionID = item.ProducerID.String()
		}
		counts[sessionID]++
	}
	return counts
}

// heartbeatsBySessionID indexes the heartbeat rows by session id.
func heartbeatsBySessionID(heartbeats SessionHeartbeats) map[string]SessionHeartbeat {
	index := make(map[string]SessionHeartbeat, len(heartbeats))
	for _, heartbeat := range heartbeats {
		index[heartbeat.SessionID] = heartbeat
	}
	return index
}

// ledgerBySessionID indexes the ledger rows by session id.
func ledgerBySessionID(entries SessionLedgerEntries) map[string]SessionLedgerEntry {
	index := make(map[string]SessionLedgerEntry, len(entries))
	for _, entry := range entries {
		index[entry.SessionID] = entry
	}
	return index
}

// recordsBySessionID indexes the records by session id.
func recordsBySessionID(records SessionRecords) map[string]SessionRecord {
	index := make(map[string]SessionRecord, len(records))
	for _, record := range records {
		index[record.SessionID] = record
	}
	return index
}
