// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang/glog"
)

const (
	// inboxTextLimit is the longest text the inbox types into a tab.
	inboxTextLimit = 2000
	// inboxAnswerExpiry is short on purpose. The delivery job asks again every few
	// seconds, so an answer that still waits is posted again, while one that was
	// withdrawn or replaced meanwhile is dropped by the inbox.
	inboxAnswerExpiry = 5 * time.Minute
	// inboxLineExpiry is for lines that are handed over once and not asked about
	// again.
	inboxLineExpiry = 6 * time.Hour
)

// TabCarrier is what the inbox carrier still needs from the pane carrier: finding a
// session's pane, and every optional interface its callers look for. One that is
// missing here is silently off for them.
type TabCarrier interface {
	PaneCarrierAndLocator
	DeliveryTargetDescriber
	PaneComposerObserver
	JoinedComposerReader
	sessionPaneResolver
	dtachFallbackLocator
	SetAnswerGuard(guard DeliveryAnswerGuard)
	// ParkedSession reports whether an interactive session is parked on this one,
	// which was continued under a new id.
	ParkedSession(ctx context.Context, sessionID string) ParkedSessionState
}

// NewInboxCarrier creates a carrier that hands every message to the session inbox of
// claude-wrapper, which delivers one at a time and proves it from the session's
// transcript.
//
// panes answers everything that is not a delivery. It types in one case only: when an
// interactive session is parked on the target. The terminal then belongs to one
// session and the transcript to another, which the inbox cannot follow. It does not
// type when the inbox cannot be reached: a message the inbox may have accepted would
// arrive twice.
func NewInboxCarrier(inbox SessionInbox, panes TabCarrier, sessions SessionEntryReader) PaneCarrierAndLocator {
	return &inboxCarrier{TabCarrier: panes, inbox: inbox, sessions: sessions}
}

// SessionEntryReader reads a session's registry entry.
type SessionEntryReader interface {
	SessionEntry(ctx context.Context, sessionID string) (SessionEntry, bool)
}

type inboxCarrier struct {
	TabCarrier
	inbox    SessionInbox
	sessions SessionEntryReader
	guard    DeliveryAnswerGuard
}

// SetAnswerGuard installs the guard that is asked before an answer is posted or typed.
func (c *inboxCarrier) SetAnswerGuard(guard DeliveryAnswerGuard) {
	c.guard = guard
	c.TabCarrier.SetAnswerGuard(guard)
}

// TypeIntoPane hands the message to the inbox. The name is the interface's.
//
// An answer and a slash command are ok once the session has them. Any other bare line
// (a wake, a gate message) is ok once the inbox has accepted it: nobody asks about it
// again, and the inbox keeps it across a restart.
func (c *inboxCarrier) TypeIntoPane(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	switch c.ParkedSession(ctx, delivery.SessionID) {
	case ParkedSessionFound:
		return c.TabCarrier.TypeIntoPane(ctx, delivery, text, bare)
	case ParkedSessionLookupFailed:
		return DeliveryRetry, "parked-session lookup failed for session " + shortID(delivery.SessionID) + " — retrying"
	}
	verdict, reason := c.deliver(ctx, delivery, text, bare)
	glog.V(2).Infof(
		"carrier=session-inbox item=%s session=%s inbox_item=%s verdict=%s reason=%q",
		delivery.StoreItemID, shortID(delivery.SessionID), delivery.InboxItemID, verdict, reason,
	)
	return verdict, reason
}

