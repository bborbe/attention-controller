// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"

	"github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// recordCardInfo is the record-derived part of a board card: the channel that
// can release the question, the question kind, and the projected activity
// (`unknown` when the record is stale).
type recordCardInfo struct {
	channel  string
	kind     string
	activity string
	// backed reports whether an attention-store item backs this card. A card
	// with no store item (the record is the only source) cannot be answered or
	// closed through the store routes, so it offers no answer control.
	backed bool
}

// recordBoardItems builds the board's session-question cards from the session
// records and keeps the plain attention-store items that carry no session.
//
// ⚠️ A record shows an open question: its card is built from the record and
// replaces the matching attention-store card. A store card whose record exists
// and no longer holds its question open (closed, or moved on) is dropped; a
// store card whose session has no record yet is kept, so record lag never loses
// an operator-targeted card. A matched store card keeps its own Target: an
// operator-targeted card from a manager-owned record (an operator-tier prompt
// or an escalated park) stays on the operator board, while a manager-targeted
// one is filtered out. A plain item with no session — a cron card — is kept
// unchanged. A stale record's open question with no store card is omitted: it
// can neither be answered nor hidden through the store, so it would sit on the
// board until the record's retention pruned it. A question the store closed as
// a repeat of an answered ask is omitted too (recordQuestionRedundant).
func recordBoardItems(
	ctx context.Context,
	store pkg.AttentionStore,
	items pkg.Items,
	records pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
	questionEnded pkg.QuestionEndedChecker,
) (pkg.Items, map[pkg.ItemID]recordCardInfo, error) {
	all, err := records.List(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "list session records failed")
	}
	bySession := make(map[string]pkg.SessionRecord, len(all))
	for _, record := range all {
		bySession[record.SessionID] = record
	}
	plain := make(pkg.Items, 0, len(items))
	questionCards := make([]pkg.Item, 0, len(items))
	for _, item := range items {
		if !isSessionQuestionCard(item) {
			plain = append(plain, item)
			continue
		}
		record, hasRecord := bySession[pkg.SessionIDOf(item)]
		if !hasRecord {
			// No record for this session (record lag, or a session with no
			// writer): the store card is the only source, so keep it rather than
			// dropping an operator-targeted card.
			plain = append(plain, item)
			continue
		}
		read := projector.Project(record)
		if read.Question != nil && read.Question.IsOpen() &&
			recordQuestionMatchesItem(read.Question.ID, item) {
			questionCards = append(questionCards, item)
			continue
		}
		// The record exists and does not hold this question open (it closed or
		// moved on): the record is authoritative, so the card has no place.
	}
	out := make(pkg.Items, 0, len(plain)+len(all))
	out = append(out, plain...)
	cards := make(map[pkg.ItemID]recordCardInfo, len(all))
	for _, record := range all {
		read := projector.Project(record)
		question := read.Question
		if question == nil || !question.IsOpen() {
			continue
		}
		match := matchRecordQuestion(questionCards, question.ID)
		if !recordQuestionOnBoard(read, match) {
			continue
		}
		item := recordBoardItem(read, match)
		if item.ItemID == "" {
			continue
		}
		if recordQuestionOver(ctx, store, questionEnded, read, match) {
			continue
		}
		out = append(out, item)
		cards[item.ItemID] = recordCardInfo{
			channel:  string(question.Channel),
			kind:     string(question.Kind),
			activity: string(read.Activity),
			backed:   match != nil,
		}
	}
	return out, cards, nil
}

// recordQuestionOnBoard reports whether a record's open question belongs on
// the operator board. A question with a store card is always shown: the card
// carries its target (an operator-targeted card from a manager-owned record
// stays) and its store item is what makes it answerable or hideable. A question
// with no store card is shown only when it is routed to the operator and the
// record is fresh: a stale unbacked question has no answer control and no store
// item to hide, so it would sit on the board until the record's 168 h retention
// pruned it.
func recordQuestionOnBoard(read pkg.SessionRecordRead, match *pkg.Item) bool {
	if match != nil {
		return true
	}
	return read.RoutesToOperator() && read.Live
}

// recordQuestionOver reports whether a record's open question is already over,
// so its card is off the board.
//
// A question that is provably over by the transcript has no card: the record's
// open question is retired only by a hook event or a newer question, so a
// cancelled, refused or timed-out menu leaves it open while the store item (if
// any) already closed. The check is per question — the same text asked again
// right after a cancel has no tool_result for the new call and keeps its card.
func recordQuestionOver(
	ctx context.Context,
	store pkg.AttentionStore,
	questionEnded pkg.QuestionEndedChecker,
	read pkg.SessionRecordRead,
	match *pkg.Item,
) bool {
	if pkg.RecordQuestionEndedByTranscript(ctx, questionEnded, read) {
		return true
	}
	return match == nil && recordQuestionRedundant(ctx, store, read)
}

// recordQuestionRedundant reports whether the store already closed this question
// as a repeat of an answered ask. Only a question with no store card is asked.
//
// ⚠️ The store withholds and closes such a repeat, but the board read omits
// closed items, so the record's open question would bring it back as a card with
// no item behind it. No control on that card works: an answer and a hide both
// resolve to the closed item (closedQuestionItem) and are refused.
//
// ⚠️ Only this close reason drops the card. Any other close does not prove the
// ask was answered, and an unreadable history keeps the card for the same reason.
func recordQuestionRedundant(
	ctx context.Context,
	store pkg.AttentionStore,
	read pkg.SessionRecordRead,
) bool {
	closed, err := closedQuestionItem(
		ctx, store, read.SessionRecord, pkg.ItemID(read.Question.ID),
	)
	if err != nil {
		glog.Warningf("read closed item of question %s failed: %v", read.Question.ID, err)
		return false
	}
	return closed != nil && closed.State == pkg.ClosedState &&
		closed.CloseReason == pkg.RedundantReraiseCloseReason
}

