// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	"github.com/golang/glog"
)

const (
	// pickGuardSubcommand is claude-wrapper's two-way door check for a manager card.
	pickGuardSubcommand = "manager-pick-guard"

	// pickGuardTimeout bounds one manager-pick-guard query.
	pickGuardTimeout = 20 * time.Second
)

// pickGuardDecision is manager-pick-guard's JSON verdict for one card.
//
// Allow is a pointer so a verdict WITHOUT the field (an older or broken
// claude-wrapper) is told apart from an explicit false: a missing verdict must
// fail open and let the card through.
type pickGuardDecision struct {
	Class  string `json:"class"`
	Door   string `json:"door"`
	Allow  *bool  `json:"allow"`
	Reason string `json:"reason"`
}

// allow reports the verdict: true when the card may be posted. A verdict with
// no `allow` field fails open (true) and warns, so a broken guard never stops
// a real question.
func (d pickGuardDecision) allow() bool {
	if d.Allow == nil {
		warnManagerGuard("pick guard verdict has no allow field — card allowed")
		return true
	}
	return *d.Allow
}

// managerTwoWayRefusal returns a non-empty refusal when the card's question is
// a two-way door the asking manager can decide itself (the manager-pick-guard
// check, pkg/pickguard in bborbe/claude-supervisor). The manager is told to
// decide it itself and record the decision instead of asking the operator.
//
// Fails OPEN on every failure path (no wrapper binary, not a manager session,
// any query error, a verdict with no allow field) so a real question is never
// stranded: a check that dies silently must not read as a working gate.
func managerTwoWayRefusal(payload, dedupKey, producerID string) string {
	if strings.TrimSpace(payload) == "" || strings.TrimSpace(producerID) == "" {
		return ""
	}
	binary, ok := managerGuardBinary()
	if !ok {
		warnManagerGuard(
			"pick guard unavailable (claude-wrapper missing) — two-way check skipped",
		)
		return ""
	}
	if !isManagerSession(binary, producerID) {
		return ""
	}
	decision, err := queryPickGuard(binary, payload, dedupKey, producerID)
	if err != nil {
		warnManagerGuard(fmt.Sprintf("pick guard raised (%v) — card allowed", err))
		return ""
	}
	if decision.allow() {
		return ""
	}
	return fmt.Sprintf(
		"this card asks a two-way question (%s): decide it yourself and record the "+
			"decision (a # Progress line, or the four-line record when later work "+
			"relies on it); no board card. Re-run with --force if the card is deliberate.",
		decision.Class,
	)
}

// pickGuardStdin is the JSON body manager-pick-guard reads on stdin.
type pickGuardStdin struct {
	Payload   string `json:"payload"`
	DedupKey  string `json:"dedup_key"`
	SessionID string `json:"session_id"`
	Site      string `json:"site"`
}

// queryPickGuard runs `claude-wrapper manager-pick-guard` with the card on
// stdin (never as an argv value, so card text stays out of the process list)
// and parses its JSON Decision.
func queryPickGuard(binary, payload, dedupKey, producerID string) (pickGuardDecision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pickGuardTimeout)
	defer cancel()
	body, err := json.Marshal(pickGuardStdin{Payload: payload, DedupKey: dedupKey, SessionID: producerID, Site: "attention-ask"})
	if err != nil {
		return pickGuardDecision{}, berrors.Errorf(context.Background(), "%v", err)
	}
	cmd := exec.CommandContext(ctx, binary, pickGuardSubcommand) // #nosec G204 G702 -- fixed binary and literal argv; card text on stdin, no shell
	cmd.Stdin = bytes.NewReader(body)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(errBuf.String())
		if message == "" {
			message = "manager-pick-guard refused"
		}
		return pickGuardDecision{}, berrors.Errorf(context.Background(), "%s", message)
	}
	var decision pickGuardDecision
	if err := json.Unmarshal(outBuf.Bytes(), &decision); err != nil {
		return pickGuardDecision{}, berrors.Errorf(context.Background(), "%v", err)
	}
	glog.V(2).Infof(
		"job=attention-ask action=pick_guard class=%s door=%s allow=%t",
		decision.Class, decision.Door, decision.allow(),
	)
	return decision, nil
}
