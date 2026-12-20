// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command census-manager-mode is the Go port of claude-supervisor's
// census-manager-mode.py: a topic or goal manager must never be running headless.
//
// A headless (sdk-cli) manager has no tab, no pane and no jump link, so the board
// shows it Live and offers nothing to click. This detector names every live
// sdk-cli session that owns a topic or goal page — it never decides what should
// happen, it only names what is true now.
//
// The pages are read from vault-api's typed list endpoints, never parsed from
// the vault's files: vault-api is the one definition of a page, and a reader
// that parses frontmatter itself is a second definition that drifts.
//
//	exit 0   clean — no live sdk-cli session owns a topic or goal page
//	exit 1   at least one DEFECT line printed
//	exit 2   the registry, the liveness probe or the vault could not be read — a
//	         refusal, never a clean census
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

const (
	headlessEntrypoint = "sdk-cli"
	probeTimeout       = 30 * time.Second
	// vaultAPITimeout bounds the whole vault-api read: the vault list plus the
	// three typed lists.
	vaultAPITimeout = 60 * time.Second
	// staleIndexThreshold is the vault-api index age above which the census
	// refuses instead of trusting a list that may not yet contain a live
	// manager's page — a stale or rebuilding index must not read as a clean
	// fleet.
	staleIndexThreshold = 5 * time.Minute
)

// indexAgeReporter is the optional capability a vault-api client exposes when
// it can report how old the index behind its last list response was.
type indexAgeReporter interface {
	LastIndexAgeSeconds() (int64, bool)
}

var (
	terminal = map[string]bool{"completed": true, "aborted": true}
	nulls    = map[string]bool{"": true, "~": true, "null": true, "none": true, "nil": true}
)

// page is one scanned vault page: its kind, name and session ids.
type page struct {
	kind string
	name string
	sids map[string]bool
}

