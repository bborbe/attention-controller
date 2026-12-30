// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

const (
	// defaultRoundSeconds is the manager-first gate's default round window.
	defaultRoundSeconds = 900

	// fleetSubject and fleetBranch name the fleet manager rung.
	fleetSubject = "Fleet Manager"
	fleetBranch  = "fleet"

	// askedCarrierSuffix / answerCarrierSuffix are the per-worker carrier files
	// the manager-first gate reads and writes under the attention state dir.
	askedCarrierSuffix  = ".asked.json"
	answerCarrierSuffix = ".answer.json"

	// managerRootName is the Fleet Manager's registry name.
	managerRootName = "Fleet Manager"
	// managerColour is the orange colour that marks a manager session.
	managerColour = "orange"
)

// manager-first gate state vocabulary (attention-ask.py FLEET_UNOWNED / FLEET_UNKNOWN).
var fleetUnownedStates = map[string]struct{}{
	"UNARMED": {}, "STOPPED": {}, "EXITED": {},
}

var fleetUnknownStates = map[string]struct{}{
	"INVALID": {},
}

var (
	managerSuffixPattern     = regexp.MustCompile(`(?i)\s+manager$`)
	tierManagerSuffixPattern = regexp.MustCompile(`(?i)\s+(goal|topic)\s+manager$`)
	leadingDecorationPattern = regexp.MustCompile(`^[^\p{L}\p{N}_(]+`)
	whitespaceRunPattern     = regexp.MustCompile(`\s+`)
)

// managerClock is the clock the gate reads for asked_at/round comparisons.
var managerClock = libtime.NewCurrentDateTime()

// managerFirstVerdict is the pure manager-first gate — ported verbatim from
// attention-ask.py's manager_first_verdict. It returns (accept, reason).
//
// accept=false means refuse and route. UNKNOWN NEVER LICENCES A POST: an
// unreadable tier, an unreadable fleet state and a missing record all refuse,
// and a refusal always delivers, so being wrong costs a routed question, never
// a lost one.
func managerFirstVerdict(
	isWorker, operatorOnly, declined, answered bool,
	askedAt *float64,
	roundSeconds int,
	now float64,
	tier, fleetState string,
) (bool, string) {
	if !isWorker {
		return true, "not-a-worker"
	}
	if operatorOnly {
		return true, "operator-only-by-form"
	}
	if declined {
		return true, "manager-declined"
	}
	if tier == "fleet" {
		if _, ok := fleetUnownedStates[fleetState]; ok {
			return true, "no-manager-live"
		}
	}
	if tier == "" || tier == "unknown" {
		return false, "manager-unknown"
	}
	if tier == "fleet" {
		if _, unknown := fleetUnknownStates[fleetState]; fleetState == "" || unknown {
			return false, "manager-liveness-unknown"
		}
	}
	if askedAt != nil {
		if answered {
			return false, "manager-answered"
		}
		round := roundSeconds
		if round == 0 {
			round = defaultRoundSeconds
		}
		if (now - *askedAt) >= float64(round) {
			return true, "manager-silent-one-round"
		}
		return false, "manager-asked-not-yet-a-round"
	}
	label := tier
	if label == "" {
		label = "unknown"
	}
	return false, "manager-live:" + label
}

// keeperTag is the context stamp that makes the gate's decision auditable —
// `keeper=<tier>/<sid>/<loop> tier=<operator|manager>`.
func keeperTag(tier, managerSID, fleetState string) string {
	loop := fleetState
	keeperTier := tier
	if keeperTier == "" {
		keeperTier = "unknown"
	}
	sid := managerSID
	if sid == "" {
		sid = "-"
	}
	if loop == "" {
		loop = "-"
	}
	tierWord := "tier=operator"
	if tier == "goal" || tier == "topic" || tier == "fleet" {
		tierWord = "tier=manager"
	}
	return fmt.Sprintf("keeper=%s/%s/%s %s", keeperTier, sid, loop, tierWord)
}

