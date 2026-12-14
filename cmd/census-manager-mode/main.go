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
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/golang/glog"
)

const (
	headlessEntrypoint = "sdk-cli"
	probeTimeout       = 30 * time.Second
)

var (
	topicDirs = []string{"23 Topics", "22 Topics"}
	goalDirs  = []string{"24 Goals", "23 Goals"}
	taskDirs  = []string{"25 Tasks", "24 Tasks"}
	terminal  = map[string]bool{"completed": true, "aborted": true}
	nulls     = map[string]bool{"": true, "~": true, "null": true, "none": true, "nil": true}

	fmRe = regexp.MustCompile(`(?s)^---\r?\n(.*?)\r?\n---`)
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
	if len(pageDirs(*vault)) == 0 {
		fmt.Fprintf(errOut, "manager-mode census REFUSED: no topic, goal or task page directory "+
			"under %s; a vault this script cannot read must not read as a fleet with no "+
			"headless managers\n", *vault)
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

	bySession, err := scan(*vault)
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

// pageDirs returns the page directories that exist under vault.
func pageDirs(vault string) []string {
	var dirs []string
	for _, group := range [][]string{topicDirs, goalDirs, taskDirs} {
		for _, name := range group {
			if info, err := os.Stat(filepath.Join(vault, name)); err == nil && info.IsDir() {
				dirs = append(dirs, filepath.Join(vault, name))
			}
		}
	}
	return dirs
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

// scan reads every non-terminal page and indexes it by session id.
func scan(vault string) (map[string][]page, error) {
	bySession := make(map[string][]page)
	groups := []struct {
		kind string
		dirs []string
	}{
		{"topic", topicDirs},
		{"goal", goalDirs},
		{"task", taskDirs},
	}
	for _, group := range groups {
		for _, dirname := range group.dirs {
			if err := scanDir(vault, group.kind, dirname, bySession); err != nil {
				return nil, err
			}
		}
	}
	return bySession, nil
}

// scanDir reads one page directory and indexes its non-terminal pages. A
// directory that does not exist is skipped; any other read error is returned —
// a silently skipped page could hide a headless manager (false clean).
func scanDir(vault, kind, dirname string, bySession map[string][]page) error {
	directory := filepath.Join(vault, dirname)
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading page directory %s: %w", directory, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".md") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, filename := range names {
		path := filepath.Join(directory, filename)
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading page %s: %w", path, err)
		}
		fm := frontmatter(string(raw))
		if terminal[scalar(fm, "status")] {
			continue
		}
		p := page{
			kind: kind,
			name: strings.TrimSuffix(filename, ".md"),
			sids: sessionIDs(fm),
		}
		for sid := range p.sids {
			bySession[sid] = append(bySession[sid], p)
		}
	}
	return nil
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

// frontmatter returns the frontmatter block, or "" when there is none.
func frontmatter(text string) string {
	if m := fmRe.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

// scalar reads a top-level `key: value` from frontmatter; YAML null spellings
// read as "".
func scalar(fm, key string) string {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `:[ \t]*(.*)$`)
	m := re.FindStringSubmatch(fm)
	if m == nil {
		return ""
	}
	return cleanScalar(m[1])
}

// cleanScalar trims a YAML scalar value of surrounding whitespace and quotes,
// returning "" for the YAML null spellings.
func cleanScalar(raw string) string {
	value := strings.TrimSpace(raw)
	value = strings.Trim(value, `"`)
	value = strings.Trim(value, `'`)
	if nulls[strings.ToLower(value)] {
		return ""
	}
	return value
}

// sessionIDs returns every session id the page records — `claude_session_id`
// plus `metrics_sessions[].session_id`. It mirrors the repo's
// frontmatterMetricsSessionIDs: once `metrics_sessions:` is seen, any line that
// continues the list (a `-` item at any indent, or an indented continuation)
// is read — so an unindented `- session_id:` is not dropped.
func sessionIDs(fm string) map[string]bool {
	ids := make(map[string]bool)
	if primary := scalar(fm, "claude_session_id"); primary != "" {
		ids[primary] = true
	}
	inList := false
	for _, rawLine := range strings.Split(fm, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if !inList {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != "metrics_sessions" {
				continue
			}
			if strings.TrimSpace(value) == "[]" {
				break
			}
			inList = true
			continue
		}
		if !lineContinuesList(line) {
			break
		}
		if id, ok := metricsSessionIDFromLine(line); ok {
			ids[id] = true
		}
	}
	return ids
}

// lineContinuesList reports whether a frontmatter line still belongs to the
// metrics_sessions list: a blank line, a `-` item, or an indented continuation.
func lineContinuesList(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "-") ||
		strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
}

// metricsSessionIDFromLine returns the session id on one metrics_sessions list
// line, or ok false for a line carrying another field (started_at) or none.
func metricsSessionIDFromLine(line string) (string, bool) {
	name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok {
		return "", false
	}
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "-"))
	if name != "session_id" {
		return "", false
	}
	id := cleanScalar(value)
	return id, id != ""
}
