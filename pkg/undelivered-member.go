// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	libtime "github.com/bborbe/time"
)

// UndeliveredStage is where one undelivered answer stands on the grouped notice.
type UndeliveredStage string

const (
	// KeptUndeliveredStage is an answer still kept for its ended session: the
	// card is open and the answer is delivered when the session starts again.
	KeptUndeliveredStage UndeliveredStage = "kept"
	// LostUndeliveredStage is an answer that did not arrive: its card closed.
	LostUndeliveredStage UndeliveredStage = "lost"
)

// String returns the stage as a string.
func (u UndeliveredStage) String() string {
	return string(u)
}

// UndeliveredMember is one undelivered answer the grouped notice reports.
//
// ⚠️ It carries what the notice text needs, so a membership change renders the
// text again without reading every member's card. It never carries the answer.
type UndeliveredMember struct {
	// ItemID is the card whose answer did not reach its session.
	ItemID ItemID `json:"item_id"`
	// Stage is whether the answer is still kept or lost.
	Stage UndeliveredStage `json:"stage"`
	// SessionID is the asking session.
	SessionID string `json:"session_id"`
	// Question is the question in short.
	Question string `json:"question"`
	// Reason is why the question counts as ended.
	Reason CloseReason `json:"reason,omitempty"`
	// LastRefusal is the last delivery refusal that held the answer.
	LastRefusal string `json:"last_refusal,omitempty"`
	// ClosesAt is when a kept card closes, or when a lost one closed.
	ClosesAt libtime.DateTime `json:"closes_at"`
}

// UndeliveredMembers is a collection of UndeliveredMember.
type UndeliveredMembers []UndeliveredMember

// Index returns the position of the member for the given card, or -1.
func (u UndeliveredMembers) Index(itemID ItemID) int {
	for i, member := range u {
		if member.ItemID == itemID {
			return i
		}
	}
	return -1
}

// With returns a copy holding member: in place of the card's previous entry, or
// at the end when the card has none.
func (u UndeliveredMembers) With(member UndeliveredMember) UndeliveredMembers {
	result := append(make(UndeliveredMembers, 0, len(u)+1), u...)
	if index := u.Index(member.ItemID); index >= 0 {
		result[index] = member
		return result
	}
	return append(result, member)
}

// Without returns a copy that does not hold the given card.
func (u UndeliveredMembers) Without(itemID ItemID) UndeliveredMembers {
	result := make(UndeliveredMembers, 0, len(u))
	for _, member := range u {
		if member.ItemID != itemID {
			result = append(result, member)
		}
	}
	return result
}

// Count returns how many members are in the given stage.
func (u UndeliveredMembers) Count(stage UndeliveredStage) int {
	count := 0
	for _, member := range u {
		if member.Stage == stage {
			count++
		}
	}
	return count
}
