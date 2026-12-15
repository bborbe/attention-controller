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
	"regexp"
	"sort"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	"github.com/golang/glog"
)

// supervisorScriptsDirEnv overrides the claude-supervisor scripts directory
// (the Python scripts' own dirname when run from the plugin).
const supervisorScriptsDirEnv = "ATTENTION_SUPERVISOR_SCRIPTS_DIR"

// reloadRoutePattern matches the operator-only /reload-plugins route.
var reloadRoutePattern = regexp.MustCompile(`(?i)/reload-plugins`)

// supervisorScriptsDir resolves the directory holding the sibling
// claude-supervisor scripts (session-liveness.py, task-decision-resolver.py).
func supervisorScriptsDir() string {
	if dir := strings.TrimSpace(os.Getenv(supervisorScriptsDirEnv)); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(
		home, ".claude", "plugins", "marketplaces", "claude-supervisor", "scripts",
	)
}

// obsidianRoot resolves the Obsidian vaults root (OBSIDIAN_DIR or the default),
// matching manager-menu-guard.py's resolution.
func obsidianRoot() string {
	if dir := strings.TrimSpace(os.Getenv("OBSIDIAN_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Documents", "Obsidian")
}

// namesReloadRoute reports whether an option offers /reload-plugins, or the
// payload names it — ported from attention-ask.py's names_reload_route.
func namesReloadRoute(options []postOption, payload string) bool {
	for _, option := range options {
		if reloadRoutePattern.MatchString(option.Label) {
			return true
		}
	}
	return reloadRoutePattern.MatchString(payload)
}

// reloadRouteVerdict returns (refusal, note) for a card that offers
// /reload-plugins — ported from attention-ask.py's reload_route_verdict.
//
// The route rule: a manager offers `/supervisor:restart <sid>`, which it runs
// itself, rather than the operator-only `/reload-plugins` — and says why when
// there is genuinely no addressable session to restart.
func reloadRouteVerdict(
	options []postOption,
	payload, subject, scriptsDir string,
) (string, string) {
	if !namesReloadRoute(options, payload) {
		return "", ""
	}
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return "--subject is required when an option or payload names " +
			"/reload-plugins: the route rule cannot tell whether the target " +
			"session is addressable without it. Pass --subject <sid>, or drop " +
			"the reload option.", ""
	}
	if subjectLive(subject, scriptsDir) {
		return fmt.Sprintf(
			"session %s is addressable, so the route is /supervisor:restart %s — "+
				"a script the asking manager runs itself. Offering /reload-plugins "+
				"spends the operator's attention on a route the manager could "+
				"have taken. Replace the option, or re-run with --force if the "+
				"reload really is the only route.",
			subject, subject,
		), ""
	}
	return "", fmt.Sprintf(
		"no addressable session for %s — /reload-plugins is the remaining route",
		subject,
	)
}

// livenessRow is one session-liveness.py --list --json row (the subset the
// route rule reads).
type livenessRow struct {
	SessionID    string `json:"sessionId"`
	SessionIDAlt string `json:"session_id"`
	Alive        bool   `json:"alive"`
}

// subjectLive reports whether the session id (or prefix) is live. Unknown
// (unreadable probe, missing script, timeout) is false — Python's
// subject_live returns None, and the caller refuses only on a positive True.
func subjectLive(subject, scriptsDir string) bool {
	wanted := strings.ToLower(strings.TrimSpace(subject))
	if wanted == "" || scriptsDir == "" {
		return false
	}
	script := filepath.Join(scriptsDir, "session-liveness.py")
	if _, err := os.Stat(script); err != nil {
		return false
	}
	stdout, ok := runPythonScript(script, "--list", "--json")
	if !ok {
		return false
	}
	start := strings.Index(stdout, "[")
	if start < 0 {
		return false
	}
	var rows []livenessRow
	if err := json.Unmarshal([]byte(stdout[start:]), &rows); err != nil {
		return false
	}
	for _, row := range rows {
		sid := row.SessionID
		if sid == "" {
			sid = row.SessionIDAlt
		}
		if strings.HasPrefix(strings.ToLower(sid), wanted) {
			return row.Alive
		}
	}
	return false
}

// runPythonScript runs python3 <script> <args…> with a 20 s deadline and
// returns stdout plus whether the script exited 0.
func runPythonScript(script string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext( // #nosec G204 -- script path is a fixed sibling script, args are literals
		ctx, "python3", append([]string{script}, args...)...,
	)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	glog.V(2).Infof(
		"job=attention-ask action=python_script script=%s ok=%t stdout_bytes=%d stderr_bytes=%d",
		filepath.Base(script),
		err == nil,
		outBuf.Len(),
		errBuf.Len(),
	)
	if err != nil {
		return outBuf.String(), false
	}
	return outBuf.String(), true
}

