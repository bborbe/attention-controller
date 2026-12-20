// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

func (a *attentionStore) updateExistingIfLive(
	ctx context.Context,
	tx libkv.Tx,
	request PushRequest,
	createdAt libtime.DateTime,
	target Target,
	reason RoutingReason,
	escalateAt *libtime.DateTime,
) (*Item, error) {
	existing, err := a.findOpenByDedupKey(ctx, tx, request)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "find by dedup key failed")
	}
	if existing == nil {
		return nil, nil
	}
	// ⚠️ A HELD card is not a blank open ask. It carries an answer awaiting
	// delivery, so collapsing a re-push onto it would overwrite the payload the
	// answer was given for — the re-raise would be read as answering the NEW ask.
	// The schema's rule is that a re-raise after an answer is a NEW row; a held
	// card is answered, so it takes the same rule. Measured 2026-12-12 in
	// cmd/approve-run's re-run spec: a changed-reason re-post collapsed onto the
	// held card and the helper executed the OLD answer.
	if heldCard(*existing) {
		return nil, nil
	}
	existing.Payload = request.Payload
	existing.Context = request.Context
	existing.Options = request.Options
	existing.InterruptClass = request.InterruptClass
	existing.ProvenanceClass = request.ProvenanceClass
	// ⚠️ These five complete the re-push, and their absence was a real half-
	// conversion: a dedup re-push that the Decision Record rule rewrites from a
	// pick to an ack set InterruptClass=ack and Options=nil but left the stored
	// item's AnswerMechanism=message, Questions and Risk behind — an ack card
	// still answerable through the old routing. A re-push reflects the latest
	// declaration, so every mutable field the create path sets from the request
	// is refreshed here too. See applyDecisionRecordRule.
	// ⚠️ The producer kind is RAISE-ONLY, for the same reason the target below
	// is: a manager's closer is the operator's to settle, and a later re-push —
	// a replay, or a ledger read that failed — must not demote it back to
	// `session`, because Answer and Close reclassify from the stored kind and a
	// lower arm could then settle a card the operator owns.
	if existing.ProducerKind != ManagerProducerKind || request.ProducerKind == ManagerProducerKind {
		existing.ProducerKind = request.ProducerKind
	}
	existing.Risk = request.Risk
	existing.AnswerMechanism = request.AnswerMechanism
	existing.AnswerCardinality = request.AnswerCardinality
	existing.Questions = request.Questions
	// ⚠️ Same rule: a re-push that drops `ask_tool` must not leave a stale one
	// behind. The menu arm keys on it, so a stale `AskUserQuestion` on a card
	// re-declared as a closer would send it back to the arm that can never carry
	// it.
	existing.AskTool = request.AskTool
	// A suppressed re-push is a re-ask of the same question, and this block
	// already resets CreatedAt to now for exactly that reason — so the ask time
	// follows the same rule, including the case where the re-push carries none
	// (the field returns to absent rather than keeping a stale instant from the
	// previous push).
	existing.AskedAt = askedAtOrNil(request.AskedAt)
	// ⚠️ FIRST-SEEN IS FIRST-WRITE-WINS, and the PRIOR CreatedAt must be read
	// before the rewrite below. A row written before the field existed carries no
	// FirstSeenAt; filling it from the value CreatedAt is about to lose freezes
	// that card where it already sits. Leaving it nil would instead let the
	// re-push move it to the bottom on the first tick after deploy — the exact
	// symptom the field exists to remove, on the whole legacy population at once.
	//
	// ⚠️ `prior` is a copy on purpose: `&existing.CreatedAt` would point at the
	// NEW value once the next line runs.
	if existing.FirstSeenAt == nil {
		prior := existing.CreatedAt
		existing.FirstSeenAt = &prior
	}
	existing.CreatedAt = createdAt
	// ⚠️ FIRST-WRITE-WINS. The worker mode is fixed when the session was spawned,
	// so a re-push that disagrees is not a newer fact — it is a producer that
	// lost the resolution. Overwriting would relabel a headless card as
	// interactive and change which answers it admits.
	if existing.WorkerMode == "" {
		existing.WorkerMode = request.WorkerMode
	}
	// ⚠️ FIRST-WRITE-WINS, for the same reason as WorkerMode: the question id is
	// the card's identity, and a re-push that disagreed would re-point the card at
	// a different question. A creation that could not resolve the record may leave
	// it empty, so a later re-push is allowed to fill it — but never to replace it.
	if existing.QuestionID == "" {
		existing.QuestionID = request.QuestionID
	}
	// ⚠️ ROUTING IS REFRESHED HERE TOO, and the raise-only guard is the point.
	// A dedup re-push reflects the latest declaration, so `operator_only` set on
	// a later push must move the card to the operator — before this, it was
	// honoured only on first creation. But a re-push must never move a target
	// DOWN: escalation may already have carried the card up a tier, and
	// recomputing the structural owner would silently undo that (the schema's
	// "nothing descends"). Same rank takes the fresh deadline, because a
	// suppressed re-push re-asks the question and re-arms its window.
	if targetRank(existing.Target) <= targetRank(target) {
		existing.Target = target
		// ⚠️ The reason follows the target it explains. Writing the target without
		// its reason would leave the stored pair describing two different
		// decisions, which is worse than an absent reason.
		existing.RoutingReason = reason
		existing.EscalateAt = escalateAt
	}
	// ⚠️ After CreatedAt, never before: a re-push without a deadline re-arms the
	// default from the NEW created_at. Copying the request's nil straight in would
	// clear the stored default and leave the row with no expiry at all.
	expiresAt, defaulted := expiresAtOrDefault(request.ExpiresAt, existing.CreatedAt)
	existing.ExpiresAt = expiresAt
	// The provenance of the deadline follows the push that last wrote it, exactly
	// as the deadline itself does: a producer that switches to declaring its own
	// TTL stops being renewable, and one that drops back to the default starts.
	existing.ExpiresAtDefaulted = defaulted
	if err := a.putItem(ctx, tx, *existing); err != nil {
		return nil, errors.Wrap(ctx, err, "update existing item failed")
	}
	return existing, nil
}

// findOpenByDedupKey returns the open item sharing this producer and dedup
// key, or nil when none exists.
//
// ⚠️ It is a POINT READ of the dedup index, and the walk it replaces was the
// dominant cost of a push: it decoded every stored item on every push,
// including the create path's, because `updateExistingIfLive` runs before the
// row is created. Its early-out never worked either — the guard returned nil,
// and a nil return from a `Map` callback CONTINUES the walk, so the scan ran
// to the end of the bucket whether or not it matched on the first row.
//
// ⚠️ The state guard is gone, and its absence is safe rather than lost: the
// index admits open items only (`openIndexWorthy`), so every entry it can
// return is one suppression may legitimately collapse onto. The producer and
// dedup-key guards are gone for the same reason — they are the index's key.
//
// ⚠️ `nil, nil` on absence is the contract `updateExistingIfLive` already
// relies on ("no suppression applied, create a new row"), and `isNotFound` is
// what turns both the absent-key and the never-created-bucket case into it.
func (a *attentionStore) findOpenByDedupKey(
	ctx context.Context,
	tx libkv.Tx,
	request PushRequest,
) (*Item, error) {
	item, err := a.dedupIndex.Get(
		ctx,
		tx,
		dedupIndexKeyOf(request.ProducerID, request.DedupKey),
	)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrap(ctx, err, "get dedup index entry failed")
	}
	return item, nil
}
