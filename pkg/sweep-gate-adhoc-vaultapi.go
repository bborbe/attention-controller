// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// NewVaultAPIAdhocPass builds the ad-hoc park pass over vault-api and the
// session registry.
//
// ⚠️ It replaces a Python script spawn. The rule it implements is the script's:
// a session the registry reports `status: waiting` is a live raised gate, and a
// session no task anchors is an AD-HOC park — one nothing else reaches, because
// every other pass reaches a park through a tracked task's liveness.
//
// ⚠️ The anchored set comes from `ListTasks` with an EMPTY vault filter, not from
// the controller's own index: the index is built for one vault, while an
// unanchored session may be anchored in any vault. Anchoring counts
// `metrics_sessions` as well as `claude_session_id` — a session that ran work-on
// against a page has a task, even when another session holds the stamp.
func NewVaultAPIAdhocPass(
	client vaultapi.Client,
	sessionsDir string,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) SweepGateAdhocPass {
	return &vaultAPIAdhocPass{
		client:                client,
		sessionsDir:           sessionsDir,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

type vaultAPIAdhocPass struct {
	client                vaultapi.Client
	sessionsDir           string
	currentDateTimeGetter libtime.CurrentDateTimeGetter
}

// Run runs the ad-hoc pass once and returns its exit code in the script's
// vocabulary: 0 quiet, 10 actionable, and an error for a pass that could not run.
func (p *vaultAPIAdhocPass) Run(
	ctx context.Context,
	stateDir string,
) (SweepGateAdhocResult, error) {
	statuses, err := readSessionStatuses(ctx, p.sessionsDir)
	if err != nil {
		return SweepGateAdhocResult{}, errors.Wrap(ctx, err, "read session registry failed")
	}
	waiting := make(map[string]struct{}, len(statuses))
	for sessionID, status := range statuses {
		if status == "waiting" {
			waiting[sessionID] = struct{}{}
		}
	}
	statePath := filepath.Join(stateDir, sweepGateAdhocStateFileName)
	if len(waiting) == 0 {
		// ⚠️ The ledger is pruned even when nothing is parked. Returning here
		// without writing would keep the last resolved park in the file, and the
		// next time that session parked it would be suppressed as "already
		// reported" — the one failure this ledger must not have.
		writeAdhocState(statePath, map[string]string{})
		return SweepGateAdhocResult{ExitCode: sweepGateTickEmptyCode}, nil
	}

	items, err := p.client.ListTasks(ctx, vaultapi.TaskFilter{})
	if err != nil {
		return SweepGateAdhocResult{}, errors.Wrap(ctx, err, "list tasks failed")
	}
	anchored := anchoredSessionIDs(items)

	adhoc := make([]string, 0, len(waiting))
	for sessionID := range waiting {
		if _, ok := anchored[sessionID]; ok {
			continue
		}
		adhoc = append(adhoc, sessionID)
	}
	sort.Strings(adhoc)

	previous := readAdhocState(statePath)
	now := p.currentDateTimeGetter.Now().Time().UTC().Format("2006-01-02T15:04:05Z07:00")
	next := make(map[string]string, len(adhoc))
	fresh := make([]string, 0, len(adhoc))
	for _, sessionID := range adhoc {
		if first, ok := previous[sessionID]; ok {
			next[sessionID] = first
			continue
		}
		next[sessionID] = now
		fresh = append(fresh, sessionID)
	}
	// ⚠️ The state is pruned to the LIVE ad-hoc set, so a park that resolves and
	// later recurs notifies again rather than being suppressed forever by its
	// first entry.
	writeAdhocState(statePath, next)

	if len(fresh) == 0 {
		return SweepGateAdhocResult{ExitCode: sweepGateTickEmptyCode}, nil
	}
	names := readSessionNames(ctx, p.sessionsDir)
	var output string
	for _, sessionID := range fresh {
		label := sessionID
		if name := names[sessionID].Name; name != "" {
			label = name + " [" + shortSessionID(sessionID) + "]"
		}
		output += "gate raised (ad-hoc, no task anchor): " + label + "\n"
	}
	return SweepGateAdhocResult{
		ExitCode: sweepGateTickChangeWakeCode,
		Output:   output,
	}, nil
}

// anchoredSessionIDs returns every session a task records, stamp and metrics
// entries alike, normalised the way the task index normalises them.
func anchoredSessionIDs(items []vaultapi.TaskItem) map[string]struct{} {
	anchored := make(map[string]struct{}, len(items))
	for _, item := range items {
		if id := normalizeSessionID(item.ClaudeSessionID); id != "" {
			anchored[id] = struct{}{}
		}
		for _, raw := range item.MetricsSessions {
			if id := normalizeSessionID(raw); id != "" {
				anchored[id] = struct{}{}
			}
		}
	}
	return anchored
}

// readAdhocState returns the recorded parks, or an empty map when the file is
// absent or unreadable — an unreadable ledger must not turn every live park into
// a fresh one and page the operator again.
func readAdhocState(path string) map[string]string {
	state := map[string]string{}
	content, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			glog.V(2).Infof("read ad-hoc park state %s failed: %v", path, err)
		}
		return state
	}
	if err := json.Unmarshal(content, &state); err != nil {
		glog.V(2).Infof("decode ad-hoc park state %s failed: %v", path, err)
		return map[string]string{}
	}
	return state
}

// writeAdhocState records the live parks. A write that fails is logged and
// otherwise ignored: the pass has already produced its answer, and a missing
// ledger costs a repeated alert rather than a missed one.
func writeAdhocState(path string, state map[string]string) {
	content, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		glog.V(2).Infof("encode ad-hoc park state %s failed: %v", path, err)
		return
	}
	if err := os.WriteFile(path, append(content, '\n'), 0o600); err != nil {
		glog.V(2).Infof("write ad-hoc park state %s failed: %v", path, err)
	}
}
