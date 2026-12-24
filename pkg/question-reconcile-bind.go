// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the reconciler's late question-id bind: an open card created
// with an empty question id because the session record lagged gets the id once
// the record names its question. It is a separate file so the reconciler's
// close decision stays one readable table.

import (
	"context"
	"strings"

	"github.com/golang/glog"
)

// parkCardQuestionMarker is the text the manager-wake park card puts before the
// pending question, so the card's payload can be matched against the session
// record's open question text.
const parkCardQuestionMarker = "\n\nQuestion: "

// bindQuestionID fills an open card's empty question id from the session record
// once the record names the card's question, and reports whether it bound one.
//
// ⚠️ Only a proved match binds: the record must be the card's own session, name
// one open question, and the card must not predate that question. A hook card
// matches on its own dedup key being the record's question id; a park card
// matches on the question text its payload names (or, when the prompt was cut,
// on the prefix and only while the session has had no earlier question). A card
// whose question cannot be proved is left empty — an unmatched card never joins
// another card's question, so no duplicate close can retire a card of a
// different question.
func (j *questionReconcileJob) bindQuestionID(ctx context.Context, item Item) bool {
	questionID, ok := j.recordQuestionIDFor(ctx, item)
	if !ok {
		return false
	}
	if _, err := j.store.BindQuestionID(ctx, item.ItemID, questionID); err != nil {
		glog.Errorf(
			"job=%s action=bind_question_error item=%s error=%v",
			questionReconcileJobName, item.ItemID, err,
		)
		return false
	}
	glog.V(2).Infof(
		"job=%s action=bind_question item=%s question=%s",
		questionReconcileJobName, item.ItemID, questionID,
	)
	return true
}

// recordQuestionIDFor resolves the card's question id from the session record's
// open question, returning ok=false when the record is absent, has no open
// question, belongs to another session, or names a question this card cannot be
// proved to stand for.
func (j *questionReconcileJob) recordQuestionIDFor(
	ctx context.Context,
	item Item,
) (string, bool) {
	if j.records == nil {
		return "", false
	}
	record, found, err := j.records.Get(ctx, string(item.ProducerID))
	if err != nil {
		glog.Errorf(
			"job=%s action=read_record_error item=%s session=%s error=%v",
			questionReconcileJobName, item.ItemID, item.ProducerID, err,
		)
		return "", false
	}
	if !found || record.Question == nil || !record.Question.IsOpen() ||
		record.Question.ID == "" {
		return "", false
	}
	// ⚠️ Same session only: a record for another session proves nothing about
	// this card.
	if record.SessionID != string(item.ProducerID) {
		return "", false
	}
	// ⚠️ The card must not predate the open question: a card older than the open
	// question belongs to an earlier question — two questions starting with the
	// same words, or the same text asked again later. No opened_at means the
	// record cannot date the question, so nothing binds.
	if record.Question.OpenedAt == nil ||
		item.CreatedAt.Time().Before(record.Question.OpenedAt.Time()) {
		return "", false
	}
	// A hook card's question id is the open line's item id, its own dedup key.
	if item.DedupKey != "" && record.Question.ID == string(item.DedupKey) {
		return record.Question.ID, true
	}
	text, ok := parkCardQuestionText(item)
	if !ok {
		return "", false
	}
	if record.Question.Text == text {
		return record.Question.ID, true
	}
	// ⚠️ A cut prompt matches on its prefix only, and only while the session has
	// had no earlier question: with a closed question in the record more than one
	// question could match the prefix, so the bind is refused.
	if record.Closed != nil && record.Closed.QuestionID != "" {
		return "", false
	}
	if trimmed, cut := strings.CutSuffix(text, "…"); cut && trimmed != "" &&
		strings.HasPrefix(record.Question.Text, trimmed) {
		return record.Question.ID, true
	}
	return "", false
}

// parkCardQuestionText extracts the question text a park card's payload names.
// Only a park card carries the marker; any other card returns ok=false.
func parkCardQuestionText(item Item) (string, bool) {
	if !strings.HasPrefix(string(item.DedupKey), managerParkDedupPrefix) {
		return "", false
	}
	_, text, found := strings.Cut(string(item.Payload), parkCardQuestionMarker)
	if !found || text == "" {
		return "", false
	}
	return text, true
}
