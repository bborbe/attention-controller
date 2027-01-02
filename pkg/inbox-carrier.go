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
	// inboxTypingTurn is the longest turn claude-wrapper lends. Answering a menu
	// takes a few seconds.
	inboxTypingTurn = 60 * time.Second
	// inboxTypingMargin is how long a typing-turn call may outlast the turn itself.
	inboxTypingMargin = 5 * time.Second
)

// TabCarrier is what the inbox carrier still needs from the pane carrier: finding a
// session's pane, and every optional interface its callers look for. One that is
// missing here is silently off for them.
//
//counterfeiter:generate -o ../mocks/tab-carrier.go --fake-name TabCarrier . TabCarrier
type TabCarrier interface {
	PaneCarrierAndLocator
	DeliveryTargetDescriber
	PaneComposerObserver
	JoinedComposerReader
	sessionPaneResolver
	dtachFallbackLocator
	// Continuation returns every id of a continued session, the one its conversation
	// goes on under, and whether all of that could be read.
	Continuation(sessionID string) (ids []string, current string, clear bool)
}

// NewInboxCarrier creates a carrier that never types. Every message goes to the
// session inbox of claude-wrapper, which delivers one at a time and proves it from
// the session's transcript.
//
// panes answers everything that is not a delivery. Its TypeIntoPane is not used, not
// even when the inbox cannot be reached: a message the inbox may have accepted would
// arrive twice.
func NewInboxCarrier(
	inbox SessionInbox,
	panes TabCarrier,
	sessions SessionEntryReader,
) PaneCarrierAndLocator {
	return &inboxCarrier{TabCarrier: panes, inbox: inbox, sessions: sessions}
}

// SessionEntryReader reads a session's registry entry.
//
//counterfeiter:generate -o ../mocks/session-entry-reader.go --fake-name SessionEntryReader . SessionEntryReader
type SessionEntryReader interface {
	SessionEntry(ctx context.Context, sessionID string) (SessionEntry, bool)
}

// inboxCarrier is the pane carrier with every delivery handed to the session inbox of
// claude-wrapper. Only the locating and observing calls reach the pane carrier.
type inboxCarrier struct {
	TabCarrier
	inbox    SessionInbox
	sessions SessionEntryReader
	guard    DeliveryAnswerGuard
}

// SetAnswerGuard installs the guard that is asked before an answer is posted.
func (c *inboxCarrier) SetAnswerGuard(guard DeliveryAnswerGuard) { c.guard = guard }

// AcquireTyping takes the turn to press keys in a session, for an open menu. It
// holds the lock of claude-wrapper as well, so that the inbox does not type between
// two keys.
func (c *inboxCarrier) AcquireTyping(ctx context.Context, sessionID string) (func(), bool) {
	release, ok := c.TabCarrier.AcquireTyping(ctx, sessionID)
	if !ok {
		return nil, false
	}
	_, target, clear := c.Continuation(sessionID)
	if !clear {
		release()
		return nil, false
	}
	turnID, status, ok := c.takeTypingTurn(ctx, target)
	if ok && status == http.StatusNotFound {
		// The inbox does not type into this session either.
		return release, true
	}
	if !ok || turnID == "" {
		glog.V(2).
			Infof("carrier=session-inbox session=%s typing turn refused, status=%d", shortID(target), status)
		release()
		return nil, false
	}
	return func() {
		if !c.returnTypingTurn(ctx, target, turnID) {
			glog.Warningf(
				"carrier=session-inbox session=%s typing turn was over before it was returned",
				shortID(target),
			)
		}
		release()
	}, true
}

// takeTypingTurn asks for a typing turn, bounded by the caller's context and by the
// turn's own length: a hung wrapper must not hold the session's pane lock.
func (c *inboxCarrier) takeTypingTurn(ctx context.Context, target string) (string, int, bool) {
	ctx, cancel := context.WithTimeout(ctx, inboxTypingTurn+inboxTypingMargin)
	defer cancel()
	return c.inbox.TakeTypingTurn(ctx, target, inboxTypingTurn)
}

// returnTypingTurn gives a typing turn back. The caller's context may be over by the
// time the keys are done, so the return has its own bound.
func (c *inboxCarrier) returnTypingTurn(ctx context.Context, target string, turnID string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxTypingMargin)
	defer cancel()
	return c.inbox.ReturnTypingTurn(ctx, target, turnID)
}

// isTab reports whether the session is a live tab here.
func (c *inboxCarrier) isTab(ctx context.Context, sessionID string) bool {
	entry, ok := c.sessions.SessionEntry(ctx, sessionID)
	return ok && entry.Entrypoint == "cli"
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
	// A continued session is addressed by the id it goes on under: its terminal shows
	// that one.
	ids, target, clear := c.Continuation(delivery.SessionID)
	if !clear {
		return DeliveryBusy, "the continuation of session " + shortID(delivery.SessionID) +
			" could not be read completely — nothing was sent"
	}
	if !c.isTab(ctx, target) {
		// Headless sessions keep their own arm, which also handles permissions and
		// resumes a session that has ended.
		return c.noTab(ctx, delivery)
	}
	if !bare {
		return c.deliverAnswer(ctx, ids, target, delivery, text)
	}
	message := SessionInboxMessage{
		Text:      renderBoardAnswerLine(delivery, text, true),
		ExpiresIn: inboxLineExpiry,
	}
	return c.deliverLine(ctx, ids, target, delivery, message, strings.HasPrefix(message.Text, "/"))
}

