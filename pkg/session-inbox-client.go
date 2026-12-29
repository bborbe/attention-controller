// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// SessionInboxItemState is where an item in claude-wrapper's session inbox stands.
// The values are the wrapper's (claude-supervisor docs/inbox.md).
type SessionInboxItemState string

const (
	// SessionInboxAccepted waits until the session can take it.
	SessionInboxAccepted SessionInboxItemState = "accepted"
	// SessionInboxDelivered is in the session's transcript.
	SessionInboxDelivered SessionInboxItemState = "delivered"
	// SessionInboxRan is delivered, and its turn is over.
	SessionInboxRan SessionInboxItemState = "ran"
	// SessionInboxExpired was never written.
	SessionInboxExpired SessionInboxItemState = "expired"
	// SessionInboxSessionEnded was open when the session ended.
	SessionInboxSessionEnded SessionInboxItemState = "session-ended"
	// SessionInboxUnproven was typed, but the transcript never showed it.
	SessionInboxUnproven SessionInboxItemState = "unproven"
)

// SessionInboxItem is the part of an inbox item that is read here.
type SessionInboxItem struct {
	ID     string                `json:"id"`
	Text   string                `json:"text"`
	State  SessionInboxItemState `json:"state"`
	Reason string                `json:"reason"`
}

// SessionInboxMessage is one message for a session.
type SessionInboxMessage struct {
	Text string
	// AnswerID makes the message idempotent: the inbox takes one answer once.
	AnswerID string
	// ExpiresIn is how long it may wait. The inbox drops it unsent after that.
	ExpiresIn time.Duration
}

// SessionInbox hands messages to claude-wrapper, the one writer of every session.
// The caller does not need to know whether the session is headless or a tab.
type SessionInbox interface {
	// Post adds a message. ok is false when no complete response arrived; the
	// message may then have been accepted or not. refusal is the wrapper's own
	// text for a status outside 2xx.
	Post(
		ctx context.Context,
		sessionID string,
		message SessionInboxMessage,
	) (item SessionInboxItem, status int, refusal string, ok bool)
	// Items lists what the inbox still knows of the session, oldest first.
	Items(ctx context.Context, sessionID string) ([]SessionInboxItem, bool)
}

// NewSessionInbox creates the client. Like NewClaudeWrapperClient it accepts a
// loopback URL only.
func NewSessionInbox(rawURL string) SessionInbox {
	return &claudeWrapperClient{
		baseURL: normaliseWrapperURL(rawURL),
		client:  &http.Client{Timeout: wrapperRequestTimeout},
	}
}

// Post implements SessionInbox.
func (c *claudeWrapperClient) Post(
	ctx context.Context,
	sessionID string,
	message SessionInboxMessage,
) (SessionInboxItem, int, string, bool) {
	payload, err := json.Marshal(struct {
		Text             string `json:"text"`
		AnswerID         string `json:"answer_id,omitempty"`
		ExpiresInSeconds int64  `json:"expires_in_seconds,omitempty"`
	}{message.Text, message.AnswerID, int64(message.ExpiresIn / time.Second)})
	if err != nil {
		return SessionInboxItem{}, 0, "", false
	}
	status, body, ok := c.request(ctx, sessionInboxPath(sessionID), payload)
	if !ok {
		return SessionInboxItem{}, 0, "", false
	}
	if status < 200 || status >= 300 {
		return SessionInboxItem{}, status, wrapperErrorMessage(body), true
	}
	var reply struct {
		Item SessionInboxItem `json:"item"`
	}
	if json.Unmarshal(body, &reply) != nil || reply.Item.ID == "" {
		return SessionInboxItem{}, status, "", false
	}
	return reply.Item, status, "", true
}

// Items implements SessionInbox.
func (c *claudeWrapperClient) Items(
	ctx context.Context,
	sessionID string,
) ([]SessionInboxItem, bool) {
	status, body, ok := c.request(ctx, sessionInboxPath(sessionID), nil)
	if !ok || status != http.StatusOK {
		return nil, false
	}
	var reply struct {
		Items []SessionInboxItem `json:"items"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return nil, false
	}
	return reply.Items, true
}

func sessionInboxPath(sessionID string) string {
	return "/api/1.0/sessions/" + sessionID + "/inbox"
}