// carrierPath is the per-worker carrier file path.
func carrierPath(producerID, suffix string) string {
	return filepath.Join(attentionStateDir(), producerID+suffix)
}

// readCarrier returns the carrier record as a map, or nil when absent or
// unreadable (None is UNKNOWN, never a verdict).
func readCarrier(producerID, suffix string) map[string]any {
	if producerID == "" {
		return nil
	}
	raw, err := os.ReadFile(carrierPath(producerID, suffix))
	if err != nil {
		return nil
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil
	}
	return record
}

// writeCarrier writes one carrier atomically (pid-suffixed temp then rename),
// best-effort.
func writeCarrier(producerID, suffix string, record map[string]any) bool {
	if producerID == "" {
		return false
	}
	dir := attentionStateDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return false
	}
	path := carrierPath(producerID, suffix)
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	data, err := json.Marshal(record)
	if err != nil {
		return false
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

// recordAsked stamps that one question was routed to a manager, keyed by
// dedup_key (condition (d)).
func recordAsked(producerID, dedupKey, managerSessionID string, roundSeconds int) bool {
	record := readCarrier(producerID, askedCarrierSuffix)
	if record == nil {
		record = map[string]any{}
	}
	questions, _ := record["questions"].(map[string]any)
	if questions == nil {
		questions = map[string]any{}
	}
	questions[dedupKey] = map[string]any{
		"manager_session_id": managerSessionID,
		"round_seconds":      roundSeconds,
		"asked_at":           float64(managerClock.Now().Time().UnixNano()) / 1e9,
	}
	return writeCarrier(producerID, askedCarrierSuffix, map[string]any{"questions": questions})
}

// workerManagerDir resolves the worker-manager registration directory, matching
// gate-owner-filter.py's overrides.
func workerManagerDir() string {
	for _, name := range []string{"SUPERVISOR_WORKER_MANAGER_DIR", "WORKER_MANAGER_STATE_DIR"} {
		if dir := strings.TrimSpace(os.Getenv(name)); dir != "" {
			return expandHomeDir(dir)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "state", "worker-manager")
}

func expandHomeDir(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// sessionsDir is CLAUDE_SESSIONS_DIR or ~/.claude/sessions.
func sessionsDir() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_SESSIONS_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "sessions")
}

// projectsDir is CLAUDE_PROJECTS_DIR or ~/.claude/projects.
func projectsDir() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_PROJECTS_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// registryEntry is the session registry record for sessionID, or nil.
func registryEntry(sessionID string) map[string]any {
	if sessionID == "" {
		return nil
	}
	paths, err := filepath.Glob(filepath.Join(sessionsDir(), "*.json"))
	if err != nil {
		return nil
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue
		}
		if sid, _ := entry["sessionId"].(string); sid == sessionID {
			return entry
		}
	}
	return nil
}

// vaultPageNames returns lowercased title -> title maps for topic and goal
// pages across every vault (directory listings only).
func vaultPageNames() (map[string]string, map[string]string) {
	topics := map[string]string{}
	goals := map[string]string{}
	root := obsidianRoot()
	if root == "" {
		return topics, goals
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return topics, goals
	}
	vaults := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			vaults = append(vaults, filepath.Join(root, entry.Name()))
		}
	}
	sort.Strings(vaults)
	for _, vault := range vaults {
		collectPageTitles(filepath.Join(vault, "23 Topics"), topics)
		collectPageTitles(filepath.Join(vault, "24 Goals"), goals)
		collectPageTitles(filepath.Join(vault, "23 Goals"), goals)
	}
	return topics, goals
}

// collectPageTitles adds every *.md title in directory to out (lowercased key).
func collectPageTitles(directory string, out map[string]string) {
	paths, err := filepath.Glob(filepath.Join(directory, "*.md"))
	if err != nil {
		return
	}
	for _, path := range paths {
		title := strings.TrimSuffix(filepath.Base(path), ".md")
		out[strings.ToLower(title)] = title
	}
}