// recordQuestionMatchesItem reports whether an attention-store card stands for
// the record's open question id, joining on the stable question id or the
// card's dedup/item id when the question id was not stamped.
func recordQuestionMatchesItem(questionID string, item pkg.Item) bool {
	if questionID == "" {
		return false
	}
	return item.QuestionID == questionID ||
		string(item.DedupKey) == questionID ||
		string(item.ItemID) == questionID
}

// isSessionQuestionCard reports whether an attention-store item stands for a
// session's own open question, so the record owns its card instead.
func isSessionQuestionCard(item pkg.Item) bool {
	return item.QuestionID != "" || item.ProvenanceClass == pkg.HookProvenanceClass
}

// matchRecordQuestion finds the attention-store card for a record's open
// question, joining on the stable question id (or the card's dedup/item id when
// the question id was not stamped). It scans the dropped cards in slice order so
// an unstamped hook card — which carries no QuestionID but whose DedupKey is
// the question id — still matches and keeps its store item id.
func matchRecordQuestion(questionCards []pkg.Item, questionID string) *pkg.Item {
	if questionID == "" {
		return nil
	}
	for i := range questionCards {
		if questionCards[i].QuestionID == questionID {
			return &questionCards[i]
		}
	}
	for i := range questionCards {
		if string(questionCards[i].DedupKey) == questionID ||
			string(questionCards[i].ItemID) == questionID {
			return &questionCards[i]
		}
	}
	return nil
}

// recordBoardItem builds the card a record's open question renders as. A
// matching attention-store card lends its item id and richer payload so an
// answer still reaches the store item; a question with no store card gets the
// question id as its item id.
func recordBoardItem(read pkg.SessionRecordRead, match *pkg.Item) pkg.Item {
	item := recordItemBase(read, match)
	applyRecordQuestion(&item, read)
	applyRecordTiming(&item, read, read.Question)
	return item
}

// recordItemBase starts from the matching attention-store card when one exists,
// else from the question id as the item id.
func recordItemBase(read pkg.SessionRecordRead, match *pkg.Item) pkg.Item {
	if match != nil {
		return *match
	}
	return pkg.Item{ItemID: pkg.ItemID(read.Question.ID)}
}

// applyRecordQuestion copies the record's identity and question fields onto the
// card: the session producer, the stable question id, the operator target, the
// answer mechanism and interrupt class, the options and the payload.
func applyRecordQuestion(item *pkg.Item, read pkg.SessionRecordRead) {
	question := read.Question
	item.QuestionID = question.ID
	if item.ProducerID == "" {
		item.ProducerID = pkg.ProducerID(read.SessionID)
	}
	if item.ProducerKind == "" {
		item.ProducerKind = pkg.SessionProducerKind
	}
	if item.LivenessRef == "" {
		item.LivenessRef = pkg.LivenessRef("session:" + read.SessionID)
	}
	if item.ProvenanceClass == "" {
		item.ProvenanceClass = pkg.ExplicitProvenanceClass
	}
	item.State = pkg.OpenState
	if item.Target == "" {
		// A matched store card keeps its own target (an operator-targeted card
		// from a manager-owned session stays on the operator board); a
		// record-only card defaults to the operator.
		item.Target = pkg.OperatorTarget
	}
	if question.Text != "" || item.Payload == "" {
		item.Payload = pkg.Payload(question.Text)
	}
	applyRecordMechanism(item, question)
	if len(item.Options) == 0 && len(question.Options) > 0 {
		options := make(pkg.AnswerOptions, 0, len(question.Options))
		for _, label := range question.Options {
			options = append(options, pkg.AnswerOption{Label: label})
		}
		item.Options = options
	}
}

// applyRecordMechanism sets the answer mechanism and interrupt class from the
// question kind: a permission prompt is a verdict, anything else a message.
func applyRecordMechanism(item *pkg.Item, question *pkg.SessionRecordQuestion) {
	if question.Kind == pkg.PermissionSessionRecordQuestionKind {
		item.AnswerMechanism = pkg.PermissionAnswerMechanism
		if item.InterruptClass == "" {
			item.InterruptClass = pkg.InterruptClass("approve")
		}
		return
	}
	item.AnswerMechanism = pkg.MessageAnswerMechanism
	if item.InterruptClass == "" {
		item.InterruptClass = pkg.InterruptClass("pick")
	}
}

// applyRecordTiming fills the arrival and ask timestamps from the question's
// open time (or the record's observed time) when the card carries none.
func applyRecordTiming(
	item *pkg.Item,
	read pkg.SessionRecordRead,
	question *pkg.SessionRecordQuestion,
) {
	if item.CreatedAt.Time().IsZero() {
		openedAt := read.ObservedAt
		if question.OpenedAt != nil {
			openedAt = *question.OpenedAt
		}
		item.CreatedAt = openedAt
		if item.FirstSeenAt == nil {
			firstSeen := openedAt
			item.FirstSeenAt = &firstSeen
		}
	}
	if item.AskedAt == nil && question.OpenedAt != nil {
		askedAt := *question.OpenedAt
		item.AskedAt = &askedAt
	}
}
