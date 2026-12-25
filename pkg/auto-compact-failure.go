// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// compactFailedDedupPrefix is the dedup-key prefix of the failure card an
// automatic compaction raises.
//
// ⚠️ It does NOT start with `compact:` on purpose: the operator-answered
// compact-notice census counts `compact:` cards, and a failure card is the
// manager's to act on, not the operator's notice.
const compactFailedDedupPrefix = "compact-failed:"

// AutoCompactFailureNotifier raises the one failure card for a session whose
// automatic compaction failed.
type AutoCompactFailureNotifier interface {
	// Notify pushes the failure card for sessionID. It is called once per
	// failed crossing — the auto-compact book marks the entry failed before the
	// card is pushed, so a retry tick never pushes a second card.
	Notify(ctx context.Context, sessionID string, reason string) error
}

// NewStoreAutoCompactFailureNotifier creates the notifier over the attention
// store, the vault goal scope and the liveness checker.
//
// ⚠️ The scope and the liveness checker are what decide SC4's two targets: with
// a live owning manager the card is pushed normally and the store's ownership
// target routes it to that manager's tier; with none live it is pushed
// operator-only so it lands on the operator instead of climbing the chain for
// minutes.
func NewStoreAutoCompactFailureNotifier(
	store AttentionStore,
	scope GoalScope,
	liveness SessionLivenessChecker,
) AutoCompactFailureNotifier {
	return &storeAutoCompactFailureNotifier{store: store, scope: scope, liveness: liveness}
}

type storeAutoCompactFailureNotifier struct {
	store    AttentionStore
	scope    GoalScope
	liveness SessionLivenessChecker
}

// Notify pushes the failure card for the session.
func (n *storeAutoCompactFailureNotifier) Notify(
	ctx context.Context,
	sessionID string,
	reason string,
) error {
	if sessionID == "" {
		return nil
	}
	operatorOnly := n.liveOwnerManager(ctx, sessionID) == ""
	request := PushRequest{
		ProducerID:      ProducerID(sessionID),
		ProducerKind:    SessionProducerKind,
		ProvenanceClass: ExplicitProvenanceClass,
		LivenessRef:     LivenessRef("session:" + sessionID),
		DedupKey:        DedupKey(compactFailedDedupPrefix + sessionID),
		InterruptClass:  AckInterruptClass,
		AnswerMechanism: AckAnswerMechanism,
		OperatorOnly:    operatorOnly,
		Payload: Payload(fmt.Sprintf(
			"Automatic compaction of session %s failed: %s — run the compact trio (prepare, compact, post) manually.",
			sessionID,
			reason,
		)),
	}
	if _, err := n.store.Push(ctx, request); err != nil {
		return errors.Wrap(ctx, err, "push compact failure card failed")
	}
	glog.V(2).Infof(
		"job=compact-trio action=failure_card session=%s operator_only=%t reason=%q",
		sessionID,
		operatorOnly,
		reason,
	)
	return nil
}

// liveOwnerManager returns the live manager that owns the session, or "" when
// none is live.
//
// The owning manager is the session stamped on the goal page of the session's
// task goal (`GoalScope.GoalOwner`), else the manager stamped on the topic page
// that declares that goal. Liveness is read here because SC4 asks whether a
// manager is live NOW, not whether one is structurally stamped.
func (n *storeAutoCompactFailureNotifier) liveOwnerManager(
	ctx context.Context,
	sessionID string,
) string {
	if n.scope == nil || n.liveness == nil {
		return ""
	}
	if owner, ok := n.scope.GoalOwner(sessionID); ok && owner != "" &&
		n.liveness.IsLive(ctx, owner) {
		return owner
	}
	if owner := n.topicManager(sessionID); owner != "" &&
		n.liveness.IsLive(ctx, owner) {
		return owner
	}
	return ""
}

// topicManager returns the manager session stamped on the topic page that
// declares the session's goal, or "" when the topic or its stamp cannot be
// resolved.
func (n *storeAutoCompactFailureNotifier) topicManager(
	sessionID string,
) string {
	goal, _, ok := n.scope.Subject(sessionID)
	if !ok || goal == "" {
		return ""
	}
	topic, ok := n.scope.TopicOf(goal)
	if !ok || topic == "" {
		return ""
	}
	owner, ok := n.scope.(TopicOwner)
	if !ok {
		return ""
	}
	manager, ok := owner.TopicOwner(topic)
	if !ok {
		return ""
	}
	return manager
}