// normSessionName mirrors manager-menu-guard.py's norm_session_name: strip a
// leading decoration run, collapse whitespace, casefold.
func normSessionName(name string) string {
	text := strings.TrimSpace(name)
	text = leadingDecorationPattern.ReplaceAllString(text, "")
	text = whitespaceRunPattern.ReplaceAllString(text, " ")
	return strings.ToLower(strings.TrimSpace(text))
}

// managerNameForms is the name plus every subject title it may reduce to.
func managerNameForms(name string) []string {
	out := []string{name}
	for _, form := range []string{
		managerSuffixPattern.ReplaceAllString(name, ""),
		tierManagerSuffixPattern.ReplaceAllString(name, ""),
	} {
		if form == name {
			continue
		}
		seen := false
		for _, existing := range out {
			if existing == form {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, form)
		}
	}
	return out
}

// managerSubject returns ("topic"|"goal", title) when name names a page.
func managerSubject(name string, topics, goals map[string]string) (string, string) {
	for _, candidate := range []string{name, normSessionName(name)} {
		for _, form := range managerNameForms(candidate) {
			key := strings.ToLower(strings.TrimSpace(form))
			if key == "" {
				continue
			}
			if title, ok := topics[key]; ok {
				return "topic", title
			}
			if title, ok := goals[key]; ok {
				return "goal", title
			}
		}
	}
	return "", ""
}

