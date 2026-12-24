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
// ⚠️ Only an exact match binds: the hook card's question id is its own dedup
// key, and the park card's payload names the question text. A card whose
// question cannot be proved is left empty — an unmatched card never joins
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
// question, or names a question this card cannot be proved to stand for.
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
	// A hook card's question id is the open line's item id, its own dedup key.
	if item.DedupKey != "" && record.Question.ID == string(item.DedupKey) {
		return record.Question.ID, true
	}
	// A park card names the question text in its payload.
	if text, ok := parkCardQuestionText(item); ok &&
		parkQuestionTextMatches(record.Question.Text, text) {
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

// parkQuestionTextMatches reports whether the record's open question text is
// the text the card names. A park card's prompt is bounded by
// managerBoundPrompt and ends with an ellipsis when cut, so a truncated card
// text matches on its prefix.
func parkQuestionTextMatches(recordText, cardText string) bool {
	if recordText == "" || cardText == "" {
		return false
	}
	if recordText == cardText {
		return true
	}
	if trimmed, cut := strings.CutSuffix(cardText, "…"); cut && trimmed != "" {
		return strings.HasPrefix(recordText, trimmed)
	}
	return false
}
