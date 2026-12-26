// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"

	"github.com/bborbe/errors"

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
// ⚠️ A card exists iff a record shows an open question routed to the operator
// (R9, R16): a closed question has no card, and a question routed to a manager
// stays on that manager's feed. Every attention-store item that stands for a
// session question (a hook-ingested card, or any card carrying a question id)
// is replaced by its record's card, so the two id sets cannot disagree. A plain
// item with no session — a cron card — is kept unchanged.
func recordBoardItems(
	ctx context.Context,
	items pkg.Items,
	records pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) (pkg.Items, map[pkg.ItemID]recordCardInfo, error) {
	all, err := records.List(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "list session records failed")
	}
	plain := make(pkg.Items, 0, len(items))
	questionCards := make([]pkg.Item, 0, len(items))
	for _, item := range items {
		if isSessionQuestionCard(item) {
			questionCards = append(questionCards, item)
			continue
		}
		plain = append(plain, item)
	}
	out := make(pkg.Items, 0, len(plain)+len(all))
	out = append(out, plain...)
	cards := make(map[pkg.ItemID]recordCardInfo, len(all))
	for _, record := range all {
		read := projector.Project(record)
		question := read.Question
		if question == nil || !question.IsOpen() || !record.RoutesToOperator() {
			continue
		}
		match := matchRecordQuestion(questionCards, question.ID)
		item := recordBoardItem(read, match)
		if item.ItemID == "" {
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
	item.Target = pkg.OperatorTarget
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