// transcriptPath resolves a session's transcript from its cwd first, glob
// fallback — mirroring manager-menu-guard.py's transcript_path.
func transcriptPath(entry map[string]any) string {
	sessionID, _ := entry["sessionId"].(string)
	if sessionID == "" {
		return ""
	}
	cwd, _ := entry["cwd"].(string)
	base := projectsDir()
	if cwd != "" {
		escaped := strings.ReplaceAll(strings.ReplaceAll(cwd, "/", "-"), ".", "-")
		path := filepath.Join(base, escaped, sessionID+".jsonl")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	hits, err := filepath.Glob(filepath.Join(base, "*", sessionID+".jsonl"))
	if err != nil || len(hits) == 0 {
		return ""
	}
	return hits[0]
}

// lastColour reads the last agent-color record from the transcript's tail
// (256 KB windows, 8 MB cap).
func lastColour(path string) string {
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	const window int64 = 262144
	const capBytes int64 = 8388608
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	read := int64(0)
	end := info.Size()
	for end > 0 && read < capBytes {
		start := end - window
		if start < 0 {
			start = 0
		}
		buf := make([]byte, end-start)
		if _, err := file.ReadAt(buf, start); err != nil {
			return ""
		}
		read += int64(len(buf))
		if colour := lastColourInChunk(string(buf)); colour != "" {
			return colour
		}
		end = start
	}
	return ""
}

// lastColourInChunk returns the last agent-color record's colour in chunk.
func lastColourInChunk(chunk string) string {
	colour := ""
	for _, line := range strings.Split(chunk, "\n") {
		if !strings.Contains(line, `"agent-color"`) {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		if found, _ := record["agentColor"].(string); found != "" {
			colour = found
		}
	}
	return colour
}

// managerArm returns the arm that makes this session a manager ("root" /
// "name" / "colour") or "" when it is not one.
func managerArm(entry map[string]any, topics, goals map[string]string) string {
	name, _ := entry["name"].(string)
	name = strings.TrimSpace(name)
	if name != "" && name == managerRootName {
		return "root"
	}
	if kind, _ := managerSubject(name, topics, goals); kind != "" {
		return "name"
	}
	if strings.ToLower(strings.TrimSpace(lastColour(transcriptPath(entry)))) == managerColour {
		return "colour"
	}
	return ""
}

// isWorkerPoster is true only on a POSITIVE worker identification: the session
// is in the registry and the guard's manager arm does NOT match it.
func isWorkerPoster(producerID string) bool {
	entry := registryEntry(producerID)
	if entry == nil {
		return false
	}
	topics, goals := vaultPageNames()
	return managerArm(entry, topics, goals) == ""
}

// selfGoals runs session-scope.py --self <id> --json and returns self_goals.
func selfGoals(producerID, scriptsDir string) []string {
	if scriptsDir == "" {
		return nil
	}
	script := filepath.Join(scriptsDir, "session-scope.py")
	if _, err := os.Stat(script); err != nil {
		return nil
	}
	stdout, ok := runPythonScript(script, "--self", producerID, "--json")
	if !ok {
		return nil
	}
	var data struct {
		SelfGoals []any `json:"self_goals"`
	}
	if err := json.Unmarshal([]byte(stdout), &data); err != nil {
		return nil
	}
	goals := make([]string, 0, len(data.SelfGoals))
	for _, goal := range data.SelfGoals {
		if text, ok := goal.(string); ok && text != "" {
			goals = append(goals, text)
		}
	}
	return goals
}

// resolveVault resolves the vault root: explicit → worker-manager
// registration's vault → the vault holding one of goals → cwd.
func resolveVault(producerID string, goals []string, explicit string) string {
	if explicit != "" && isDirectory(explicit) {
		return explicit
	}
	if candidate := vaultFromRegistration(producerID); candidate != "" {
		return candidate
	}
	if candidate := vaultFromGoals(goals); candidate != "" {
		return candidate
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

// vaultFromRegistration reads the worker-manager registration's vault name.
func vaultFromRegistration(producerID string) string {
	raw, err := os.ReadFile(
		filepath.Join(workerManagerDir(), producerID+".json"),
	) // #nosec G703 -- path is the worker-manager dir plus a session id
	if err != nil {
		return ""
	}
	var reg map[string]any
	if json.Unmarshal(raw, &reg) != nil {
		return ""
	}
	name, _ := reg["vault"].(string)
	if name == "" {
		return ""
	}
	candidate := filepath.Join(obsidianRoot(), name)
	if !isDirectory(candidate) {
		return ""
	}
	return candidate
}

// vaultFromGoals finds the first vault (sorted) holding one of goals' pages.
func vaultFromGoals(goals []string) string {
	root := obsidianRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(root, name)
		for _, goal := range goals {
			goalPath := filepath.Join(path, "24 Goals", goal+".md")
			if info, err := os.Stat(goalPath); err == nil && !info.IsDir() {
				return path
			}
		}
	}
	return ""
}

// isDirectory reports whether path exists and is a directory.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// keeper runs owner.py --keeper --vault <vault> --goal … and returns
// (tier, manager_sid). "cannot-tell" degrades to "unknown".
func keeper(goals []string, vault, scriptsDir string) (string, string) {
	if scriptsDir == "" || vault == "" || len(goals) == 0 {
		return "", ""
	}
	script := filepath.Join(scriptsDir, "owner.py")
	if _, err := os.Stat(script); err != nil {
		return "", ""
	}
	args := []string{"--keeper", "--vault", vault}
	for _, goal := range goals {
		args = append(args, "--goal", goal)
	}
	stdout, ok := runPythonScript(script, args...)
	if !ok || strings.TrimSpace(stdout) == "" {
		return "", ""
	}
	lines := make([]string, 0)
	for _, line := range strings.Split(stdout, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "", ""
	}
	tier := strings.TrimSpace(lines[0])
	if tier == "cannot-tell" {
		return "unknown", ""
	}
	if tier != "goal" && tier != "topic" && tier != "fleet" {
		return "", ""
	}
	sid := ""
	if len(lines) > 1 {
		fields := strings.Split(lines[1], "\t")
		if len(fields) >= 4 {
			sid = strings.TrimSpace(fields[3])
		}
	}
	if sid == "NONE" || sid == "-" || sid == "" {
		if tier == "fleet" {
			return "fleet", ""
		}
		return "", ""
	}
	return tier, sid
}

// fleetState runs claude-wrapper manager-liveness --state and returns the
// fleet rung's state, or "" when unreadable (unknown).
func fleetState() string {
	binary, ok := managerGuardBinary()
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := runCommand(
		ctx, binary, "manager-liveness",
		"--state", "--subject", fleetSubject, "--branch", fleetBranch,
	)
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return ""
	}
	return strings.TrimSpace(strings.Split(trimmed, "\t")[0])
}

// runCommand runs a binary under ctx and returns its stdout.
func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	// #nosec G204 G702 -- resolved binary, literal argv, no shell: the payload is
	// one argv element and never interpreted.
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf strings.Builder
	cmd.Stdout = &outBuf
	err := cmd.Run()
	glog.V(2).Infof(
		"job=attention-ask action=exec cmd=%s ok=%t stdout_bytes=%d",
		name, err == nil, outBuf.Len(),
	)
	if err != nil {
		return outBuf.String(), err
	}
	return outBuf.String(), nil
}

// exitCode returns a process's exit code, or -1 when err is not an ExitError.
func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// operatorOnlyByForm is condition (a): a --closer beginning `approve:`, or
// claude-wrapper permission-tier's `tier == "operator"` with a concrete form.
func operatorOnlyByForm(pa postArgs, payload string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(pa.closer)), "approve:") {
		return true
	}
	binary, ok := managerGuardBinary()
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stdout, err := runCommand(ctx, binary, "permission-tier", "--payload", payload)
	if err != nil {
		return false
	}
	var verdict struct {
		Tier string `json:"tier"`
		Form string `json:"form"`
	}
	if err := json.Unmarshal([]byte(stdout), &verdict); err != nil {
		return false
	}
	return verdict.Tier == "operator" && verdict.Form != "" && verdict.Form != "unverifiable"
}

