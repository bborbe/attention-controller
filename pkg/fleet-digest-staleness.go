// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

const (
	// fleetDigestDefaultLimitSeconds is the default staleness limit (1080 s) —
	// the value fleet-digest.py used, overridable via FLEET_DIGEST_LIMIT.
	fleetDigestDefaultLimitSeconds = 1080

	// fleetDigestDefaultTickSeconds is the default watcher tick (60 s), used to
	// detect a watcher resume gap (2 x tick) and overridable via FLEET_DIGEST_TICK.
	fleetDigestDefaultTickSeconds = 60

	fleetDigestExitStale  = 10
	fleetDigestExitFailed = 2

	fleetDigestHeartbeatFile = "heartbeat"
	fleetDigestTicksFile     = "ticks"
	fleetDigestNotifiedFile  = "notified.json"

	fleetDigestJoinDegraded = "join-degraded"

	fleetDigestTicksRetention = 32
	fleetDigestHeadBytes      = 4096
)

var (
	fleetDigestSnapshotRE = regexp.MustCompile(`(?m)snapshot written:\s*(.*)$`)
	fleetDigestISOFullRE  = regexp.MustCompile(
		`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})Z`,
	)
	fleetDigestISOMinRE = regexp.MustCompile(
		`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})\b`,
	)
	fleetDigestISODayRE       = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})\b`)
	fleetDigestBaselineKeptRE = regexp.MustCompile(
		`baseline kept at (\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z)`,
	)
	fleetDigestRosterJoinRE = regexp.MustCompile(
		`^skipped \(roster join (?:incomplete|failed)\b`,
	)
)

// fleetDigestStalenessChecker is the in-process port of fleet-digest.py
// --check: it ages the newest fleet digest's own `snapshot written:` baseline
// against LIMIT and answers 0 healthy / 10 lapsed / 2 failed, keeping the
// resume guard, notified-marker dedup (flat age suppressed, rising age
// re-fires per LIMIT) and the heartbeat/ticks state files under STATE_DIR.
type fleetDigestStalenessChecker struct {
	digestDir string
	stateDir  string
	limit     int64
	tick      int64
	now       libtime.CurrentDateTimeGetter
}

// NewFleetDigestStalenessChecker builds the in-process staleness engine.
func NewFleetDigestStalenessChecker(
	digestDir, stateDir string,
	limit, tick int64,
	now libtime.CurrentDateTimeGetter,
) FleetDigestChecker {
	if limit < 1 {
		limit = 1
	}
	if tick < 1 {
		tick = fleetDigestDefaultTickSeconds
	}
	return &fleetDigestStalenessChecker{
		digestDir: digestDir,
		stateDir:  stateDir,
		limit:     limit,
		tick:      tick,
		now:       now,
	}
}

// NewFleetDigestStalenessCheckerFromEnv resolves the paths and limits the
// Python watcher read from the environment, defaulting to the same locations.
func NewFleetDigestStalenessCheckerFromEnv(
	home, stateDir string,
	now libtime.CurrentDateTimeGetter,
) FleetDigestChecker {
	digestDir := envOrDefault(
		"FLEET_DIGEST_DIR",
		filepath.Join(home, ".claude", "state", "fleet-handback"),
	)
	stateDir = envOrDefault("FLEET_DIGEST_STATE_DIR", stateDir)
	limit := envIntOrDefault("FLEET_DIGEST_LIMIT", fleetDigestDefaultLimitSeconds)
	tick := envIntOrDefault("FLEET_DIGEST_TICK", fleetDigestDefaultTickSeconds)
	return NewFleetDigestStalenessChecker(digestDir, stateDir, limit, tick, now)
}

// envOrDefault returns the trimmed env value when set, else fallback.
func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

// envIntOrDefault parses an int env var, falling back on unset/invalid.
func envIntOrDefault(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return value
}

// Check runs one poll and returns its verdict line and exit code.
func (c *fleetDigestStalenessChecker) Check(
	ctx context.Context,
) (FleetDigestCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return FleetDigestCheckResult{}, err
	}
	gap, hasGap := c.resumeGap()
	if !hasGap || gap > float64(2*c.tick) {
		c.recordTick(ctx)
		c.writeHeartbeat(ctx, 0)
		shown := "none"
		if hasGap {
			shown = strconv.FormatInt(int64(gap), 10) + "s"
		}
		return FleetDigestCheckResult{
			ExitCode: fleetDigestCheckHealthyCode,
			Output: "UNOBSERVED gap=" + shown +
				" — this watcher did not run across the gap; baseline reset\n",
		}, nil
	}
	state, detail, epoch, err := c.evaluate(ctx)
	if err != nil {
		// ⚠️ Record the tick even on FAILED: without it, a persistent failure
		// leaves the last tick older than 2 x TICK and the next poll trips the
		// resume guard into a healthy UNOBSERVED, clearing the notify streak.
		c.recordTick(ctx)
		c.writeHeartbeat(ctx, fleetDigestExitFailed)
		return FleetDigestCheckResult{
			ExitCode: fleetDigestExitFailed,
			Output: "FAILED(rc=" + strconv.Itoa(fleetDigestExitFailed) + "): " +
				err.Error() + "\n",
		}, nil
	}
	c.recordTick(ctx)
	was := c.readNotified()

	if state == "STALE" {
		age := c.nowUnix() - epoch
		step := age / c.limit
		if step < 1 {
			step = 1
		}
		if was != nil && was.Epoch == epoch && int64(was.Step) >= step {
			c.writeHeartbeat(ctx, 0)
			return FleetDigestCheckResult{
				ExitCode: fleetDigestCheckHealthyCode,
				Output:   "SUPPRESSED " + detail + " reason=already-reported\n",
			}, nil
		}
		c.writeNotified(ctx, fleetDigestNotified{
			Epoch:      epoch,
			Digest:     formatUTC(epoch),
			ReportedAt: formatUTC(c.nowUnix()),
			Step:       int(step),
		})
		c.writeHeartbeat(ctx, fleetDigestExitStale)
		return FleetDigestCheckResult{
			ExitCode: fleetDigestExitStale,
			Output:   "STALE " + detail + "\n",
		}, nil
	}

	if was != nil {
		c.clearNotified()
		c.writeHeartbeat(ctx, 0)
		return FleetDigestCheckResult{
			ExitCode: fleetDigestCheckHealthyCode,
			Output:   "RECOVERED " + detail + "\n",
		}, nil
	}
	c.writeHeartbeat(ctx, 0)
	return FleetDigestCheckResult{
		ExitCode: fleetDigestCheckHealthyCode,
		Output:   "OK " + detail + "\n",
	}, nil
}

// evaluate returns the current STALE/OK state, detail line and baseline epoch.
func (c *fleetDigestStalenessChecker) evaluate(
	ctx context.Context,
) (string, string, int64, error) {
	epoch, quality, path, raw, err := c.newestRound(ctx)
	if err != nil {
		return "", "", 0, err
	}
	age := c.nowUnix() - epoch
	detail := "digest=" + formatUTC(epoch) +
		" age=" + strconv.FormatInt(age, 10) + "s" +
		" limit=" + strconv.FormatInt(c.limit, 10) + "s" +
		" round=" + filepath.Base(path) +
		" quality=" + quality
	if raw != "" {
		detail += " raw=" + pythonRepr(raw)
	}
	if age > c.limit {
		return "STALE", detail, epoch, nil
	}
	return "OK", detail, epoch, nil
}

// fleetDigestRow is one .digest candidate ordered by parsed baseline or mtime.
type fleetDigestRow struct {
	key      float64
	name     string
	path     string
	epoch    *int64
	quality  string
	raw      string
	mtime    float64
	hasEpoch bool
}

// newestRound picks the newest digest by parsed snapshot timestamp, falling
// back to mtime; a newest file with no parseable baseline carries the newest
// parseable baseline forward, except join-degraded which uses its own mtime.
func (c *fleetDigestStalenessChecker) newestRound(
	ctx context.Context,
) (int64, string, string, string, error) {
	entries, err := os.ReadDir(c.digestDir)
	if err != nil {
		return 0, "", "", "", berrors.Errorf(
			ctx, "cannot read %s: %v", c.digestDir, err,
		)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".digest") {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return 0, "", "", "", berrors.Errorf(
			ctx, "no .digest files under %s", c.digestDir,
		)
	}
	rows := make([]fleetDigestRow, 0, len(names))
	for _, name := range names {
		path := filepath.Join(c.digestDir, name)
		epoch, quality, raw := readFleetDigestRound(path)
		mtime := float64(0)
		if info, err := os.Stat(path); err == nil {
			mtime = float64(info.ModTime().UnixNano()) / 1e9
		}
		row := fleetDigestRow{
			name:    name,
			path:    path,
			quality: quality,
			raw:     raw,
			mtime:   mtime,
			key:     mtime,
		}
		if epoch != nil {
			row.epoch = epoch
			row.hasEpoch = true
			row.key = float64(*epoch)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key != rows[j].key {
			return rows[i].key < rows[j].key
		}
		return rows[i].name < rows[j].name
	})
	newest := rows[len(rows)-1]
	if newest.hasEpoch {
		return *newest.epoch, newest.quality, newest.path, newest.raw, nil
	}
	if newest.quality == fleetDigestJoinDegraded {
		return int64(newest.mtime), newest.quality, newest.path, newest.raw, nil
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].hasEpoch {
			return *rows[i].epoch, "carried-forward", rows[i].path, rows[i].raw, nil
		}
	}
	return 0, "", "", "", berrors.Errorf(
		ctx, "no digest under %s names a usable baseline", c.digestDir,
	)
}

// readFleetDigestRound reads a digest's first `snapshot written:` line.
func readFleetDigestRound(path string) (*int64, string, string) {
	file, err := os.Open(path) // #nosec G304 -- path is a scanned digest file
	if err != nil {
		return nil, "unreadable: " + err.Error(), ""
	}
	defer func() { _ = file.Close() }()
	head, err := io.ReadAll(io.LimitReader(file, fleetDigestHeadBytes))
	if err != nil {
		return nil, "unreadable: " + err.Error(), ""
	}
	match := fleetDigestSnapshotRE.FindSubmatch(head)
	if len(match) < 2 {
		return nil, "no-snapshot-line", ""
	}
	raw := strings.TrimSpace(string(match[1]))
	epoch, quality := parseFleetDigestSnapshot(raw)
	return epoch, quality, raw
}

// parseFleetDigestSnapshot maps one snapshot value to (epoch, quality).
func parseFleetDigestSnapshot(value string) (*int64, string) {
	text := strings.TrimSpace(value)
	for strings.HasPrefix(strings.ToLower(text), "snapshot written:") {
		text = strings.TrimSpace(text[len("snapshot written:"):])
	}
	if fleetDigestRosterJoinRE.MatchString(text) {
		return nil, fleetDigestJoinDegraded
	}
	if match := fleetDigestBaselineKeptRE.FindStringSubmatch(text); len(match) == 2 {
		if epoch, ok := parseFleetDigestISOFULL(match[1]); ok {
			return epoch, "parsed"
		}
	}
	if epoch, ok := parseFleetDigestISOFULL(text); ok {
		return epoch, "parsed"
	}
	if match := fleetDigestISOMinRE.FindStringSubmatch(text); len(match) == 6 {
		return epochFromParts(
			match[1], match[2], match[3], match[4], match[5], "0",
		), "parsed"
	}
	if fleetDigestISODayRE.MatchString(text) {
		return nil, "day-precision"
	}
	return nil, "no-baseline"
}

// parseFleetDigestISOFULL parses a full ISO timestamp prefix to epoch seconds.
func parseFleetDigestISOFULL(text string) (*int64, bool) {
	match := fleetDigestISOFullRE.FindStringSubmatch(text)
	if len(match) != 7 {
		return nil, false
	}
	return epochFromParts(match[1], match[2], match[3], match[4], match[5], match[6]), true
}

// epochFromParts converts UTC date parts to epoch seconds.
func epochFromParts(year, month, day, hour, minute, second string) *int64 {
	y, _ := strconv.Atoi(year)
	mo, _ := strconv.Atoi(month)
	d, _ := strconv.Atoi(day)
	h, _ := strconv.Atoi(hour)
	mi, _ := strconv.Atoi(minute)
	s, _ := strconv.Atoi(second)
	epoch := time.Date(y, time.Month(mo), d, h, mi, s, 0, time.UTC).Unix()
	return &epoch
}

// resumeGap returns seconds since the previous tick, or false when no history.
func (c *fleetDigestStalenessChecker) resumeGap() (float64, bool) {
	ticks := c.readTicks()
	if len(ticks) == 0 {
		return 0, false
	}
	return c.nowFloat() - ticks[len(ticks)-1], true
}

// recordTick appends the current tick time, keeping the last 32.
func (c *fleetDigestStalenessChecker) recordTick(ctx context.Context) {
	ticks := append(c.readTicks(), c.nowFloat())
	if len(ticks) > fleetDigestTicksRetention {
		ticks = ticks[len(ticks)-fleetDigestTicksRetention:]
	}
	var builder strings.Builder
	for _, tick := range ticks {
		builder.WriteString(strconv.FormatFloat(tick, 'f', 3, 64))
		builder.WriteString("\n")
	}
	if err := c.writeAtomic(
		ctx,
		c.statePath(fleetDigestTicksFile),
		builder.String(),
	); err != nil {
		fleetDigestNotifyErrorf(
			"job=%s action=ticks_error error=%v",
			fleetDigestNotifyJobName,
			err,
		)
	}
}

// readTicks reads the recorded tick times; any error is an empty history.
func (c *fleetDigestStalenessChecker) readTicks() []float64 {
	data, err := os.ReadFile(
		c.statePath(fleetDigestTicksFile),
	) // #nosec G304 -- state dir is configured
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	ticks := make([]float64, 0, len(fields))
	for _, field := range fields {
		value, err := strconv.ParseFloat(field, 64)
		if err != nil {
			return nil
		}
		ticks = append(ticks, value)
	}
	return ticks
}

// fleetDigestNotified is the notified.json payload.
type fleetDigestNotified struct {
	Epoch      int64  `json:"epoch"`
	Digest     string `json:"digest"`
	ReportedAt string `json:"reported_at"`
	Step       int    `json:"step"`
}

// readNotified reads the notified marker, or nil when absent/unparseable.
func (c *fleetDigestStalenessChecker) readNotified() *fleetDigestNotified {
	data, err := os.ReadFile(
		c.statePath(fleetDigestNotifiedFile),
	) // #nosec G304 -- state dir is configured
	if err != nil {
		return nil
	}
	var payload fleetDigestNotified
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil
	}
	return &payload
}

// writeNotified writes the notified marker atomically.
func (c *fleetDigestStalenessChecker) writeNotified(
	ctx context.Context,
	payload fleetDigestNotified,
) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := c.writeAtomic(
		ctx,
		c.statePath(fleetDigestNotifiedFile),
		string(data),
	); err != nil {
		fleetDigestNotifyErrorf(
			"job=%s action=notified_error error=%v",
			fleetDigestNotifyJobName,
			err,
		)
	}
}

// clearNotified removes the notified marker; absent is done.
func (c *fleetDigestStalenessChecker) clearNotified() {
	if err := os.Remove(c.statePath(fleetDigestNotifiedFile)); err != nil &&
		!os.IsNotExist(err) {
		fleetDigestNotifyErrorf(
			"job=%s action=notified_error error=%v",
			fleetDigestNotifyJobName,
			err,
		)
	}
}

// writeHeartbeat records the watcher's own liveness.
func (c *fleetDigestStalenessChecker) writeHeartbeat(ctx context.Context, rc int) {
	now := c.nowUnix()
	content := strconv.FormatInt(now, 10) + " " + formatUTC(now) +
		" rc=" + strconv.Itoa(rc) + "\n"
	if err := c.writeAtomic(
		ctx,
		c.statePath(fleetDigestHeartbeatFile),
		content,
	); err != nil {
		fleetDigestNotifyErrorf(
			"job=%s action=heartbeat_error error=%v",
			fleetDigestNotifyJobName,
			err,
		)
	}
}

// statePath returns a path inside the state directory.
func (c *fleetDigestStalenessChecker) statePath(name string) string {
	return filepath.Join(c.stateDir, name)
}

// writeAtomic writes text to path through a temporary sibling and rename.
func (c *fleetDigestStalenessChecker) writeAtomic(
	ctx context.Context,
	path, text string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(c.stateDir, 0o750); err != nil {
		return berrors.Wrapf(
			ctx, err, "create state dir '%s' failed", c.stateDir,
		)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return berrors.Wrapf(ctx, err, "write '%s' failed", tmp)
	}
	if err := os.Rename(tmp, path); err != nil {
		return berrors.Wrapf(ctx, err, "rename '%s' to '%s' failed", tmp, path)
	}
	return nil
}

// nowUnix returns the current time as epoch seconds.
func (c *fleetDigestStalenessChecker) nowUnix() int64 {
	return c.now.Now().Time().Unix()
}

// nowFloat returns the current time as fractional epoch seconds.
func (c *fleetDigestStalenessChecker) nowFloat() float64 {
	return float64(c.now.Now().Time().UnixNano()) / 1e9
}

// formatUTC formats epoch seconds as the ISO shape the Python watcher printed.
func formatUTC(epoch int64) string {
	return time.Unix(epoch, 0).UTC().Format("2006-01-02T15:04:05Z")
}

// pythonRepr renders a string roughly like Python's %r for a raw snapshot value.
func pythonRepr(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	return "'" + escaped + "'"
}