// wideReachRefusal refuses a deciding card when the asking task waits on a
// wide-reach decision — ported from attention-ask.py's wide_reach_refusal.
//
// The resolver returns four verdicts and this function maps them:
//
//   - `pending`     -> refuse: the card asks for a wide-reach decision
//   - `scan-failed` -> refuse: the lookup failed, so we do not know
//   - `no-task`     -> allow: the scan ran and this producer has no task
//   - `none` / `accepted` -> allow
//
// A card with no options asks nothing (the announcement route), so it is
// allowed before every failure path including an unavailable resolver.
func wideReachRefusal(
	options []postOption,
	producerID, scriptsDir, root string,
) string {
	if len(options) == 0 {
		return ""
	}
	taskPath, scanErr := findTaskBySession(producerID, root)
	if scanErr != nil {
		if _, statErr := os.Stat(root); statErr != nil {
			// No vault root at all: a machine with no vault has no tasks — that
			// is no-task, not a failed scan (Python's resolve_for_session split).
			return ""
		}
		return fmt.Sprintf(
			"the wide-reach decision check failed (%v), so this card cannot be "+
				"verified. Re-run with --force if the card is deliberate.",
			scanErr,
		)
	}
	if taskPath == "" {
		return ""
	}
	if scriptsDir == "" {
		return "the wide-reach decision resolver is unavailable, so this card " +
			"cannot be checked. Re-run with --force if the card is deliberate."
	}
	script := filepath.Join(scriptsDir, "task-decision-resolver.py")
	if _, err := os.Stat(script); err != nil {
		return "the wide-reach decision resolver is unavailable, so this card " +
			"cannot be checked. Re-run with --force if the card is deliberate."
	}
	stdout, _ := runPythonScript(script, "resolve", "--task", taskPath)
	var result struct {
		Status string `json:"status"`
		Record string `json:"record"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		return fmt.Sprintf(
			"the wide-reach decision check failed (%v), so this card cannot be "+
				"verified. Re-run with --force if the card is deliberate.", err,
		)
	}
	switch result.Status {
	case "no-task", "none", "accepted":
		return ""
	case "pending":
		return fmt.Sprintf(
			"this card asks for a decision, and the asking task has a wide-reach "+
				"decision pending (%s). A one-way door with wide reach gets a "+
				"written decision record and an interactive talk-through, never a "+
				"board card — see `One-Way and Two-Way Door Decisions` § Where the "+
				"decision is made. Post the wait-only announcement instead, or "+
				"re-run with --force if the card is deliberate.",
			result.Record,
		)
	default:
		return fmt.Sprintf(
			"the wide-reach decision check could not run (%s), so this card "+
				"cannot be verified against the rule. Re-run with --force if the "+
				"card is deliberate.",
			result.Reason,
		)
	}
}

// taskDirNames are the per-vault task directory layouts (task-decision-resolver.py's
// TASK_DIR_PAIRS).
var taskDirNames = []string{"25 Tasks", "24 Tasks", "23 Tasks", "tasks", "Tasks"}

// findTaskBySession returns the in-progress/todo task file whose
// claude_session_id names sessionID — task-decision-resolver.py's
// find_task_by_session. A scan failure is an error; no match returns "".
func findTaskBySession(sessionID, root string) (string, error) {
	if sessionID == "" || root == "" {
		return "", nil
	}
	dirs, err := taskDirectories(root)
	if err != nil {
		return "", err
	}
	unreadable := 0
	for _, dir := range dirs {
		taskEntries, readErr := os.ReadDir(dir)
		if readErr != nil {
			return "", berrors.Wrapf(
				context.Background(), readErr, "cannot list %s", dir,
			)
		}
		for _, taskEntry := range taskEntries {
			if taskEntry.IsDir() || !strings.HasSuffix(taskEntry.Name(), ".md") {
				continue
			}
			path := filepath.Join(dir, taskEntry.Name())
			content, readFileErr := os.ReadFile(path)
			if readFileErr != nil {
				unreadable++
				continue
			}
			if taskMatchesSession(string(content), sessionID) {
				return path, nil
			}
		}
	}
	if unreadable > 0 {
		return "", berrors.Errorf(
			context.Background(), "%d task file(s) unreadable", unreadable,
		)
	}
	return "", nil
}

// taskDirectories returns every vault's existing task directory under root,
// deduplicated by file identity (macOS treats tasks/Tasks as one directory).
// No task directory at all is an incomplete scan, not an empty result.
func taskDirectories(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, berrors.Wrapf(
			context.Background(), err, "cannot list %s", root,
		)
	}
	vaults := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			vaults = append(vaults, filepath.Join(root, entry.Name()))
		}
	}
	sort.Strings(vaults)
	seenDirs := make([]os.FileInfo, 0)
	dirs := make([]string, 0, len(vaults))
	for _, vault := range vaults {
		for _, dirName := range taskDirNames {
			dir := filepath.Join(vault, dirName)
			info, statErr := os.Stat(dir)
			if statErr != nil || !info.IsDir() || sameAsAny(info, seenDirs) {
				continue
			}
			seenDirs = append(seenDirs, info)
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return nil, berrors.Errorf(
			context.Background(), "incomplete scan: no task directory under %s", root,
		)
	}
	return dirs, nil
}

// taskMatchesSession reports whether a task page's frontmatter names sessionID
// and is still in_progress or todo.
func taskMatchesSession(content, sessionID string) bool {
	front := parseSimpleFrontmatter(content)
	if strings.TrimSpace(front["claude_session_id"]) != sessionID {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(front["status"]))
	return status == "in_progress" || status == "todo"
}

// sameAsAny reports whether info names the same file as one of seen.
func sameAsAny(info os.FileInfo, seen []os.FileInfo) bool {
	for _, other := range seen {
		if os.SameFile(info, other) {
			return true
		}
	}
	return false
}

// parseSimpleFrontmatter reads top-level `key: value` pairs from a YAML
// frontmatter block. It mirrors task-decision-resolver.py's split_frontmatter:
// a missing or malformed block yields an empty map.
func parseSimpleFrontmatter(text string) map[string]string {
	front := map[string]string{}
	if !strings.HasPrefix(text, "---") {
		return front
	}
	parts := strings.SplitN(text, "---", 3)
	if len(parts) < 3 {
		return front
	}
	for _, line := range strings.Split(parts[1], "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		front[strings.TrimSpace(key)] = value
	}
	return front
}