// managerFirstInputs resolves every input the gate needs, then decides.
// Returns (accept, reason, managerSID, roundSeconds, tag).
// resolveVaultForGate is the vault resolver the gate reads. It is a seam for
// specs (which cannot make os.Getwd fail); production is resolveVault.
var resolveVaultForGate = resolveVault

func managerFirstInputs(
	producerID, dedupKey, explicitVault string,
	operatorOnly, managerDeclined bool,
	scriptsDir string,
) (bool, string, string, int, string) {
	if !isWorkerPoster(producerID) {
		return true, "not-a-worker", "", defaultRoundSeconds, ""
	}
	goals := selfGoals(producerID, scriptsDir)
	vault := resolveVaultForGate(producerID, goals, explicitVault)
	tier, managerSID := "", ""
	if len(goals) > 0 && vault != "" {
		tier, managerSID = keeper(goals, vault, scriptsDir)
	}
	// An unresolvable keeper tier routes to the fleet rung instead of refusing
	// as manager-unknown — the same fallback an empty tier takes when a vault
	// is known, now independent of the vault so a worker whose cwd is gone
	// (vault "") still reaches the live fleet manager rather than a fall-through.
	if tier == "" || tier == "unknown" {
		tier = "fleet"
	}
	state := ""
	if tier == "fleet" {
		state = fleetState()
	}
	asked := readCarrier(producerID, askedCarrierSuffix)
	questions, _ := asked["questions"].(map[string]any)
	entry, _ := questions[dedupKey].(map[string]any)
	answerRecord := readCarrier(producerID, answerCarrierSuffix)
	answers, _ := answerRecord["answers"].(map[string]any)
	answer, _ := answers[dedupKey].(map[string]any)
	answerMatches := answer != nil
	roundSeconds := defaultRoundSeconds
	if entry != nil {
		if value, ok := entry["round_seconds"].(float64); ok && value > 0 {
			roundSeconds = int(value)
		}
	}
	var askedAt *float64
	if entry != nil {
		if value, ok := entry["asked_at"].(float64); ok {
			askedAt = &value
		}
	}
	declined := managerDeclined
	if answerMatches {
		if verdict, _ := answer["verdict"].(string); verdict == "declined" {
			declined = true
		}
	}
	accept, reason := managerFirstVerdict(
		true,
		operatorOnly,
		declined,
		answerMatches || managerDeclined,
		askedAt,
		roundSeconds,
		float64(managerClock.Now().Time().UnixNano())/1e9,
		tier,
		state,
	)
	return accept, reason, managerSID, roundSeconds, keeperTag(tier, managerSID, state)
}

