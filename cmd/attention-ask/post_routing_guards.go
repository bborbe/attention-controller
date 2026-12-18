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
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// supervisorScriptsDirEnv overrides the claude-supervisor scripts directory
// (the Python scripts' own dirname when run from the plugin).
const supervisorScriptsDirEnv = "ATTENTION_SUPERVISOR_SCRIPTS_DIR"

// vaultLookupTimeout bounds the vault-api lookup the wide-reach guard runs.
const vaultLookupTimeout = 30 * time.Second

// staleIndexThreshold is the vault-api index age above which the wide-reach
// lookup refuses rather than reading a stale list as "no task".
const staleIndexThreshold = 5 * time.Minute

// indexAgeReporter is the optional capability a vault-api client exposes when
// it can report how old the index behind its last list response was.
type indexAgeReporter interface {
	LastIndexAgeSeconds() (int64, bool)
}

// staleIndexError returns an error when the client's last list response carried
// an index age above staleIndexThreshold, so a stale or rebuilding index cannot
// read as "this session has no task".
func staleIndexError(client vaultapi.Client) error {
	reporter, ok := client.(indexAgeReporter)
	if !ok {
		return nil
	}
	age, seen := reporter.LastIndexAgeSeconds()
	if !seen || age <= int64(staleIndexThreshold/time.Second) {
		return nil
	}
	return berrors.Errorf(
		context.Background(),
		"vault-api index is stale: index_age_seconds=%d exceeds %d, "+
			"so a missing task may only mean the index is not ready",
		age, int64(staleIndexThreshold/time.Second),
	)
}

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
	cmd := exec.CommandContext( // #nosec G204 G702 -- script path is a fixed sibling script, args are literals
		ctx,
		"python3",
		append([]string{script}, args...)...,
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

// findTaskBySession returns the in-progress/todo task page whose
// claude_session_id names sessionID, as a path on disk — or "" when none.
//
// ⚠️ The rows come from vault-api's typed task list (`status`,
// `claude_session_id`, `path`, `vault`) — the page is never read and its
// frontmatter never parsed here. The returned path is the vault's configured
// path joined with the row's vault-relative `path`, which is what
// task-decision-resolver.py takes as `--task`. A vault-api failure is an error,
// never "no task".
func findTaskBySession(sessionID, root string) (string, error) {
	if sessionID == "" || root == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), vaultLookupTimeout)
	defer cancel()
	baseURL := vaultAPIURL()
	secret := strings.TrimSpace(os.Getenv("VAULT_API_SECRET"))
	vaults, err := vaultapi.ListVaults(ctx, baseURL, secret)
	if err != nil {
		return "", berrors.Wrap(ctx, err, "cannot list vaults")
	}
	underRoot := vaultsUnderRoot(vaults, root)
	if len(underRoot) == 0 {
		return "", berrors.Errorf(
			context.Background(), "incomplete scan: no configured vault under %s", root,
		)
	}
	client := vaultapi.NewClient(baseURL, secret)
	for _, vault := range underRoot {
		tasks, listErr := client.ListTasks(ctx, vaultapi.TaskFilter{Vault: vault.Name})
		if listErr != nil {
			return "", berrors.Wrapf(
				ctx, listErr, "cannot list tasks in vault %s", vault.Name,
			)
		}
		if staleErr := staleIndexError(client); staleErr != nil {
			return "", staleErr
		}
		for _, item := range tasks {
			if taskMatchesSession(item, sessionID) {
				return filepath.Join(vault.Path, item.Path), nil
			}
		}
	}
	return "", nil
}

// vaultsUnderRoot returns the configured vaults that live under root.
func vaultsUnderRoot(vaults []vaultapi.VaultInfo, root string) []vaultapi.VaultInfo {
	cleanRoot := canonicalPath(root)
	var out []vaultapi.VaultInfo
	for _, vault := range vaults {
		path := canonicalPath(vault.Path)
		if path == cleanRoot || strings.HasPrefix(path, cleanRoot+string(filepath.Separator)) {
			out = append(out, vault)
		}
	}
	return out
}

// canonicalPath resolves symlinks and makes p absolute, for path comparison.
// A path whose leaf does not exist is resolved through its longest existing
// ancestor, so a configured vault path that is absent on disk still matches the
// symlink-resolved form of an existing parent.
func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	abs = filepath.Clean(abs)
	existing := abs
	var tail []string
	for {
		if resolved, resolveErr := filepath.EvalSymlinks(existing); resolveErr == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return abs
		}
		tail = append([]string{filepath.Base(existing)}, tail...)
		existing = parent
	}
}

// taskMatchesSession reports whether a task row names sessionID and is still
// in_progress or todo. Surrounding quotes are stripped so a value vault-api
// carries quoted still matches the session id.
func taskMatchesSession(item vaultapi.TaskItem, sessionID string) bool {
	id := strings.Trim(strings.TrimSpace(item.ClaudeSessionID), `"'`)
	if id != sessionID {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(item.Status))
	return status == "in_progress" || status == "todo"
}

// vaultAPIURL reads VAULT_API_URL, falling back to the local vault-api service.
func vaultAPIURL() string {
	if value := strings.TrimSpace(os.Getenv("VAULT_API_URL")); value != "" {
		return value
	}
	return vaultapi.DefaultBaseURL
}
