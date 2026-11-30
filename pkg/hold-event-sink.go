// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// SessionNamesFunc returns the session registry's `session id -> name` snapshot,
// or an error when the registry cannot be read.
//
// ⚠️ A NAMED type, not an anonymous `func` parameter. An un-named function
// parameter is an interface nobody can find; the moment a second consumer wants
// it, a named type is promoted rather than re-plumbed.
type SessionNamesFunc func(ctx context.Context) (map[string]string, error)

// NewSessionNamesFunc adapts the session registry reader to a SessionNamesFunc.
//
// It is the one place the unexported `sessionName` type is flattened to the
// `id -> name` shape the hold needs, so main.go never has to reach into the
// provenance resolver's internals.
func NewSessionNamesFunc(sessionsDir string) SessionNamesFunc {
	return func(ctx context.Context) (map[string]string, error) {
		names := readSessionNames(ctx, sessionsDir)
		out := make(map[string]string, len(names))
		for id, entry := range names {
			out[id] = entry.Name
		}
		return out, nil
	}
}

// HoldEventSink is an EventIngestSink decorator: a manager-answerable gate whose
// owner manager is live is HELD off the board instead of pushed, until the hold
// window expires or the gate closes.
//
// ⚠️ The hold is a DELAY, never a filter. The release arm posts every gate still
// in the book when its window runs out — so a held card that is never answered
// still reaches the operator, and the only way a held card is never shown is
// that it CLOSED first (the manager answered it), which is the correct outcome.
type HoldEventSink struct {
	delegate   EventIngestSink
	book       ManagerHoldBook
	tasks      TaskIndex
	liveness   SessionLivenessChecker
	names      SessionNamesFunc
	classifier PermissionTierClassifier
	now        libtime.CurrentDateTimeGetter
}

// NewHoldEventSink wraps delegate so manager-answerable gates are held.
//
// A nil classifier, tasks, liveness or names means "cannot determine" and every
// gate passes through unheld — the fail-open direction SC3 and SC4 both require:
// an unknown tier or an unreadable registry is never a reason to hold a card.
func NewHoldEventSink(
	delegate EventIngestSink,
	book ManagerHoldBook,
	tasks TaskIndex,
	liveness SessionLivenessChecker,
	names SessionNamesFunc,
	classifier PermissionTierClassifier,
	now libtime.CurrentDateTimeGetter,
) EventIngestSink {
	return &HoldEventSink{
		delegate:   delegate,
		book:       book,
		tasks:      tasks,
		liveness:   liveness,
		names:      names,
		classifier: classifier,
		now:        now,
	}
}

// Open holds a manager-answerable gate, or delegates it to the board.
func (s *HoldEventSink) Open(ctx context.Context, record EventIngestRecord) error {
	manager, reason, hold := s.shouldHold(ctx, record)
	if !hold {
		return s.delegate.Open(ctx, record)
	}
	if err := s.book.Hold(ctx, record.ItemID, ManagerHold{
		Record:  record,
		Manager: manager,
		Reason:  reason,
		// HeldAt is the clock the window is measured from. A repeat Hold of the
		// same id is a no-op in the book, so a re-read cannot extend it.
		HeldAt: s.now.Now().Time(),
	}); err != nil {
		// The hold was not persisted, so the caller must NOT advance past this
		// record — a restart would lose a gate the cursor had already passed.
		return err
	}
	glog.V(2).Infof(
		"job=attention-watcher action=hold item=%s manager=%s reason=%s",
		record.ItemID,
		manager,
		reason,
	)
	return nil
}

// Close releases a held gate without posting it, or delegates the close.
//
// ⚠️ A held card that closes was resolved at the producer side — the manager
// answered it, or the session ended — so it is taken and never shown. This is
// what lets the release arm decide purely on "still in the book": an answered
// gate is gone from the book, an unanswered one is still there.
//
// ⚠️ A close can also arrive while the release arm is POSTING that same gate
// (the hold is claimed, not yet finished). It must not be delegated then — the
// board has no card to close yet — so it is recorded with MarkClosed and the
// poster retires the card it just posted. WasClosed is consulted first so a
// duplicate close cannot act on a hold the poster already owns.
func (s *HoldEventSink) Close(ctx context.Context, record EventIngestRecord) error {
	if s.book.WasClosed(record.ItemID) {
		return nil
	}
	if _, held, err := s.book.Take(ctx, record.ItemID); err != nil {
		return err
	} else if held {
		glog.V(2).Infof(
			"job=attention-watcher action=unhold item=%s reason=closed",
			record.ItemID,
		)
		return nil
	}
	if marked, err := s.book.MarkClosed(ctx, record.ItemID); err != nil {
		return err
	} else if marked {
		glog.V(2).Infof(
			"job=attention-watcher action=unhold item=%s reason=closed-in-flight",
			record.ItemID,
		)
		return nil
	}
	return s.delegate.Close(ctx, record)
}