func (c *inboxCarrier) deliver(
	ctx context.Context,
	delivery *PaneDelivery,
	text string,
	bare bool,
) (DeliveryVerdict, string) {
	if entry, ok := c.sessions.SessionEntry(ctx, delivery.SessionID); !ok || entry.Entrypoint != "cli" {
		// Headless sessions keep their own arm, which also handles permissions and
		// resumes a session that has ended.
		return c.noTab(ctx, delivery)
	}
	message := SessionInboxMessage{Text: renderBoardAnswerLine(delivery, text, bare), ExpiresIn: inboxLineExpiry}
	needsProof := !bare || strings.HasPrefix(message.Text, "/")
	if !bare {
		if c.guard != nil && !c.guard.DeliveryAnswerStillWaiting(ctx, delivery) {
			return DeliveryBusy, "the answer no longer waits for delivery — no keystroke sent"
		}
		message.Text = inboxAnswerLine(delivery, text)
		message.AnswerID = inboxAnswerID(delivery)
		message.ExpiresIn = inboxAnswerExpiry
	} else if item, ok := c.earlier(ctx, delivery, message.Text); ok {
		return inboxVerdict(item, needsProof)
	}
	item, status, refusal, ok := c.inbox.Post(ctx, delivery.SessionID, message)
	if !ok {
		if bare {
			// The next attempt looks for the line before it posts again.
			delivery.PendingLine = message.Text
		}
		return DeliveryRetry, "wrapper unreachable — the session inbox did not confirm the message"
	}
	switch {
	case status >= 200 && status < 300:
		delivery.InboxItemID = item.ID
		return inboxVerdict(item, needsProof)
	case status == http.StatusNotFound, status == http.StatusGone:
		return c.noTab(ctx, delivery)
	case status == http.StatusBadRequest:
		return DeliveryRefuse, "the session inbox refused the message: " + refusal
	default:
		return DeliveryRetry, "the session inbox answered " + itoa(status) + " " + refusal
	}
}

// earlier returns the inbox item of an attempt that was not settled: by its id, or,
// when no response had arrived, by its text. An item that never reached the session
// does not count, the line is posted again.
func (c *inboxCarrier) earlier(
	ctx context.Context,
	delivery *PaneDelivery,
	line string,
) (SessionInboxItem, bool) {
	if delivery.InboxItemID == "" && delivery.PendingLine != line {
		return SessionInboxItem{}, false
	}
	items, ok := c.inbox.Items(ctx, delivery.SessionID)
	if !ok {
		return SessionInboxItem{}, false
	}
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if item.ID != delivery.InboxItemID && (delivery.InboxItemID != "" || item.Text != line) {
			continue
		}
		return item, item.State != SessionInboxExpired && item.State != SessionInboxSessionEnded
	}
	return SessionInboxItem{}, false
}

// noTab answers for a session that is no live tab here, with the pane carrier's
// reason, which the callers know.
func (c *inboxCarrier) noTab(ctx context.Context, delivery *PaneDelivery) (DeliveryVerdict, string) {
	verdict, _, reason := c.Locate(ctx, delivery)
	if verdict == DeliveryOK {
		return DeliveryNoPane, "session " + shortID(delivery.SessionID) + " is no tab session"
	}
	return verdict, reason
}

func inboxVerdict(item SessionInboxItem, needsProof bool) (DeliveryVerdict, string) {
	switch item.State {
	case SessionInboxDelivered, SessionInboxRan:
		return DeliveryOK, "in the session's transcript"
	case SessionInboxUnproven:
		return DeliveryRetry, uncertainDeliveryMarker + ": " + item.Reason
	case SessionInboxAccepted:
		if !needsProof {
			return DeliveryOK, "accepted by the session inbox"
		}
		reason := "waits in the session inbox"
		if item.Reason != "" {
			reason += ": " + item.Reason
		}
		return DeliveryBusy, reason
	default:
		return DeliveryRetry, "the session inbox reports " + string(item.State)
	}
}

// inboxAnswerID names one answer to one card. The answer's own id is preferred; the
// card and the time of the answer are as unique.
func inboxAnswerID(delivery *PaneDelivery) string {
	if delivery.AnswerID != "" {
		return delivery.AnswerID.String()
	}
	return delivery.StoreItemID + "@" + delivery.AnswerStamp
}

// inboxAnswerLine renders the answer and shortens its text when the line would not
// fit. The marker stays whole: a session accepts an answer only with it.
func inboxAnswerLine(delivery *PaneDelivery, text string) string {
	line := renderBoardAnswerLine(delivery, text, false)
	excess := utf8.RuneCountInString(line) - inboxTextLimit
	if excess <= 0 {
		return line
	}
	note := " … (shortened, all of it: attention-ask poll " + delivery.StoreItemID + ")"
	// Line breaks grow when they are rendered.
	runes := []rune(strings.NewReplacer("\r", " ", "\n", " / ").Replace(text))
	keep := max(0, len(runes)-excess-utf8.RuneCountInString(note))
	return renderBoardAnswerLine(delivery, string(runes[:keep])+note, false)
}