// fleetManagerCandidates returns the branch: fleet registration session ids,
// newest resolved_at first.
func fleetManagerCandidates() []string {
	dir := workerManagerDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type candidate struct{ sid, at string }
	var list []candidate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var rec map[string]any
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if branch, _ := rec["branch"].(string); branch != fleetBranch {
			continue
		}
		at, _ := rec["resolved_at"].(string)
		list = append(list, candidate{
			sid: strings.TrimSuffix(entry.Name(), ".json"),
			at:  at,
		})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].at > list[j].at })
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.sid)
	}
	return out
}

// fleetManagerSIDLive returns the newest branch: fleet registration whose
// session the liveness oracle does not report ABSENT. UNKNOWN is never ABSENT,
// so an unreadable oracle keeps the newest candidate.
func fleetManagerSIDLive(ctx context.Context) string {
	return fleetManagerSIDLiveWith(ctx, livenessOracleVerdict)
}

// fleetManagerSIDLiveWith is fleetManagerSIDLive with an injected probe.
func fleetManagerSIDLiveWith(
	ctx context.Context, verdict func(context.Context, string) string,
) string {
	for _, sid := range fleetManagerCandidates() {
		if verdict(ctx, sid) == "absent" {
			continue
		}
		return sid
	}
	return ""
}

