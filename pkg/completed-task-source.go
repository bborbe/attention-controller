// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"
	"time"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// finishedTaskStatuses are the statuses a finished task carries.
//
// ⚠️ Two calls rather than one, because vault-api's `status` filter takes a
// single value. Reading the whole vault unfiltered and discarding the open rows
// would move 12k task records over the wire to keep a few dozen.
var finishedTaskStatuses = []string{"completed", "aborted"}

// NewCompletedTaskSource returns the vault's finished tasks, read from
// vault-api.
//
// It is the port of the Python watcher's `completed_tasks()`, and it carries
// that function's two rules unchanged:
//
//   - Only a task whose `status` is `completed` or `aborted` is finished.
//     `in_progress`, `next`, `backlog`, `hold` and an absent status are not.
//   - Only a task the vault can DATE is finished. A terminal task with no
//     `completed_date` is left out on purpose: it could suppress a card written
//     before it finished, and only a task with a known completion moment may
//     suppress anything.
//
// ⚠️ **Fails OPEN, in every direction.** An unconfigured vault, an unreachable
// vault-api, a rejected request and a cancelled context each yield no entry
// rather than an error, so the record is forwarded. A missed suppression costs
// one low-value card; a wrongly suppressed card costs a decision nobody ever
// sees.
//
// ⚠️ **It asks vault-api on every call, with no cache.** Caching is deliberately
// deferred — a cache changes the staleness, and therefore the safety, argument
// this filter rests on. What makes the uncached read acceptable is the order in
// `Skip`: it only runs for a `Stop` record whose detail names exactly one task,
// so most closers never reach it.
//
// ⚠️ **No cross-vault veto.** The Python source dropped a title any vault held
// OPEN; this service is configured with ONE vault (`VAULT_NAME`), so there is no
// second vault to consult and the rule would be inert. It returns if the service
// is ever given a second vault.
func NewCompletedTaskSource(client vaultapi.Client, vault string) CompletedTaskSource {
	return func(ctx context.Context) []CompletedTask {
		return readCompletedTasks(ctx, client, vault)
	}
}

// readCompletedTasks returns one CompletedTask per finished, dated task.
//
// ⚠️ A failure on ONE status leaves the other status's rows in place rather than
// emptying the whole set: the filter is fail-open per row, and returning nothing
// on a single upstream error would be the same safe direction as an unreadable
// directory — but dropping the rows already read would discard a correct answer
// for no benefit.
func readCompletedTasks(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
) []CompletedTask {
	if client == nil || vault == "" {
		return nil
	}
	tasks := make([]CompletedTask, 0, 16)
	for _, status := range finishedTaskStatuses {
		if ctx.Err() != nil {
			// A cancelled read is not a partial answer: half the population would
			// under-suppress, and returning nothing is the same safe direction as an
			// unreachable vault-api.
			return nil
		}
		items, err := client.ListTasks(ctx, vaultapi.TaskFilter{Vault: vault, Status: status})
		if err != nil {
			glog.V(2).Infof("read finished tasks (status %s) failed: %v", status, err)
			continue
		}
		for _, item := range items {
			if !isTerminalTaskStatus(item.Status) {
				continue
			}
			completedAt, ok := completionTime(derefString(item.CompletedDate))
			if !ok {
				continue
			}
			tasks = append(tasks, CompletedTask{Name: item.Title, CompletedAt: completedAt})
		}
	}
	return tasks
}

// derefString returns the pointed-to string, or "" for a nil pointer.
func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// completionTime resolves a `completed_date` value to the moment the task is
// finished.
//
// ⚠️ **A date-only value resolves to END of that day, never to its midnight.**
// The vault writes both forms, and a card created at 09:00 on the day a task was
// really finished at 17:00 would otherwise be suppressed as though the task had
// finished first. End-of-day can only push a card, never drop one.
func completionTime(raw string) (time.Time, bool) {
	value := strings.Trim(strings.TrimSpace(raw), `"'`)
	if value == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, true
	}
	if len(value) <= 10 {
		day, err := time.ParseInLocation("2006-01-02", value, time.Local)
		if err != nil {
			return time.Time{}, false
		}
		return time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 0, time.Local), true
	}
	// A zone-less instant is read in the machine's own zone, the way the Python
	// source's `astimezone()` read it. The seconds-less forms are included because
	// the Python parser accepted them and a live vault writes them.
	for _, layout := range []string{
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
	} {
		if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
