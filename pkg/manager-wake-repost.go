// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"time"

	libtime "github.com/bborbe/time"
)

// managerRepostExpiry bounds a re-presented card: an unanswered re-post must not
// stay on the board forever.
const managerRepostExpiry = 24 * time.Hour

// managerRepostInterruptClass is the interrupt class a re-post declares. It
// matches the unforwarded-closer scanner's own re-presentation.
const managerRepostInterruptClass InterruptClass = "pick"

// managerRepostPushRequest renders a re-post as a store push that passes
// PushRequest.Validate.
//
// ⚠️ The obvious six-field form is REJECTED and the arm would silently never
// post a card, so every field Validate names is filled: ProducerKind is a real
// kind, ProvenanceClass and Risk a real class, and the liveness ref is
// `session:<worker>` — never a bare `owner:` with nothing after the colon.
func managerRepostPushRequest(
	request ManagerRepostRequest,
	now libtime.DateTime,
) PushRequest {
	expiresAt := now.Add(libtime.Duration(managerRepostExpiry))
	return PushRequest{
		ProducerID:        ProducerID(request.ProducerID),
		ProducerKind:      CronProducerKind,
		ProvenanceClass:   managerRepostProvenance(request),
		LivenessRef:       LivenessRef("session:" + request.ProducerID),
		DedupKey:          request.DedupKey,
		InterruptClass:    managerRepostInterruptClass,
		Risk:              DecisionRisk,
		Payload:           request.Payload,
		AnswerMechanism:   request.AnswerMechanism,
		Options:           request.Options,
		AskTool:           request.AskTool,
		AnswerCardinality: request.Cardinality,
		QuestionID:        request.QuestionID,
		ExpiresAt:         &expiresAt,
	}
}

// managerRepostProvenance is the provenance class the re-post declares.
//
// ⚠️ An answerable park card MUST declare `hook`. `MenuQuestionsOf` refuses any
// item whose ProvenanceClass is not `hook`, so an `explicit` question card would
// render its options and then never be picked up by the arm that types the
// answer into the pane — buttons that accept a click and do nothing. The park's
// pending call came from a harness hook record, so `hook` is also the honest
// class. An ack card keeps `explicit`: it is a re-presentation, not a hook event.
func managerRepostProvenance(request ManagerRepostRequest) ProvenanceClass {
	if request.AskTool != "" {
		return HookProvenanceClass
	}
	return ExplicitProvenanceClass
}

// managerParkCardArmClose reports whether a close naming answeredBy would retire
// an open manager park card. Only the wake job's re-post produces `park:` keys,
// and it produces them as a cron producer; the producer kind keeps a session
// that happens to choose a `park:` dedup key out of this rule. Both shapes are
// held: a `message` park card is answered, never closed — an arm-caused close
// writes a `park:` row that `managerAnswerSuppresses` reads as "this park is
// answered", so a close would silence a live gate exactly as it does on an `ack`
// card.
//
// ⚠️ The shape itself lives in orphanedParkCard, shared with the reaper: the two
// differ ONLY in the arm, and a second copy of the predicate would let the
// reaper's idea of "a park card" drift from the store's.
func managerParkCardArmClose(item *Item, answeredBy string) bool {
	return answeredBy != "" && orphanedParkCard(*item)
}

// managerParkDedupPrefix is the dedup-key prefix of every manager park card.
const managerParkDedupPrefix = "park:"