// shouldHold decides whether this record is held, and for which manager.
func (s *HoldEventSink) shouldHold(
	ctx context.Context,
	record EventIngestRecord,
) (manager string, reason string, hold bool) {
	if !record.Open {
		return "", "", false
	}
	operatorOnly, err := s.isOperatorOnly(ctx, record)
	if err != nil {
		// ⚠️ An undeterminable tier is NEVER a reason to hold. Fail open to the
		// operator, exactly as SC4 requires for an UNKNOWN liveness reading.
		glog.V(2).Infof(
			"job=attention-watcher action=hold_skip item=%s reason=tier-unknown error=%v",
			record.ItemID,
			err,
		)
		return "", "", false
	}
	if operatorOnly {
		return "", "", false
	}
	owner, ok := s.owner(ctx, record.SessionID)
	if !ok {
		// No live owner (SC4): show at once.
		return "", "", false
	}
	return owner, "manager-tier gate", true
}

// isOperatorOnly reports whether the record is an operator-only form (SC3).
//
// A `permission`-class gate is tiered by permission-tier.py, which is excluded
// from operatorTier() by design; every other form is judged by operatorTier().
func (s *HoldEventSink) isOperatorOnly(
	ctx context.Context,
	record EventIngestRecord,
) (bool, error) {
	if record.Kind == "permission" {
		if s.classifier == nil {
			return false, errors.Errorf(ctx, "no permission-tier classifier")
		}
		tier, err := s.classifier.ClassifyTool(ctx, record.ToolName, record.Detail)
		if err != nil {
			return false, err
		}
		return tier == RoutineBashTierOperator, nil
	}
	return operatorTier(s.operatorTierItem(ctx, record)), nil
}

// operatorTierItem builds the minimal Item operatorTier() reads. The producer
// kind is derived from the registry: a session whose name resolves to a goal or
// topic is a manager, and a manager's own card is operator-only.
func (s *HoldEventSink) operatorTierItem(
	ctx context.Context,
	record EventIngestRecord,
) *Item {
	return &Item{
		ProducerKind:    s.producerKind(ctx, record.SessionID),
		InterruptClass:  eventIngestInterruptClass[record.Kind],
		Payload:         Payload(record.Detail),
		AnswerMechanism: eventIngestAnswerMechanism[record.Kind],
	}
}

// producerKind reports manager when the session's name resolves to a goal or
// topic, else session. An unreadable registry reads as session — the
// under-claiming default, which never makes a card operator-only by mistake.
func (s *HoldEventSink) producerKind(ctx context.Context, sessionID string) ProducerKind {
	if s.tasks == nil || s.names == nil {
		return SessionProducerKind
	}
	names, err := s.names(ctx)
	if err != nil || len(names) == 0 {
		return SessionProducerKind
	}
	if newSubjectIndex(s.tasks.SubjectTitles()).subject(names[sessionID]) != "" {
		return ManagerProducerKind
	}
	return SessionProducerKind
}

// owner resolves the live manager that owns this session's gate, or false.
//
// It reuses WorkerCoverage's tree exactly: a manager's own card and the Fleet
// Manager's own card are never held (no relaying parent); a task with goals
// prefers a live manager whose subject is one of those goals; otherwise the live
// Fleet Manager is the fallback (tier 4).
func (s *HoldEventSink) owner(ctx context.Context, sessionID string) (string, bool) {
	if sessionID == "" || s.tasks == nil || s.liveness == nil || s.names == nil {
		return "", false
	}
	names, err := s.names(ctx)
	if err != nil || len(names) == 0 {
		return "", false
	}
	index := newSubjectIndex(s.tasks.SubjectTitles())
	if index.subject(names[sessionID]) != "" {
		return "", false
	}
	if strings.TrimSpace(names[sessionID]) == fleetManagerName {
		return "", false
	}
	managers := liveManagerSubjects(ctx, names, index, s.liveness.IsLive)
	if task, hasTask := s.tasks.Lookup(sessionID); hasTask {
		for candidate, subject := range managers {
			if candidate == sessionID {
				continue
			}
			for _, goal := range task.Goals {
				if strings.ToLower(goal) == subject {
					return candidate, true
				}
			}
		}
	}
	if fleet := liveFleetManagerSessionID(ctx, names, s.liveness.IsLive); fleet != "" {
		return fleet, true
	}
	return "", false
}

// Compile-time guard: the sink must satisfy the ingest's own interface.
var _ EventIngestSink = (*HoldEventSink)(nil)
