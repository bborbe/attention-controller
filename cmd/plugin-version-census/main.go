// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command plugin-version-census is the Go port of claude-supervisor's
// plugin-version-census.py: which supervisor plugin version is each LIVE session
// serving.
//
// A plugin command body is read from disk when the session starts, so installing
// a newer plugin does not reach a session that is already running. This prints
// the fleet reading: how many live sessions are behind, which ones, and how to
// reach each.
//
//	installed: <ver> · live: N · stale: S [· unknown: U]
//	  <sid8>  loaded <ver>  <name>  <jump>
//
// The marker count is not the session count: the harness writes
// `.../<version>/.in_use/<pid>` at start, and a reload writes a NEW entry and
// never removes the old one, so one pid sits in several version directories at
// once. The reading is therefore the newest marker carrying a live pid, newest by
// mtime — never a count over the whole cache.
//
// Pane resolution (the `jump` target) and `--reload` — the one mutating mode,
// which types `/reload-plugins` into each stale pane and confirms the reload by
// the pid's newest `.in_use/<pid>` marker moving — are ported here too; the
// census itself stays read-only.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMarketplace = "claude-supervisor"
	defaultPlugin      = "supervisor"
)

// session is the subset of a live-session record this census reads.
type session struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	PID       int    `json:"pid"`
}

// row is one line of the census.
type row struct {
	SessionID   string  `json:"session_id"`
	Sid8        string  `json:"sid8"`
	Name        string  `json:"name"`
	PID         int     `json:"pid"`
	Loaded      string  `json:"loaded"`
	MarkerMtime float64 `json:"marker_mtime"`
	State       string  `json:"state"`
	Pane        string  `json:"pane,omitempty"`
	Jump        string  `json:"jump,omitempty"`
}

