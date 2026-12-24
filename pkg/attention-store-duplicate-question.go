// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file holds the duplicate-question close: when one card for a question
// is answered, every other open card standing for the same question is closed
// as a duplicate of that answer. It lives beside attention-store-impl.go rather
// than inside it because that file sits at the repository's 2000-line ceiling.

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/validation"
)

// dismissedQuestionCard reports whether the card was dismissed rather than
// answered: a `hidden` answer (handled elsewhere, delivers nothing) or a hide
// stamp. A dismissal carries no answer.
func dismissedQuestionCard(item Item) bool {
	if item.HiddenAt != nil {
		return true
	}
	return item.Answer != nil && item.Answer.Kind == HiddenAnswerKind
}

// countsAsQuestionAnswer reports whether the card holds the question's answer:
// an answer that carries a delivery — a `skip` counts, it is a decline the
// session should get — and never a dismissal.
func countsAsQuestionAnswer(item Item) bool {
	if item.AnsweredAt == nil || dismissedQuestionCard(item) {
		return false
	}
	return answerCarriesDelivery(item)
}

// duplicateScan is one pass over the live index for twins of an answered
// question: the unanswered twins to close, and the twin that already holds the
// question's answer (if any) with the answer text that counts.
type duplicateScan struct {
	unansweredTwins   []Item
	answeredElsewhere bool
	twinAnswer        string
}

// classify records one candidate item's place in the duplicate scan.
func (s *duplicateScan) classify(answered Item, item Item) {
	if item.ItemID == answered.ItemID ||
		item.State == ClosedState ||
		item.QuestionID == "" ||
		item.QuestionID != answered.QuestionID {
		return
	}
	// ⚠️ A dismissed twin (hidden answer or hidden_at) is ignored in both
	// directions and stays as it is.
	if dismissedQuestionCard(item) {
		return
	}
	if countsAsQuestionAnswer(item) {
		if !s.answeredElsewhere {
			s.answeredElsewhere = true
			// deliveryText renders every answer shape: a single answer (including
			// a multi-pick `values`), a multi-question `answers` list, or a skip.
			s.twinAnswer, _ = deliveryText(item)
		}
		return
	}
	// A recorded answer that carries no delivery and is not a dismissal is not
	// the question's answer either; leave it alone.
	if item.AnsweredAt != nil {
		return
	}
	if item.State == OpenState {
		s.unansweredTwins = append(s.unansweredTwins, item)
	}
}

// closeDuplicateQuestionCards settles the twin cards of an answered question.
//
// ⚠️ One AskUserQuestion can produce two answerable cards — a park card
// (`park:<sid8>`) and the hook card — and both carry the question's stable id.
// The operator can answer both before either delivery lands, and the second
// card then reads the closed menu (`pane N shows no open menu`) and reports a
// failure after the twin already delivered the answer (measured 2026-12-23 on
// one park card and one hook card for the same question). Closing the twin when
// the answer is recorded leaves exactly one answerable card for the question
// and makes a second delivery impossible.
//
// ⚠️ Only an answer that carries a delivery closes a twin or counts as the
// question's answer. A dismissal — a `hidden` answer or a hide stamp — carries
// no answer: it closes nothing, counts for nothing, and is ignored on a twin in
// both directions, staying as it is. Otherwise dismissing one of two cards
// would close the other and leave the question unanswerable, and a dismissed
// twin would make a real answer on the other card look answered elsewhere.
//
// ⚠️ A twin that already holds an answer keeps it: a recorded answer is never
// dropped and a question never gets two deliveries. It is returned as
// answeredElsewhere=true together with the answer text that counts, so the
// caller closes the newly answered card instead of starting its delivery and
// tells the operator which answer is used. Every unanswered open twin is closed
// as a duplicate of the delivered answer, with no delivery attempt recorded and
// no lost-answer candidate counted — nothing was attempted on it and its answer
// (if any) is the same answer the surviving card carries.
func (a *attentionStore) closeDuplicateQuestionCards(
	ctx context.Context,
	tx libkv.Tx,
	answered Item,
	now libtime.DateTime,
) (bool, string, error) {
	if answered.QuestionID == "" || !answerCarriesDelivery(answered) {
		return false, "", nil
	}
	scan := &duplicateScan{}
	err := a.liveIndex.Map(ctx, tx, func(
		_ context.Context,
		key string,
		item Item,
	) error {
		if key != liveIndexMarkerKey {
			scan.classify(answered, item)
		}
		return nil
	})
	if err != nil {
		return false, "", errors.Wrap(
			ctx, err, "scan live index for duplicate question cards failed",
		)
	}
	for i := range scan.unansweredTwins {
		duplicate := scan.unansweredTwins[i]
		duplicate.State = ClosedState
		duplicate.ClosedAt = &now
		duplicate.CloseReason = DuplicateDeliveredCloseReason
		if err := a.putItem(ctx, tx, duplicate); err != nil {
			return false, "", errors.Wrap(ctx, err, "close duplicate question card failed")
		}
		if err := a.cancelPendingDelivery(ctx, tx, duplicate.ItemID); err != nil {
			return false, "", errors.Wrap(
				ctx, err, "cancel duplicate pending delivery failed",
			)
		}
	}
	return scan.answeredElsewhere, scan.twinAnswer, nil
}

// closeDuplicateAnsweredItem closes the newly answered card when a twin already
// holds the question's answer: the recorded answer stays on the closed card,
// the duplicate reason is visible on it, and no delivery is started.
func (a *attentionStore) closeDuplicateAnsweredItem(
	ctx context.Context,
	tx libkv.Tx,
	item *Item,
	now libtime.DateTime,
) error {
	item.State = ClosedState
	item.ClosedAt = &now
	item.CloseReason = DuplicateDeliveredCloseReason
	if err := a.putItem(ctx, tx, *item); err != nil {
		return errors.Wrap(ctx, err, "close duplicate answered card failed")
	}
	if err := a.cancelPendingDelivery(ctx, tx, item.ItemID); err != nil {
		return errors.Wrap(ctx, err, "cancel duplicate answered pending delivery failed")
	}
	// A kept-answer notice on the losing twin warned of a loss that did not
	// happen — the question's answer was delivered by the other card — so it
	// closes with the twin.
	if err := a.closeKeptAnswerNotice(ctx, tx, item.ItemID, now); err != nil {
		return err
	}
	return nil
}

// BindQuestionID stamps the question's stable id on an open card that was
// created without one because the session record lagged at creation.
//
// ⚠️ First-write-wins and narrow, like BindGate: only an open card with an
// empty question id is touched. A card that already carries an id or is closed
// is a no-op that returns (nil, nil), so a late bind can never re-point a card
// at another question.
func (a *attentionStore) BindQuestionID(
	ctx context.Context,
	itemID ItemID,
	questionID string,
) (*Item, error) {
	if questionID == "" {
		return nil, errors.Wrapf(ctx, validation.Error, "question id is required")
	}
	defer a.historyPage.invalidate()
	var result *Item
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		item, err := a.store.Get(ctx, tx, itemID.String())
		if err != nil {
			if isNotFound(err) {
				return errors.Wrapf(ctx, ErrItemNotFound, "item %s not found", itemID)
			}
			return errors.Wrap(ctx, err, "get item failed")
		}
		if item.State != OpenState || item.QuestionID != "" {
			return nil
		}
		item.QuestionID = questionID
		if err := a.putItem(ctx, tx, *item); err != nil {
			return errors.Wrap(ctx, err, "update item failed")
		}
		result = item
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "bind question id failed")
	}
	return result, nil
}
