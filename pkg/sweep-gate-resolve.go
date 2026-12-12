// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// SweepGateSubjectBranch is which kind of page a subject resolved to.
type SweepGateSubjectBranch string

const (
	// SweepGateSubjectGoal is a goal page: its own name is the only member.
	SweepGateSubjectGoal SweepGateSubjectBranch = "goal"
	// SweepGateSubjectTopic is a topic page: its declared `## Goals` list is the
	// membership.
	SweepGateSubjectTopic SweepGateSubjectBranch = "topic"
)

// SweepGateResolveSubject resolves `subject` to its branch and member names.
//
// The gate's subject list unions the declared-manager state (which records
// `branch: goal`) with the topic pages, so a GOAL subject reaches this gate by
// design. A resolver that only knew topics would raise on a goal subject and
// drive the fail-open path on every tick.
//
// ⚠️ Both-match and no-match are refusals, never a silent preference. Goal and
// topic titles are not namespaced, so a name held by both is a real ambiguity,
// and picking one would gate a tree the operator did not name.
func SweepGateResolveSubject(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
	subject string,
) (SweepGateSubjectBranch, []string, error) {
	goals, err := client.ListGoals(ctx)
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "resolve subject: list goals failed")
	}
	topics, err := client.ListTopics(ctx)
	if err != nil {
		return "", nil, errors.Wrap(ctx, err, "resolve subject: list topics failed")
	}

	isGoal := false
	for _, goal := range goals {
		if goal.Vault != vault || goal.Title != subject {
			continue
		}
		isGoal = true
		break
	}

	var topic *vaultapi.TopicItem
	for i := range topics {
		if topics[i].Vault != vault || topics[i].Title != subject {
			continue
		}
		topic = &topics[i]
		break
	}

	switch {
	case isGoal && topic != nil:
		return "", nil, errors.Errorf(
			ctx,
			"ambiguous subject: %q resolves as both a goal and a topic",
			subject,
		)
	case isGoal:
		return SweepGateSubjectGoal, []string{subject}, nil
	case topic != nil:
		return SweepGateSubjectTopic, append([]string(nil), topic.Goals...), nil
	}
	return "", nil, errors.Errorf(
		ctx,
		"no subject page for %q in 24 Goals/ or 23 Topics/",
		subject,
	)
}

// SweepGateResolveTracked returns the tasks a member set tracks.
//
// A member may be a goal (admits tasks whose `goals:` name it) or a task (admits
// itself). Selection is the list read; every selected row then costs one
// `GetTask` for the body-derived fields the verdict reads.
//
// ⚠️ The script walked `25 Tasks/` and cached `{goals}` per file because a full
// re-read was ~2.9 M file reads per loop pass. Over vault-api the selection is the
// list endpoint's own job, so the cache has no counterpart here — and none is
// wanted: the index is the one definition of a task, and a second cache would be
// a second one.
func SweepGateResolveTracked(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
	members []string,
) ([]*SweepGateTask, error) {
	items, err := client.ListTasks(ctx, vaultapi.TaskFilter{Vault: vault})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "resolve tracked: list tasks failed")
	}
	memberSet := make(map[string]struct{}, len(members))
	for _, member := range members {
		memberSet[member] = struct{}{}
	}

	tracked := make([]*SweepGateTask, 0, len(items))
	for _, item := range items {
		if !sweepGateIsMember(item, memberSet) {
			continue
		}
		task, err := sweepGateReadTask(ctx, client, item)
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "resolve tracked: read task %q failed", item.Title)
		}
		tracked = append(tracked, task)
	}
	sort.Slice(tracked, func(i, j int) bool { return tracked[i].Name < tracked[j].Name })
	return tracked, nil
}

// sweepGateIsMember reports whether one list row belongs to the member set: the
// row is a declared task entry, or one of its goals is a member.
func sweepGateIsMember(item vaultapi.TaskItem, memberSet map[string]struct{}) bool {
	if _, ok := memberSet[item.Title]; ok {
		return true
	}
	for _, goal := range item.Goals {
		if _, ok := memberSet[goal]; ok {
			return true
		}
	}
	return false
}

// sweepGateReadTask builds one tracked row from the list projection plus the
// page body.
func sweepGateReadTask(
	ctx context.Context,
	client vaultapi.Client,
	item vaultapi.TaskItem,
) (*SweepGateTask, error) {
	document, err := client.GetTask(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	return &SweepGateTask{
		Name:         item.Title,
		Status:       item.Status,
		Phase:        item.Phase,
		Session:      item.ClaudeSessionID,
		SessionIDs:   sweepGateSessionIDs(item.ClaudeSessionID, document.Frontmatter),
		Goals:        append([]string(nil), item.Goals...),
		ProgressHash: SweepGateProgressHash(document.Body),
		Met:          SweepGateCheckboxCount(document.Body),
		UpdatedAt:    sweepGateUpdatedAt(item.UpdatedAt),
		Liveness:     SweepGateLivenessNone,
	}, nil
}

// sweepGateUpdatedAt parses the list projection's `updated_at`. An unparseable
// instant is the zero time, which the idle-stuck rule then reads as "no age to
// measure" rather than as an ancient page.
func sweepGateUpdatedAt(raw string) time.Time {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}
	}
	instant, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return instant
}

// sweepGateSessionIDs is the row's whole id set: `claude_session_id` first, then
// each `session_id` under `metrics_sessions`, deduplicated in file order.
//
// ⚠️ The reader that defines `—` reads exactly these two places, and the gate
// must not read a narrower set than the cell's own definition names.
func sweepGateSessionIDs(own string, frontmatter map[string]any) []string {
	ids := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	appendID := func(id string) {
		id = strings.Trim(strings.TrimSpace(id), "'\"")
		if id == "" || id == "null" || id == "~" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	appendID(own)
	entries, ok := frontmatter["metrics_sessions"].([]any)
	if !ok {
		return ids
	}
	for _, entry := range entries {
		record, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := record["session_id"].(string); ok {
			appendID(id)
		}
	}
	return ids
}