// liveRecord is the subset of a live-session record this census reads.
type liveRecord struct {
	SessionID string `json:"sessionId"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("census-manager-mode", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	vault := flags.String("vault", "", "the vault ROOT path")
	sessionsDir := flags.String("sessions-dir", defaultSessionsDir(), "the identity registry")
	liveJSON := flags.String("live-json", "", "read the live-session list from this file")
	liveness := flags.String("liveness", "", "path to the liveness probe (runs --list --json)")
	vaultAPIURL := flags.String(
		"vault-api-url", defaultVaultAPIURL(), "base URL of the vault-api service",
	)
	vaultAPISecret := flags.String(
		"vault-api-secret",
		strings.TrimSpace(os.Getenv("VAULT_API_SECRET")),
		"shared secret sent as X-Gateway-Secret to vault-api",
	)
	if err := flags.Parse(args); err != nil {
		fmt.Fprintf(errOut, "census-manager-mode: %v\n", err)
		return 2
	}
	if *vault == "" {
		fmt.Fprintln(errOut, "census-manager-mode REFUSED: --vault is required")
		return 2
	}
	if info, err := os.Stat(*vault); err != nil || !info.IsDir() {
		fmt.Fprintf(errOut, "manager-mode census REFUSED: vault not found: %s\n", *vault)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), vaultAPITimeout)
	defer cancel()
	vaultName, err := vaultNameForPath(ctx, *vaultAPIURL, *vaultAPISecret, *vault)
	if err != nil {
		fmt.Fprintf(errOut, "manager-mode census REFUSED: %v\n", err)
		return 2
	}

	live, err := readLive(*liveJSON, *liveness)
	if err != nil {
		fmt.Fprintf(errOut, "manager-mode census REFUSED: %v\n", err)
		return 2
	}
	entrypoints, err := readEntrypoints(*sessionsDir)
	if err != nil {
		fmt.Fprintf(
			errOut,
			"manager-mode census REFUSED: the identity registry is unreadable: %s\n",
			*sessionsDir,
		)
		return 2
	}

	client := vaultapi.NewClient(*vaultAPIURL, *vaultAPISecret)
	bySession, err := scan(ctx, client, vaultName)
	if err != nil {
		fmt.Fprintf(errOut, "manager-mode census REFUSED: %v\n", err)
		return 2
	}
	defects := findDefects(live, entrypoints, bySession)
	for _, d := range defects {
		fmt.Fprintf(out, "%s %s DEFECT manager-running-headless\n", d.sid, d.subject)
	}
	if len(defects) > 0 {
		fmt.Fprintf(errOut, "manager-mode census: %d headless manager(s) — each is invisible and "+
			"unreachable; see docs/fleet-surface.md § Spawn a worker item 6\n", len(defects))
		return 1
	}
	fmt.Fprintf(
		out,
		"manager-mode census ok: %d live session(s), none a headless manager\n",
		len(live),
	)
	return 0
}

// staleIndexError returns an error when the client's most recent list response
// carried an index age above staleIndexThreshold, and nil otherwise (including
// when the client cannot report an age at all). It is checked after EACH list
// call in scan, because each response carries its own age: a stale topics or
// goals response must not be masked by a fresh tasks response.
func staleIndexError(client vaultapi.Client) error {
	reporter, ok := client.(indexAgeReporter)
	if !ok {
		return nil
	}
	age, seen := reporter.LastIndexAgeSeconds()
	if !seen || age <= int64(staleIndexThreshold/time.Second) {
		return nil
	}
	return fmt.Errorf(
		"vault-api index is stale: index_age_seconds=%d exceeds %d, "+
			"so a clean census may only mean the index is not ready",
		age, int64(staleIndexThreshold/time.Second),
	)
}

// defaultVaultAPIURL reads VAULT_API_URL, falling back to the local service.
func defaultVaultAPIURL() string {
	if value := strings.TrimSpace(os.Getenv("VAULT_API_URL")); value != "" {
		return value
	}
	return vaultapi.DefaultBaseURL
}

// vaultNameForPath resolves the vault-api vault name of the vault at vaultPath.
//
// ⚠️ The comparison is canonical on both sides: vault-api's configured path may
// carry a symlink (e.g. an Obsidian alias) that the caller's path does not.
func vaultNameForPath(
	ctx context.Context,
	baseURL, gatewaySecret, vaultPath string,
) (string, error) {
	vaults, err := vaultapi.ListVaults(ctx, baseURL, gatewaySecret)
	if err != nil {
		return "", fmt.Errorf("vault-api vault list unreadable: %w", err)
	}
	wanted := canonicalPath(vaultPath)
	for _, v := range vaults {
		if canonicalPath(v.Path) == wanted {
			return v.Name, nil
		}
	}
	return "", fmt.Errorf("vault %s is not served by vault-api", vaultPath)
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

func defaultSessionsDir() string {
	if value := strings.TrimSpace(os.Getenv("SUPERVISOR_SESSIONS_DIR")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".claude/sessions"
	}
	return filepath.Join(home, ".claude", "sessions")
}

// readEntrypoints reads the identity registry: {sessionId: entrypoint}. An
// unreadable registry is an error (a refusal), never an empty map.
func readEntrypoints(dir string) (map[string]string, error) {
	// os.ReadDir, not filepath.Glob: Glob swallows an unreadable directory
	// (returns nil, nil), which would render a clean census instead of the
	// documented exit-2 refusal.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	found := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading registry %s: %w", path, err)
		}
		var record struct {
			SessionID  string `json:"sessionId"`
			Entrypoint string `json:"entrypoint"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, fmt.Errorf("parsing registry %s: %w", path, err)
		}
		if record.SessionID != "" {
			found[record.SessionID] = record.Entrypoint
		}
	}
	return found, nil
}

// readLive returns the live sessions: from --live-json when given, else by
// running the liveness probe. A probe that cannot run/parse is an error.
func readLive(liveJSON, liveness string) (map[string]liveRecord, error) {
	var records []liveRecord
	var err error
	if liveJSON != "" {
		records, err = readLiveFile(liveJSON)
	} else {
		records, err = readLiveProbe(liveness)
	}
	if err != nil {
		return nil, err
	}
	live := make(map[string]liveRecord, len(records))
	for _, r := range records {
		if r.SessionID != "" {
			live[r.SessionID] = r
		}
	}
	return live, nil
}

// readLiveFile reads the live-session records from a JSON file.
func readLiveFile(path string) ([]liveRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("live-session file unreadable: %w", err)
	}
	var records []liveRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("live-session file unreadable: %w", err)
	}
	return records, nil
}

// readLiveProbe runs the liveness probe's `--list --json` and decodes its output.
func readLiveProbe(liveness string) ([]liveRecord, error) {
	if liveness == "" {
		return nil, errors.New(
			"no live-session source: pass --live-json <file> or --liveness <probe>",
		)
	}
	if _, err := os.Stat(liveness); err != nil {
		return nil, fmt.Errorf("liveness probe not found at %s", liveness)
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		"python3",
		liveness,
		"--list",
		"--json",
	) // #nosec G204 -- operator-provided path
	output, err := cmd.Output()
	if err != nil {
		return nil, errors.New("the liveness probe could not be read")
	}
	glog.V(2).Infof("job=census-manager-mode action=liveness_probe bytes=%d", len(output))
	var records []liveRecord
	if err := json.Unmarshal(output, &records); err != nil {
		return nil, errors.New("the liveness probe could not be read")
	}
	return records, nil
}

