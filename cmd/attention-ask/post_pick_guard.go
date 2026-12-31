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
type pickGuardDecision struct {
	Class  string `json:"class"`
	Door   string `json:"door"`
	Allow  bool   `json:"allow"`
	Reason string `json:"reason"`
}

// managerTwoWayRefusal returns a non-empty refusal when the card's question is
// a two-way door the asking manager can decide itself (the manager-pick-guard
// check, pkg/pickguard in bborbe/claude-supervisor). The manager is told to
// decide it itself and record the decision instead of asking the operator.
//
// Fails OPEN on every failure path (no wrapper binary, not a manager session,
// any query error) so a real question is never stranded: a check that dies
// silently must not read as a working gate.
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
	decision, err := queryPickGuard(binary, payload, dedupKey)
	if err != nil {
		warnManagerGuard(fmt.Sprintf("pick guard raised (%v) — card allowed", err))
		return ""
	}
	if decision.Allow {
		return ""
	}
	return fmt.Sprintf(
		"this card asks a two-way question (%s): decide it yourself and record the "+
			"decision (a # Progress line, or the four-line record when later work "+
			"relies on it); no board card. Re-run with --force if the card is deliberate.",
		decision.Class,
	)
}

// queryPickGuard runs `claude-wrapper manager-pick-guard --payload … --dedup-key …`
// and parses its JSON Decision.
func queryPickGuard(binary, payload, dedupKey string) (pickGuardDecision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pickGuardTimeout)
	defer cancel()
	args := []string{pickGuardSubcommand, "--payload", payload}
	if dedupKey != "" {
		args = append(args, "--dedup-key", dedupKey)
	}
	cmd := exec.CommandContext(ctx, binary, args...) // #nosec G204 G702 -- fixed binary and literal argv; payload is an argv value, no shell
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
		decision.Class, decision.Door, decision.Allow,
	)
	return decision, nil
}
