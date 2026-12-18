// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"strings"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// reapOrphanedParkCards closes every open park card whose session is no longer
// live.
//
// ⚠️ This is the only exit a `park:<sid8>` card has besides expiry that does not
// depend on the session coming back. The retract leg (`managerObserveRetracts`)
// is scoped to the sessions a manager still tracks, and `liveManagers()` only
// iterates LIVE managers — so a manager that died while parked is never
// iterated again and its card is never retracted. Measured 2026-12-10 on
// `park:98ebb7f4`: the fleet manager exited, the card had no pane to jump to,
// the store refused every arm's close, and the operator had no control on it
// for the length of the expiry window.
//
// ⚠️ It closes with the EMPTY arm, which is the producer-retract the store
// already permits (`managerParkCardArmClose` requires a non-empty arm). That
// keeps the card's own rule intact: an operator's board answer still cannot
// release a prompt in another session's pane, so the store still refuses one.
//
// ⚠️ It lives in its own file, not in manager-wake-job.go: that file sits at the
// repo's 2000-line revive limit, and adding the reaper there pushed it over
// (measured 2026-12-10, `file-length-limit` in CI).
func (p *wakePass) reapOrphanedParkCards() {
	if p.job.liveness == nil {
		return
	}
	for _, item := range p.items {
		if !orphanedParkCard(item) {
			continue
		}
		session := sessionIDFromRef(string(item.LivenessRef))
		if session == "" {
			// ⚠️ No session is NOT a dead session. IsSessionLive("") answers
			// false, so reading an unparsable card as gone would close a card
			// whose session may be alive — the one outcome worse than leaving it.
			// Push validates the ref, so this is unreachable for an item written
			// through this store today; it is the guard for an item written
			// before that validation, or by a writer that does not share it.
			glog.V(2).Infof(
				"job=manager-wake action=orphan_park_skipped key=%s reason=no_session",
				item.DedupKey,
			)
			continue
		}
		if p.job.liveness.IsLive(p.ctx, session) {
			continue
		}
		p.closeOrphanedPark(session, item)
	}
}

// orphanedParkCard reports whether item is an open manager park card. It is the
// ONE definition of that shape: `managerParkCardArmClose` reads it too, adding
// only the arm, so the store's refusal and the reaper's target cannot drift.
//
// ⚠️ It matches BOTH shapes. A question park posts a `message` card so the board
// can answer it, but a close or an orphan reaping still has to reach it: the
// reaper is the only exit for a card whose session died while parked, and a
// `message`-only exclusion would leave that card on the board until its 24 h
// expiry. The shape is the `park:` key on a cron producer, and either the `ack`
// mechanism or an `ask_tool` that makes the card a real question — a message
// card with neither is some other producer's card that merely shares the key
// prefix, and it keeps closing.
func orphanedParkCard(item Item) bool {
	return parkCardShape(item) &&
		item.AnsweredAt == nil &&
		(item.AnswerMechanism == AckAnswerMechanism || item.AskTool == AskUserQuestionTool)
}

// parkCardShape is the shared shape of a manager park card: an open card with a
// park: dedup key on a cron producer. orphanedParkCard adds the unanswered
// requirement and heldParkCard adds the answered (held) one, so the two reapers
// cannot drift apart on what a park card is.
func parkCardShape(item Item) bool {
	return item.State == OpenState &&
		item.ProducerKind == CronProducerKind &&
		strings.HasPrefix(string(item.DedupKey), managerParkDedupPrefix)
}

// closeOrphanedPark retires one reaped card, logging the outcome at the same
// verbosity the retract leg uses.
func (p *wakePass) closeOrphanedPark(session string, item Item) {
	closed, err := p.job.store.CloseIfOpen(p.ctx, item.ItemID)
	if err != nil {
		glog.Warningf(
			"job=manager-wake action=orphan_park_reap_error session=%s key=%s error=%v",
			session, item.DedupKey, err,
		)
		return
	}
	if !closed {
		glog.V(2).Infof(
			"job=manager-wake action=orphan_park_already_closed session=%s key=%s",
			session, item.DedupKey,
		)
		return
	}
	glog.V(2).Infof(
		"job=manager-wake action=orphan_park_reaped session=%s key=%s", session, item.DedupKey,
	)
}

// managerWakeCloseArm is the arm the wake job names when it must retire a HELD
// park card (open with an answer recorded). The arm-less CloseIfOpen is refused
// for a held card (ErrHeldCardCloseNeedsArm); the store still refuses an
// arm-named close until a delivery arm has attempted the answer
// (ErrHeldCardNeverAttempted), so this can only retire an answer an arm already
// looked at.
const managerWakeCloseArm = "manager-wake"

// closeParkCard retires one park card the tracker no longer needs. A held card
// — open with an answer recorded — is refused by the arm-less CloseIfOpen
// (ErrHeldCardCloseNeedsArm), so it is closed with the wake job's arm instead.
// The store still refuses that close while no delivery arm has looked at the
// answer (ErrHeldCardNeverAttempted), so an untried answer is never abandoned.
// A card another closer retired first reads as already closed, not an error.
func (p *wakePass) closeParkCard(itemID ItemID) (bool, error) {
	closed, err := p.job.store.CloseIfOpen(p.ctx, itemID)
	if err == nil || !errors.Is(err, ErrHeldCardCloseNeedsArm) {
		return closed, err
	}
	_, closeErr := p.job.store.Close(p.ctx, itemID, managerWakeCloseArm, nil)
	if closeErr != nil {
		if errors.Is(closeErr, ErrIllegalTransition) {
			return false, nil
		}
		return false, closeErr
	}
	return true, nil
}

// reapExpiredHeldParkCards retires a held park card whose delivery attempt is
// ExpiredOutcome — the arm found the park gone and the answer can never be
// delivered (see ExpiredOutcome). Such a card otherwise stays open until its
// 24 h expiry: the retract leg only reaches a session a live manager tracks as
// no longer parked, and the orphan reaper only targets unanswered cards.
// Measured 2026-12-17: park:4adb7867 stayed open for 11 h after the operator's
// answer, failing the SC1 suppression probe.
func (p *wakePass) reapExpiredHeldParkCards() {
	var held Items
	for _, item := range p.items {
		if heldParkCard(item) {
			held = append(held, item)
		}
	}
	if len(held) == 0 {
		return
	}
	reports, err := p.job.store.DeliveryReports(p.ctx, held)
	if err != nil {
		glog.Warningf("job=manager-wake action=held_park_attempts_error error=%v", err)
		return
	}
	for _, item := range held {
		report, ok := reports[item.ItemID]
		if !ok || report.Status != ExpiredStatus {
			continue
		}
		closed, closeErr := p.closeParkCard(item.ItemID)
		if closeErr != nil {
			glog.Warningf(
				"job=manager-wake action=held_park_reap_error key=%s error=%v",
				item.DedupKey, closeErr,
			)
			continue
		}
		if closed {
			glog.V(2).Infof(
				"job=manager-wake action=held_park_reaped key=%s", item.DedupKey,
			)
		}
	}
}

// heldParkCard reports whether item is an open park card holding an undelivered
// answer: the shared park-card shape with answered_at set.
func heldParkCard(item Item) bool {
	return parkCardShape(item) && item.AnsweredAt != nil
}