// lever is the --reload summary carried into the JSON payload and the footer.
type lever struct {
	Reached int                     `json:"reached"`
	Results map[string]reloadResult `json:"results"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("plugin-version-census", flag.ContinueOnError)
	flags.SetOutput(errOut)
	asJSON := flags.Bool("json", false, "emit the rows as JSON")
	reload := flags.Bool(
		"reload",
		false,
		"THE LEVER: type /reload-plugins into every stale session's pane, then re-read",
	)
	marketplace := flags.String("marketplace", defaultMarketplace, "")
	plugin := flags.String("plugin", defaultPlugin, "")
	cacheDir := flags.String("cache-dir", defaultCacheDir(), "")
	installedJSON := flags.String("installed-json", defaultInstalledJSON(), "")
	sessionsJSON := flags.String(
		"sessions-json",
		"",
		"read the live-session records from this file instead of a liveness probe",
	)
	liveness := flags.String(
		"liveness",
		"",
		"path to session-liveness.py to run for live sessions (ignored with --sessions-json)",
	)
	noPanes := flags.Bool("no-panes", false, "skip pane resolution (no jump targets)")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	if *reload && *noPanes {
		fmt.Fprintln(errOut, "--reload needs pane resolution; --no-panes disables it")
		return 2
	}

	installed := installedVersion(*installedJSON, *plugin, *marketplace)

	sessions, err := readSessions(*sessionsJSON, *liveness)
	if err != nil {
		fmt.Fprintln(errOut, err.Error())
		return 2
	}

	rows := census(sessions, installed, *cacheDir, *marketplace, *plugin)

	stale := staleRows(rows)
	panes, paneResolved, paneReadFailed := resolvePanes(stale, *noPanes, errOut)

	var reloadSummary *lever
	if *reload {
		reloadSummary = runReload(
			stale,
			paneReadFailed,
			*asJSON,
			*cacheDir,
			*marketplace,
			*plugin,
			out,
		)
		// Re-read after the lever so the delta is measured, not inferred.
		rows = census(sessions, installed, *cacheDir, *marketplace, *plugin)
		if paneResolved {
			attachPanes(staleRows(rows), panes)
		}
	}

	if *asJSON {
		return emitJSON(installed, rows, reloadSummary, out, errOut)
	}
	fmt.Fprintln(out, render(rows, installed))
	if reloadSummary != nil {
		fmt.Fprintf(out, "lever: reached %d pane(s)\n", reloadSummary.Reached)
	}
	return 0
}

// resolvePanes attaches the jump target to each stale row. It returns the pane
// map and whether pane resolution ran; a failed pane read says so once on
// stderr and leaves every row without a jump target.
func resolvePanes(
	stale []*row,
	noPanes bool,
	errOut io.Writer,
) (map[int]string, bool, bool) {
	if len(stale) == 0 || noPanes {
		return nil, false, false
	}
	pids := make([]int, 0, len(stale))
	for _, row := range stale {
		if row.PID > 0 {
			pids = append(pids, row.PID)
		}
	}
	panes, ok := panesForPIDs(pids)
	if !ok {
		// The pane read failed. Say so once, and do not let the per-row
		// fallback print `no resolvable pane` — that string would be a
		// measurement this run did not take.
		fmt.Fprintln(
			errOut,
			"pane read failed (wezterm or ps unreachable) — no jump targets resolved",
		)
		attachPanes(stale, nil)
		return nil, false, true
	}
	attachPanes(stale, panes)
	return panes, true, false
}

// runReload types /reload-plugins into every stale row's pane and returns the
// lever summary. Human mode prints one line per stale row.
func runReload(
	stale []*row,
	paneReadFailed bool,
	asJSON bool,
	cacheDir, marketplace, plugin string,
	out io.Writer,
) *lever {
	results := map[string]reloadResult{}
	reached := 0
	if paneReadFailed {
		// The pane read failed: the single stderr line already named the cause,
		// so do not repeat a per-row `no resolvable pane` verdict this run did
		// not measure. The lever results still carry the failure for --json.
		for _, row := range stale {
			results[row.SessionID] = reloadResult{
				OK:  false,
				Why: "pane read failed (wezterm or ps unreachable)",
			}
		}
		return &lever{Reached: reached, Results: results}
	}
	for _, row := range stale {
		if row.Pane == "" {
			results[row.SessionID] = reloadResult{OK: false, Why: "no resolvable pane"}
			continue
		}
		result := reloadPane(row.Pane, row.PID, cacheDir, marketplace, plugin)
		results[row.SessionID] = result
		if result.OK {
			reached++
		}
	}
	if !asJSON {
		for _, row := range stale {
			result := results[row.SessionID]
			verdict := "not reloaded"
			if result.OK {
				verdict = "reloaded"
			}
			pane := row.Pane
			if pane == "" {
				pane = "—"
			}
			fmt.Fprintf(
				out,
				"  %s  pane %s  %s  (%s)\n",
				row.Sid8,
				pane,
				verdict,
				result.Why,
			)
		}
	}
	return &lever{Reached: reached, Results: results}
}

// emitJSON writes the census payload, with the lever block when a reload ran.
func emitJSON(
	installed string,
	rows []row,
	reloadSummary *lever,
	out, errOut io.Writer,
) int {
	payload := map[string]interface{}{"installed": installed, "rows": rows}
	if reloadSummary != nil {
		payload["lever"] = reloadSummary
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintf(errOut, "encode census: %v\n", err)
		return 2
	}
	fmt.Fprintln(out, string(encoded))
	return 0
}

// staleRows returns the stale rows of a census, preserving order.
func staleRows(rows []row) []*row {
	stale := make([]*row, 0, len(rows))
	for i := range rows {
		if rows[i].State == "stale" {
			stale = append(stale, &rows[i])
		}
	}
	return stale
}

// attachPanes sets each stale row's pane and jump target from the resolved map.
func attachPanes(stale []*row, panes map[int]string) {
	for _, row := range stale {
		pane := panes[row.PID]
		row.Pane = pane
		if pane != "" {
			row.Jump = "/supervisor:jump " + pane
		} else {
			row.Jump = ""
		}
	}
}

func defaultCacheDir() string {
	return expandHome("~/.claude/plugins/cache")
}

func defaultInstalledJSON() string {
	return expandHome("~/.claude/plugins/installed_plugins.json")
}

func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// installedVersion reads the version the next session will load: the basename of
// the plugin's installPath (what the cache actually holds), or "" when unreadable.
func installedVersion(path, plugin, marketplace string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var data struct {
		Plugins map[string][]struct {
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return ""
	}
	entries := data.Plugins[plugin+"@"+marketplace]
	if len(entries) == 0 {
		return ""
	}
	install := strings.TrimRight(entries[0].InstallPath, "/")
	if install == "" {
		return ""
	}
	return filepath.Base(install)
}

// readSessions resolves the live-session records: from a file when given, else by
// running the liveness probe. A probe that cannot be run or parsed is an error,
// never an empty list — an empty list from a FAILED probe would render
// `live: 0 · stale: 0`, a clean fleet from a probe that never ran. An explicit
// `--sessions-json` holding `[]` is a genuine empty fleet (the Python reads it the
// same way) and is returned as such.
func readSessions(sessionsJSON, liveness string) ([]session, error) {
	if sessionsJSON != "" {
		raw, err := os.ReadFile(sessionsJSON)
		if err != nil {
			return nil, fmt.Errorf("could not read %s: %w", sessionsJSON, err)
		}
		var sessions []session
		if err := json.Unmarshal(raw, &sessions); err != nil {
			return nil, fmt.Errorf("%s must hold a list of session records: %w", sessionsJSON, err)
		}
		return sessions, nil
	}
	if liveness == "" {
		return nil, fmt.Errorf(
			"no live-session source: pass --sessions-json <file> or --liveness <session-liveness.py>",
		)
	}
	if _, err := os.Stat(liveness); err != nil {
		return nil, fmt.Errorf("session-liveness.py not found at %s", liveness)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext( // #nosec G204 -- path is an operator-provided flag, not untrusted input
		ctx,
		"python3",
		liveness,
		"--list",
		"--json",
	)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("session-liveness.py failed: %w", err)
	}
	var sessions []session
	if err := json.Unmarshal(output, &sessions); err != nil {
		return nil, fmt.Errorf("session-liveness.py emitted unparseable JSON: %w", err)
	}
	return sessions, nil
}

// marker is a found `.in_use/<pid>` marker: its version and mtime.
type marker struct {
	Version string
	Mtime   float64
}

// newestMarker returns the newest `.in_use/<pid>` marker for one pid, or nil.
// Newest by mtime; on an mtime tie the first hit in glob order wins — the same
// first-max the Python's `max(..., key=mtime)` returns, since glob order and the
// Python's hit order are both lexicographic on the path. The tie is genuinely
// ambiguous and is deliberately NOT resolved by comparing version strings: a
// `(mtime, version)` sort would pick `0.9.0` over `0.114.1`, a wrong answer that
// reads as a measurement.
func newestMarker(cacheDir, marketplace, plugin string, pid int) *marker {
	if pid <= 0 {
		return nil
	}
	pattern := filepath.Join(cacheDir, marketplace, plugin, "*", ".in_use", strconv.Itoa(pid))
	hits, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	var best *marker
	for _, path := range hits {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		mtime := float64(info.ModTime().UnixNano()) / 1e9
		// .../<version>/.in_use/<pid> → version is three levels up.
		version := filepath.Base(filepath.Dir(filepath.Dir(path)))
		if best == nil || mtime > best.Mtime {
			best = &marker{Version: version, Mtime: mtime}
		}
	}
	return best
}

// census builds one row per live session.
func census(sessions []session, installed, cacheDir, marketplace, plugin string) []row {
	rows := make([]row, 0, len(sessions))
	for _, s := range sessions {
		var loaded string
		var mtime float64
		if m := newestMarker(cacheDir, marketplace, plugin, s.PID); m != nil {
			loaded, mtime = m.Version, m.Mtime
		}
		var state string
		switch {
		case loaded == "" || installed == "":
			state = "unknown"
		case loaded != installed:
			state = "stale"
		default:
			state = "current"
		}
		sid := s.SessionID
		sid8 := sid
		if len(sid8) > 8 {
			sid8 = sid8[:8]
		}
		rows = append(rows, row{
			SessionID:   sid,
			Sid8:        sid8,
			Name:        s.Name,
			PID:         s.PID,
			Loaded:      loaded,
			MarkerMtime: mtime,
			State:       state,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if (rows[i].State == "stale") != (rows[j].State == "stale") {
			return rows[i].State == "stale"
		}
		if rows[i].Loaded != rows[j].Loaded {
			return rows[i].Loaded < rows[j].Loaded
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

// render builds the human report: a header plus one line per stale session. A
// stale session with no resolved pane renders `—` as its jump target.
func render(rows []row, installed string) string {
	stale := 0
	unknown := 0
	for _, r := range rows {
		switch r.State {
		case "stale":
			stale++
		case "unknown":
			unknown++
		}
	}
	head := fmt.Sprintf(
		"installed: %s · live: %d · stale: %d",
		orUnknown(installed),
		len(rows),
		stale,
	)
	if unknown > 0 {
		head += fmt.Sprintf(" · unknown: %d", unknown)
	}
	lines := []string{head}
	for _, r := range rows {
		if r.State == "stale" {
			jump := r.Jump
			if jump == "" {
				jump = "—"
			}
			lines = append(
				lines,
				fmt.Sprintf("  %s  loaded %s  %s  %s", r.Sid8, r.Loaded, r.Name, jump),
			)
		}
	}
	return strings.Join(lines, "\n")
}

func orUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}