// scan reads every non-terminal page of the vault from vault-api and indexes
// it by session id. A failed list read is an error — a silently skipped page
// could hide a headless manager (false clean).
func scan(
	ctx context.Context,
	client vaultapi.Client,
	vault string,
) (map[string][]page, error) {
	bySession := make(map[string][]page)

	topics, err := client.ListTopics(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading vault-api topics failed: %w", err)
	}
	if staleErr := staleIndexError(client); staleErr != nil {
		return nil, staleErr
	}
	for _, item := range topics {
		addTypedPage(
			bySession, vault, "topic", item.Vault, item.Status,
			item.Title, item.ClaudeSessionID, item.MetricsSessions,
		)
	}

	goals, err := client.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading vault-api goals failed: %w", err)
	}
	if staleErr := staleIndexError(client); staleErr != nil {
		return nil, staleErr
	}
	for _, item := range goals {
		addTypedPage(
			bySession, vault, "goal", item.Vault, item.Status,
			item.Title, item.ClaudeSessionID, item.MetricsSessions,
		)
	}

	tasks, err := client.ListTasks(ctx, vaultapi.TaskFilter{Vault: vault})
	if err != nil {
		return nil, fmt.Errorf("reading vault-api tasks failed: %w", err)
	}
	if staleErr := staleIndexError(client); staleErr != nil {
		return nil, staleErr
	}
	for _, item := range tasks {
		addTypedPage(
			bySession, vault, "task", item.Vault, item.Status,
			item.Title, item.ClaudeSessionID, item.MetricsSessions,
		)
	}

	sortPagesBySession(bySession)
	return bySession, nil
}

// addTypedPage indexes one typed topic, goal or task row when it belongs to
// vault and is not terminal.
func addTypedPage(
	bySession map[string][]page,
	vault, kind, itemVault, status, title, sessionID string,
	metrics []string,
) {
	if itemVault != vault || terminal[status] {
		return
	}
	addPage(bySession, page{
		kind: kind,
		name: title,
		sids: sessionIDs(sessionID, metrics),
	})
}

// sortPagesBySession orders each session's pages by kind then name, so the
// defect output is deterministic.
func sortPagesBySession(bySession map[string][]page) {
	for sid := range bySession {
		sort.Slice(bySession[sid], func(i, j int) bool {
			if bySession[sid][i].kind != bySession[sid][j].kind {
				return bySession[sid][i].kind < bySession[sid][j].kind
			}
			return bySession[sid][i].name < bySession[sid][j].name
		})
	}
}

// addPage indexes one page under every session id it records.
func addPage(bySession map[string][]page, p page) {
	for sid := range p.sids {
		bySession[sid] = append(bySession[sid], p)
	}
}

// sessionIDs returns every session id a page records — the typed
// `claude_session_id` plus the typed `metrics_sessions` session ids — skipping
// empty and YAML-null spellings. Surrounding quotes are stripped so a value
// vault-api carries quoted still matches the live-session id.
func sessionIDs(primary string, metrics []string) map[string]bool {
	ids := make(map[string]bool)
	for _, raw := range append([]string{primary}, metrics...) {
		id := strings.Trim(strings.TrimSpace(raw), `"'`)
		if nulls[strings.ToLower(id)] {
			continue
		}
		ids[id] = true
	}
	return ids
}

// defect is one headless manager finding.
type defect struct {
	sid     string
	subject string
}

// findDefects returns every (session_id, subject) whose live session is headless
// on a topic or goal page, sorted by session id.
func findDefects(
	live map[string]liveRecord,
	entrypoints map[string]string,
	bySession map[string][]page,
) []defect {
	sids := make([]string, 0, len(live))
	for sid := range live {
		sids = append(sids, sid)
	}
	sort.Strings(sids)
	var out []defect
	for _, sid := range sids {
		if entrypoints[sid] != headlessEntrypoint {
			continue
		}
		for _, p := range bySession[sid] {
			if p.kind == "topic" || p.kind == "goal" {
				out = append(out, defect{sid: sid, subject: p.name})
			}
		}
	}
	return out
}