// livenessOracleVerdict runs claude-wrapper liveness-oracle --check <sid>:
// "live" (exit 0), "absent" (exit 1), "unknown" otherwise.
func livenessOracleVerdict(ctx context.Context, sid string) string {
	binary, ok := managerGuardBinary()
	if !ok {
		return "unknown"
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// #nosec G204 G702 -- resolved binary, literal argv, no shell.
	cmd := exec.CommandContext(runCtx, binary, "liveness-oracle", "--check", sid)
	err := cmd.Run()
	if err == nil {
		return "live"
	}
	if exitCode(err) == 1 {
		return "absent"
	}
	return "unknown"
}

// deliverToManager delivers a refused question via claude-wrapper
// deliver-message, returning "delivered" / "refused" / "unknown" /
// "no-address".
func deliverToManager(
	managerSID, payload, reason, tag, worker, dedupKey string,
) string {
	address := managerSID
	if address == "" {
		address = fleetManagerSIDLive(context.Background())
	}
	if address == "" {
		return "no-address"
	}
	text := deliveryText(reason, tag, payload, worker, dedupKey)
	binary, ok := managerGuardBinary()
	if !ok {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// #nosec G204 G702 -- resolved binary, literal argv, no shell: the payload is
	// one argv element and never interpreted.
	cmd := exec.CommandContext(
		ctx,
		binary,
		"deliver-message",
		"--session-id",
		address,
		"--text",
		text,
	)
	err := cmd.Run()
	glog.V(2).Infof(
		"job=attention-ask action=deliver_to_manager address=%s ok=%t exit=%d",
		address, err == nil, exitCode(err),
	)
	if err == nil {
		return "delivered"
	}
	if exitCode(err) == 2 {
		return "unknown"
	}
	return "refused"
}

// deliveryText is the message handed to a manager for a refused worker post.
func deliveryText(reason, tag, payload, worker, dedupKey string) string {
	text := "[manager-first] " + reason + ": " + payload
	if tag != "" {
		text += " (" + tag + ")"
	}
	if worker != "" {
		text += fmt.Sprintf(
			" worker=%s dedup=%s — answer with: attention-ask decline --worker %s "+
				"--dedup-key %s [--declined] --reason '...'",
			worker, dedupKey, worker, dedupKey,
		)
	}
	return text
}

// wrapperBaseURL resolves the claude-wrapper daemon base URL for the session
// inbox: ATTENTION_WRAPPER_URL, then SUPERVISOR_WRAPPER_URL, then the default.
func wrapperBaseURL() string {
	for _, name := range []string{"ATTENTION_WRAPPER_URL", "SUPERVISOR_WRAPPER_URL"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return "http://127.0.0.1:18090"
}

// queueDeliveryRetry posts the held question into the manager's session inbox
// so the wrapper delivers it when the session can take it (a tab: when its
// input box is empty; a headless child: at its turn boundary). The inbox
// retries until the item is delivered or expires after one round. It returns
// whether the inbox accepted the item.
func queueDeliveryRetry(managerSID, text, dedupKey string, roundSeconds int) bool {
	if managerSID == "" || text == "" {
		return false
	}
	inbox := pkg.NewSessionInbox(wrapperBaseURL())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, status, _, ok := inbox.Post(ctx, managerSID, pkg.SessionInboxMessage{
		Text:      text,
		AnswerID:  "attention-ask:" + dedupKey,
		ExpiresIn: time.Duration(roundSeconds) * time.Second,
	})
	return ok && status >= 200 && status < 300
}

// refuseAndRoute prints the refusal, delivers the question and stamps
// asked-at. When no manager accepts delivery (unknown, refused, or no address)
// it HOLDS the question instead of falling through: the carrier is written so
// the question is recorded as asked, a retry is queued in the manager's session
// inbox, and it returns 2 so the caller does not post the card in the same run.
func refuseAndRoute(
	producerID, dedupKey, reason, managerSID string,
	roundSeconds int,
	payload, tag string,
	out io.Writer,
) int {
	delivery := deliverToManager(
		managerSID, payload, reason, tag, producerID, dedupKey,
	)
	if delivery != "delivered" {
		fleet := fleetManagerSIDLive(context.Background())
		if fleet != "" && fleet != managerSID {
			delivery = deliverToManager(
				fleet, payload, reason, tag, producerID, dedupKey,
			)
		}
	}
	recipient := managerSID
	if recipient == "" {
		recipient = fleetManagerSIDLive(context.Background())
	}
	if delivery != "delivered" {
		recordAsked(producerID, dedupKey, recipient, roundSeconds)
		queued := queueDeliveryRetry(
			recipient,
			deliveryText(reason, tag, payload, producerID, dedupKey),
			dedupKey,
			roundSeconds,
		)
		fmt.Fprintf(
			out,
			"HELD: refused (%s) — no manager accepted delivery (%s); the question "+
				"is held for the manager (carrier written, retry queued=%t) — the "+
				"card is NOT posted. Post again once it answers or one round (%ds) "+
				"has elapsed.\n",
			reason, delivery, queued, roundSeconds,
		)
		return 2
	}
	recordAsked(producerID, dedupKey, recipient, roundSeconds)
	fmt.Fprintf(
		out,
		"REFUSED: %s — the question was delivered to the manager. Post again once "+
			"it answers or one round (%ds) has elapsed.\n",
		reason, roundSeconds,
	)
	return 2
}

// applyManagerFirstGate runs the manager-first gate after the other refusals:
// when the card is refused for a worker poster it routes the question to the
// manager and returns refuseAndRoute's exit code, otherwise it appends the
// keeper context tag to the body and returns 0.
func applyManagerFirstGate(
	pa postArgs, body *postBody, managerDeclined bool, out io.Writer,
) int {
	scriptsDir := supervisorScriptsDir()
	accept, reason, managerSID, roundSeconds, tag := managerFirstInputs(
		body.ProducerID,
		pa.dedupKey,
		pa.vault,
		operatorOnlyByForm(pa, body.Payload),
		managerDeclined,
		scriptsDir,
	)
	if !accept {
		if code := refuseAndRoute(
			body.ProducerID,
			pa.dedupKey,
			reason,
			managerSID,
			roundSeconds,
			body.Payload,
			tag,
			out,
		); code != 0 {
			return code
		}
	}
	if tag != "" {
		if body.Context != "" {
			body.Context = body.Context + " | " + tag
		} else {
			body.Context = tag
		}
	}
	return 0
}
