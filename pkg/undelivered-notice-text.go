// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// This file renders the undelivered-answer notice from its members.

import (
	"fmt"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
)

// undeliveredNoticeListLimit caps how many members the notice context names.
const undeliveredNoticeListLimit = 10

// undeliveredMemberOf builds the notice entry for one card.
func undeliveredMemberOf(
	item Item,
	stage UndeliveredStage,
	reason CloseReason,
	lastRefusal string,
	closesAt libtime.DateTime,
) UndeliveredMember {
	return UndeliveredMember{
		ItemID:      item.ItemID,
		Stage:       stage,
		SessionID:   itemSessionIDOf(item),
		Question:    shortNoticeQuestion(item.Payload.String()),
		Reason:      reason,
		LastRefusal: lastRefusal,
		ClosesAt:    closesAt,
	}
}

// undeliveredGroupPayload renders the notice's one-line message. A single
// member reads as a notice about that one answer.
func undeliveredGroupPayload(members UndeliveredMembers) Payload {
	if len(members) == 1 {
		member := members[0]
		if member.Stage == KeptUndeliveredStage {
			return Payload(keptAnswerNoticePayload(member.SessionID, member.Question))
		}
		return Payload(undeliveredNoticePayload(
			member.SessionID, member.Question, member.LastRefusal,
		))
	}
	kept, lost := members.Count(KeptUndeliveredStage), members.Count(LostUndeliveredStage)
	split := fmt.Sprintf("(%d kept, %d lost)", kept, lost)
	switch {
	case lost == 0:
		return Payload(fmt.Sprintf(
			"Answer kept for %d questions %s — their sessions ended before delivery; "+
				"your answers are kept and will be delivered when the sessions start again",
			kept, split,
		))
	case kept == 0:
		return Payload(fmt.Sprintf(
			"Answer not delivered for %d questions %s — your answers did not arrive; "+
				"give them again if the sessions still need them",
			lost, split,
		))
	default:
		return Payload(fmt.Sprintf(
			"Answer kept for %d of %d questions %s — the kept answers will be delivered "+
				"when their sessions start again; the lost ones did not arrive, "+
				"give them again if the sessions still need them",
			kept, len(members), split,
		))
	}
}

// undeliveredGroupContext renders the notice's background. Several members
// become a list; it never carries an answer.
func undeliveredGroupContext(members UndeliveredMembers) ItemContext {
	if len(members) == 1 {
		member := members[0]
		if member.Stage == KeptUndeliveredStage {
			return ItemContext(keptAnswerNoticeContext(
				member.SessionID, member.ItemID, member.Reason, member.LastRefusal, member.ClosesAt,
			))
		}
		return ItemContext(undeliveredNoticeContext(
			member.SessionID, member.ItemID, member.Reason, member.LastRefusal,
		))
	}
	var text strings.Builder
	text.WriteString("A kept answer is delivered when its session starts again; " +
		"if the session does not come back, its card closes and the answer is lost.")
	for i, member := range members {
		if i == undeliveredNoticeListLimit {
			fmt.Fprintf(&text, "\n- and %d more", len(members)-i)
			break
		}
		closes := "closes at"
		if member.Stage == LostUndeliveredStage {
			closes = "closed at"
		}
		fmt.Fprintf(&text, "\n- session %s: %s — %s, %s %s",
			shortID(member.SessionID), member.Question, member.Stage, closes,
			member.ClosesAt.Time().UTC().Format(time.RFC3339),
		)
	}
	return ItemContext(text.String())
}
