// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	"github.com/golang/glog"
)

const (
	// managerGuardSubcommand is claude-wrapper's manager-menu-guard query CLI.
	managerGuardSubcommand = "manager-menu-guard"

	// defaultClaudeWrapper is the absolute path a launchd job's minimal PATH
	// would otherwise miss, matching attention-ask.py's CLAUDE_WRAPPER default.
	defaultClaudeWrapper = "/opt/homebrew/bin/claude-wrapper"

	// managerGuardTimeout bounds one manager-menu-guard query.
	managerGuardTimeout = 20 * time.Second
)

// managerSettleableRefusal is the exact refusal attention-ask.py prints when
// every option names a manager-owned action.
const managerSettleableRefusal = "every --option names a manager-owned action, so this card " +
	"asks the operator to ratify a decision the asking session could have taken itself. " +
	"Take the action; if you need the operator to CHOOSE between manager-owned actions " +
	"(a priority call), post it with no --option and let the answer be free text; or " +
	"re-run with --force if the card is deliberate."

// managerSettleableOnly reports whether every option names a manager-owned
// action AND the asker is a manager — ported from attention-ask.py's
// manager_settleable_only (board-noise class 2).
//
// `all`, not `any`: the guard has one-option false positives, and with `all`
// one misclassification cannot refuse a card carrying a genuine operator
// option. Fails OPEN on every failure path (no guard, no registry entry, no
// manager arm, any error) so a real question is never stranded, and warns on
// stderr because a rule that dies silently reads exactly like a working one.
func managerSettleableOnly(options []postOption, producerID string) bool {
	labels := optionLabels(options)
	if len(labels) == 0 {
		return false
	}
	binary, ok := managerGuardBinary()
	if !ok {
		warnManagerGuard(
			"manager guard unavailable (claude-wrapper missing) — manager-owned check skipped",
		)
		return false
	}
	if !isManagerSession(binary, producerID) {
		return false
	}
	for _, label := range labels {
		owned, err := namesManagerOwnedAction(binary, label)
		if err != nil {
			warnManagerGuard(fmt.Sprintf("manager-owned check raised (%v) — card allowed", err))
			return false
		}
		if !owned {
			return false
		}
	}
	return true
}

// optionLabels returns each option's label, preserving order.
func optionLabels(options []postOption) []string {
	labels := make([]string, 0, len(options))
	for _, option := range options {
		labels = append(labels, option.Label)
	}
	return labels
}

// managerGuardBinary resolves the claude-wrapper binary: CLAUDE_WRAPPER_BIN
// (the test/host override), then the absolute default, then PATH.
func managerGuardBinary() (string, bool) {
	if override := strings.TrimSpace(os.Getenv("CLAUDE_WRAPPER_BIN")); override != "" {
		return override, binaryExists(override)
	}
	if binaryExists(defaultClaudeWrapper) {
		return defaultClaudeWrapper, true
	}
	found, err := exec.LookPath("claude-wrapper")
	if err != nil {
		return "", false
	}
	return found, true
}

// binaryExists reports whether path is an executable file.
func binaryExists(path string) bool {
	if strings.ContainsRune(path, os.PathSeparator) {
		info, err := os.Stat(path) // #nosec G703 -- path is CLAUDE_WRAPPER_BIN or the fixed default
		return err == nil && !info.IsDir()
	}
	_, err := exec.LookPath(path)
	return err == nil
}

// isManagerSession reports whether producerID is a manager arm by the guard's
// own rule: a registry entry plus a manager arm.
func isManagerSession(binary, producerID string) bool {
	if producerID == "" {
		return false
	}
	entryOut, err := queryManagerGuard(binary, []string{"--registry-entry", producerID}, nil)
	if err != nil {
		warnManagerGuard(fmt.Sprintf("manager scoping failed (%v) — card allowed", err))
		return false
	}
	entry := strings.TrimSpace(string(entryOut))
	if entry == "" || entry == "null" {
		return false
	}
	if _, err := queryManagerGuard(binary, []string{"--vault-page-names"}, nil); err != nil {
		warnManagerGuard(fmt.Sprintf("manager scoping failed (%v) — card allowed", err))
		return false
	}
	armOut, err := queryManagerGuard(binary, []string{"--manager-arm"}, []byte(entry))
	if err != nil {
		warnManagerGuard(fmt.Sprintf("manager scoping failed (%v) — card allowed", err))
		return false
	}
	arm := strings.TrimSpace(string(armOut))
	return arm != "" && arm != "null"
}

// namesManagerOwnedAction asks the guard's --check-labels predicate for one
// label. The guard answers an array of manager verb strings (or nulls).
func namesManagerOwnedAction(binary, label string) (bool, error) {
	payload, err := json.Marshal([]string{label})
	if err != nil {
		return false, err
	}
	out, err := queryManagerGuard(binary, []string{"--check-labels"}, payload)
	if err != nil {
		return false, err
	}
	var verbs []*string
	if err := json.Unmarshal(out, &verbs); err != nil {
		return false, err
	}
	if len(verbs) == 0 {
		return false, nil
	}
	return verbs[0] != nil && *verbs[0] != "", nil
}

// queryManagerGuard runs `claude-wrapper manager-menu-guard <args>` with an
// optional JSON stdin payload and returns stdout.
func queryManagerGuard(binary string, args []string, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), managerGuardTimeout)
	defer cancel()
	argv := append([]string{managerGuardSubcommand}, args...)
	cmd := exec.CommandContext(ctx, binary, argv...) // #nosec G204 -- fixed binary and literal argv
	if payload != nil {
		cmd.Stdin = bytes.NewReader(payload)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	glogQuery(binary, args, err == nil, outBuf.Len(), errBuf.Len())
	if err != nil {
		message := strings.TrimSpace(errBuf.String())
		if message == "" {
			message = "manager-menu-guard refused"
		}
		return nil, berrors.Errorf(context.Background(), "%s", message)
	}
	return outBuf.Bytes(), nil
}

// warnManagerGuard records a fail-open on stderr, matching attention-ask.py's
// _warn: stdout carries ITEM_ID / REFUSED only.
func warnManagerGuard(message string) {
	fmt.Fprintf(os.Stderr, "attention-ask: %s\n", message)
}

// glogQuery logs one manager-menu-guard query at the boundary.
func glogQuery(binary string, args []string, ok bool, stdoutBytes, stderrBytes int) {
	glog.V(2).Infof(
		"job=attention-ask action=manager_guard binary=%s args=%s ok=%t stdout_bytes=%d stderr_bytes=%d",
		filepath.Base(binary),
		strings.Join(args, " "),
		ok,
		stdoutBytes,
		stderrBytes,
	)
}