// deliverAnswer posts a board answer: it is ok only once the session has it, and it
// carries an answer_id so a repeated post returns the same item.
func (c *inboxCarrier) deliverAnswer(
	ctx context.Context,
	ids []string,
	target string,
	delivery *PaneDelivery,
	text string,
) (DeliveryVerdict, string) {
	if c.guard != nil && !c.guard.DeliveryAnswerStillWaiting(ctx, delivery) {
		return DeliveryBusy, "the answer no longer waits for delivery — no keystroke sent"
	}
	message := SessionInboxMessage{
		Text:      inboxAnswerLine(delivery, text),
		AnswerID:  inboxAnswerID(delivery),
		ExpiresIn: inboxAnswerExpiry,
	}
	if verdict, reason, ok := c.answeredElsewhere(ctx, ids, target, message.Text); ok {
		return verdict, reason
	}
	return c.post(ctx, target, delivery, message, true)
}

// deliverLine hands over a bare line (a wake, a gate message, a slash command). It is
// looked up first: a line whose response was lost may already be in the inbox, and a
// bare line has no answer_id, so a second post would duplicate it.
func (c *inboxCarrier) deliverLine(
	ctx context.Context,
	ids []string,
	target string,
	delivery *PaneDelivery,
	message SessionInboxMessage,
	needsProof bool,
) (DeliveryVerdict, string) {
	// ⚠️ An unreadable inbox is NOT "the line is not there": posting it again after a
	// failed read would duplicate a queued command such as `/compact`.
	item, ok, read := c.earlier(ctx, ids, delivery)
	if !read {
		return DeliveryRetry, "wrapper unreachable — the session inbox could not be read"
	}
	if ok {
		delivery.InboxItemID = item.ID
		return inboxVerdict(item, needsProof)
	}
	return c.post(ctx, target, delivery, message, needsProof)
}

func (c *inboxCarrier) post(
	ctx context.Context,
	target string,
	delivery *PaneDelivery,
	message SessionInboxMessage,
	needsProof bool,
) (DeliveryVerdict, string) {
	item, status, refusal, ok := c.inbox.Post(ctx, target, message)
	if !ok {
		if message.AnswerID == "" {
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

// answeredElsewhere looks for an answer under the other ids of a continued session. The
// inbox itself knows a repeated answer of one id only. ok is false when none has it.
func (c *inboxCarrier) answeredElsewhere(
	ctx context.Context,
	ids []string,
	target string,
	line string,
) (verdict DeliveryVerdict, reason string, ok bool) {
	for _, id := range ids {
		if id == target {
			continue
		}
		items, read := c.inbox.Items(ctx, id)
		if !read {
			return DeliveryRetry, "wrapper unreachable — the inbox of the continued session could not be read", true
		}
		if item, found := pendingOrDone(items, line); found {
			verdict, reason = inboxVerdict(item, true)
			return verdict, reason, true
		}
	}
	return "", "", false
}

// earlier returns the inbox item of an attempt that was not settled, found by its id.
// read is false when an inbox could not be read; the caller must then send nothing,
// because the line may be in there.
//
// ⚠️ A line with no item id is never matched by its text: the inbox may hold an older
// identical line (a repeated wake or gate line), and confirming on that would silently
// lose the new one. The wrapper itself dedupes a slash command that is still waiting,
// and an answer carries an answer_id; a bare message has no idempotency key, so a lost
// response sends it again.
func (c *inboxCarrier) earlier(
	ctx context.Context,
	ids []string,
	delivery *PaneDelivery,
) (item SessionInboxItem, ok bool, read bool) {
	if delivery.InboxItemID == "" {
		return SessionInboxItem{}, false, true
	}
	for index := len(ids) - 1; index >= 0; index-- {
		items, itemsRead := c.inbox.Items(ctx, ids[index])
		if !itemsRead {
			return SessionInboxItem{}, false, false
		}
		if found, foundOk := itemByID(items, delivery.InboxItemID); foundOk {
			return found, true, true
		}
	}
	return SessionInboxItem{}, false, true
}

// itemByID returns the item with the id. An item that never reached the session does
// not count, the message is sent again.
func itemByID(items []SessionInboxItem, id string) (SessionInboxItem, bool) {
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if item.ID == id {
			return item, item.State != SessionInboxExpired && item.State != SessionInboxSessionEnded
		}
	}
	return SessionInboxItem{}, false
}

// pendingOrDone returns the newest item with the text. An item that never reached the
// session does not count, the answer is posted again.
func pendingOrDone(items []SessionInboxItem, text string) (SessionInboxItem, bool) {
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if item.Text == text {
			return item, item.State != SessionInboxExpired && item.State != SessionInboxSessionEnded
		}
	}
	return SessionInboxItem{}, false
}

// noTab answers for a session that is no live tab here, with the pane carrier's
// reason, which the callers know.
func (c *inboxCarrier) noTab(
	ctx context.Context,
	delivery *PaneDelivery,
) (DeliveryVerdict, string) {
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
	// ⚠️ The rendered length is not linear in the kept runes: a manager answer is
	// trimmed and prefixed, so whitespace at its end is counted in the estimate but
	// renders to nothing. Shorten until the rendered line really fits.
	keep := max(0, len(runes)-excess-utf8.RuneCountInString(note))
	for ; keep > 0; keep-- {
		candidate := renderBoardAnswerLine(delivery, string(runes[:keep])+note, false)
		if utf8.RuneCountInString(candidate) <= inboxTextLimit {
			return candidate
		}
	}
	return renderBoardAnswerLine(delivery, note, false)
}
