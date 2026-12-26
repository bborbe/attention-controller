// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	"github.com/golang/glog"
	"golang.org/x/sys/unix"
)

// The dtach socket arm's bounds and defaults.
const (
	// dtachProbeTimeout bounds one `ps` snapshot used to resolve a session's
	// dtach socket and its attach client's terminal.
	dtachProbeTimeout = 3 * time.Second
	// dtachLookupTimeout bounds the whole socket lookup — the session-registry
	// read and every single-pid `ps` read together — so an overloaded host
	// answers with a retry well inside the delivery's idle window instead of
	// spending it on a killed snapshot.
	dtachLookupTimeout = 750 * time.Millisecond
	// dtachSendTimeout bounds one `dtach -p` write.
	dtachSendTimeout = 15 * time.Second
	// dtachScreenTimeout bounds one screen capture: attach, wait for the Ctrl-L
	// repaint, and read until the output goes quiet.
	dtachScreenTimeout = 3 * time.Second
	// dtachScreenQuiet is how long a capture waits for more bytes before it
	// treats the repaint as finished.
	dtachScreenQuiet = 200 * time.Millisecond
	// dtachScreenMaxBytes bounds one capture so a runaway repaint cannot grow
	// the heap without limit.
	dtachScreenMaxBytes = 4 * 1024 * 1024
	// dtachDefaultRows and dtachDefaultCols size the capture pty when the
	// session's own pty reports none (a session created detached from a non-tty
	// shell).
	dtachDefaultRows = 50
	dtachDefaultCols = 200
	// dtachAncestorHops bounds the parent walk from the session pid to its
	// dtach server.
	dtachAncestorHops = 4
	// dtachTerminalHops bounds the parent walk from an attach client to the
	// terminal emulator that owns its tty.
	dtachTerminalHops = 8
)

// DtachDelivery is the dtach-socket half of a wrapped session's terminal: the
// screen read, the write, the session's own live status and the terminal that
// holds its attach client.
//
// ⚠️ A dtach session has no WezTerm pane to address: the claude process runs on
// the dtach pty, and when the session is attached from a terminal that is not
// WezTerm (Ghostty is the common case) even the wrapper's session→pane resolver
// finds no pane. The socket is the addressable terminal in both cases.
type DtachDelivery interface {
	// DtachSocket resolves the dtach socket hosting the session's process
	// (registry pid → parent `dtach` argv), or "" when it is not dtach-wrapped.
	DtachSocket(ctx context.Context, sessionID string) (string, bool)
	// DtachScreen reads the session's rendered screen by attaching a short-lived
	// dtach client with the ctrl_l redraw and capturing the repaint.
	DtachScreen(ctx context.Context, sessionID, socket string) (string, bool)
	// DtachSendText writes text through the socket (`dtach -p`) without Enter.
	DtachSendText(ctx context.Context, socket, text string) error
	// DtachTerminal names the terminal holding the session's dtach attach client:
	// "wezterm", "ghostty", another emulator name, "none" when detached, or
	// "unknown" when the process chain cannot be read.
	DtachTerminal(ctx context.Context, socket string) string
	// SessionStatus returns the session's own live status from the Claude Code
	// session registry (`idle`, `busy`, `shell`, `waiting`), or false when the
	// record or its status is absent.
	SessionStatus(ctx context.Context, sessionID string) (string, bool)
}

// DtachSocketState is what one dtach socket lookup proved about a session.
type DtachSocketState string

const (
	// DtachSocketFound means the session's process chain leads to a dtach server
	// and its socket was resolved.
	DtachSocketFound DtachSocketState = "found"
	// DtachSocketNotWrapped means the lookup PROVED the session is not
	// dtach-wrapped: no live registry record, or a readable process snapshot
	// with no dtach ancestor.
	DtachSocketNotWrapped DtachSocketState = "not-wrapped"
	// DtachSocketLookupFailed means the lookup itself could not run — an
	// unreadable session registry, or a `ps` snapshot that errored or timed out.
	// It is not a statement about the session's process tree and must be retried.
	DtachSocketLookupFailed DtachSocketState = "lookup-failed"
)

// DtachSocketResolver is implemented by a DtachDelivery that can tell a failed
// or timed-out process snapshot from a session that is genuinely not
// dtach-wrapped.
//
// ⚠️ It is a separate optional interface so existing DtachDelivery fakes stay
// valid: a fake that does not implement it keeps the old DtachSocket answer.
type DtachSocketResolver interface {
	// DtachSocketLookup resolves the session's dtach socket and reports what
	// the lookup proved.
	DtachSocketLookup(ctx context.Context, sessionID string) (string, DtachSocketState)
}

// DtachSocketVerifier is implemented by a DtachDelivery that can re-prove,
// immediately before a socket write, that the socket still belongs to the
// session's current process identity.
//
// ⚠️ The check runs LAST, directly before the write: a process replaced after
// the resolve (a reused pid, a socket path re-created for another session) must
// lead to a retry, never to a byte typed somewhere else.
type DtachSocketVerifier interface {
	// DtachSocketVerify reports whether socket still resolves from sessionID's
	// registry record with the same process identity the lookup resolved.
	DtachSocketVerify(ctx context.Context, sessionID, socket string) bool
}

// dtachProcRow is one process read by a single-pid `ps` call — never a full
// snapshot. Args stays in memory only: a dtach server argv can carry secrets,
// so it is never logged and never put into an error, a reason or a fixture.
type dtachProcRow struct {
	PID  int
	PPID int
	TTY  string
	// Started is the process start time in UTC (the `ps` call runs with
	// TZ=UTC and LC_ALL=C, so lstart needs no local offset or locale guess).
	Started time.Time
	Args    string
}

// dtachIdentity is what the fast lookup proved about a session: the session
// process and the dtach server that owns its socket, with the start times the
// pre-write check compares against.
type dtachIdentity struct {
	SessionPID   int
	SessionStart time.Time
	ServerPID    int
	ServerStart  time.Time
	Socket       string
}

// dtachProc is one `ps` row reduced to the fields the dtach join reads.
type dtachProc struct {
	PID  int
	PPID int
	// TTY is the normalized device path ("/dev/ttys042") or "" when the process
	// has no controlling terminal.
	TTY string
	// Started is the process start time in UTC (the `ps` call runs with TZ=UTC
	// and LC_ALL=C).
	Started time.Time
	Args    string
}

// dtachSnapshot is one `ps` read keyed by pid.
type dtachSnapshot map[int]dtachProc

// parseDtachSnapshot reads `ps -axww -o pid=,ppid=,tty=,lstart=,args=` output.
// The lstart column is five space-separated tokens and args is last because it
// contains spaces.
func parseDtachSnapshot(output string) dtachSnapshot {
	snap := dtachSnapshot{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		started, ok := parseDtachProcStart(strings.Join(fields[3:8], " "))
		if !ok {
			continue
		}
		tty := fields[2]
		switch {
		case tty == "??" || tty == "":
			tty = ""
		case !strings.HasPrefix(tty, "/dev/"):
			tty = "/dev/" + tty
		}
		snap[pid] = dtachProc{
			PID:     pid,
			PPID:    ppid,
			TTY:     tty,
			Started: started,
			Args:    strings.TrimSpace(strings.Join(fields[8:], " ")),
		}
	}
	return snap
}

// dtachSocketFromArgs returns the socket path from a `dtach` argv, "" otherwise.
// Both the attach client and the server carry the same argv shape, so one
// parser covers both: the socket is the argument after the mode flag.
func dtachSocketFromArgs(args string) string {
	fields := strings.Fields(args)
	if len(fields) < 3 {
		return ""
	}
	if filepath.Base(fields[0]) != "dtach" {
		return ""
	}
	for i := 1; i < len(fields)-1; i++ {
		switch fields[i] {
		case "-A", "-a", "-c", "-n", "-N":
			return fields[i+1]
		}
	}
	return ""
}

// dtachServerForPID walks pid's ancestors looking for a `dtach` argv and
// returns its socket and the dtach server's row. ok=false means the process is
// not dtach-wrapped.
func (s dtachSnapshot) dtachServerForPID(pid int) (string, dtachProc, bool) {
	for hop := 0; hop < dtachAncestorHops; hop++ {
		proc, ok := s[pid]
		if !ok || pid <= 1 {
			return "", dtachProc{}, false
		}
		if socket := dtachSocketFromArgs(proc.Args); socket != "" {
			return socket, proc, true
		}
		pid = proc.PPID
	}
	return "", dtachProc{}, false
}

// socketForPID walks pid's ancestors looking for a `dtach` argv and returns its
// socket. "" means the process is not dtach-wrapped.
func (s dtachSnapshot) socketForPID(pid int) string {
	socket, _, _ := s.dtachServerForPID(pid)
	return socket
}

// attachClients returns the dtach attach clients for socket: dtach processes
// carrying socket's argv that have a controlling terminal. The server has none
// (it is daemonized), so the tty column separates the two.
func (s dtachSnapshot) attachClients(socket string) []dtachProc {
	var clients []dtachProc
	for _, proc := range s {
		if proc.TTY == "" || dtachSocketFromArgs(proc.Args) != socket {
			continue
		}
		clients = append(clients, proc)
	}
	return clients
}

// terminalForSocket names the terminal emulator holding socket's attach client,
// or "none" when the session is detached.
func (s dtachSnapshot) terminalForSocket(socket string) string {
	clients := s.attachClients(socket)
	if len(clients) == 0 {
		return "none"
	}
	names := make([]string, 0, len(clients))
	seen := map[string]bool{}
	for _, client := range clients {
		name := s.terminalAncestor(client.PID)
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// terminalAncestor walks up from pid to the terminal emulator process.
func (s dtachSnapshot) terminalAncestor(pid int) string {
	for hop := 0; hop < dtachTerminalHops; hop++ {
		proc, ok := s[pid]
		if !ok || pid <= 1 {
			break
		}
		if name := terminalNameFromArgs(proc.Args); name != "" {
			return name
		}
		pid = proc.PPID
	}
	return "unknown"
}

// terminalNameFromArgs names the terminal emulator a process argv belongs to.
func terminalNameFromArgs(args string) string {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return ""
	}
	switch strings.ToLower(filepath.Base(fields[0])) {
	case "wezterm-gui", "wezterm":
		return "wezterm"
	case "ghostty":
		return "ghostty"
	case "iterm", "iterm2":
		return "iterm"
	case "alacritty":
		return "alacritty"
	case "kitty":
		return "kitty"
	case "tmux":
		return "tmux"
	case "terminal":
		return "terminal"
	}
	return ""
}

// readDtachSnapshot reads one `ps` snapshot for the dtach join. It runs with
// TZ=UTC and LC_ALL=C so lstart parses without a local offset or locale trap.
func readDtachSnapshot(ctx context.Context) (dtachSnapshot, error) {
	runCtx, cancel := context.WithTimeout(ctx, dtachProbeTimeout)
	defer cancel()
	// #nosec G204 -- the command and flags are compile-time literals.
	cmd := exec.CommandContext(
		runCtx, "ps", "-axww", "-o", "pid=,ppid=,tty=,lstart=,args=",
	)
	cmd.Env = dtachProcEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.Wrap(ctx, err, "ps snapshot failed")
	}
	return parseDtachSnapshot(string(out)), nil
}

// readDtachSnapshot reads one `ps` snapshot for the dtach join. A spec can
// replace the `ps` call through the writer's dtachSnapshotFunc seam.
func (w *wrapperPaneTextWriter) readDtachSnapshot(
	ctx context.Context,
) (dtachSnapshot, error) {
	if w.dtachSnapshotFunc != nil {
		return w.dtachSnapshotFunc(ctx)
	}
	return readDtachSnapshot(ctx)
}

// dtachProcEnv is the environment for the single-pid `ps` reads: UTC start
// times and a C locale, so lstart parses without a local offset or a locale
// trap (the registry's procStart is UTC).
func dtachProcEnv() []string {
	return append(os.Environ(), "TZ=UTC", "LC_ALL=C")
}

// dtachProcStartLayout is `ps -o lstart=`'s format under LC_ALL=C.
const dtachProcStartLayout = "Mon Jan 2 15:04:05 2006"

// parseDtachProcStart parses a registry procStart or a `ps` lstart as UTC.
func parseDtachProcStart(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.ParseInLocation(dtachProcStartLayout, value, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// readDtachProc reads one process's row with a single-pid `ps` call, never a
// full snapshot. A spec can replace the call through the writer's dtachProcFunc
// seam.
func (w *wrapperPaneTextWriter) readDtachProc(
	ctx context.Context,
	pid int,
) (dtachProcRow, error) {
	if w.dtachProcFunc != nil {
		return w.dtachProcFunc(ctx, pid)
	}
	return readDtachProc(ctx, pid)
}

// readDtachProc runs `ps -ww -o pid=,ppid=,tty=,lstart=,args= -p <pid>` with
// TZ=UTC and LC_ALL=C. The error names only the pid: the argv column can carry
// secrets and is never echoed.
func readDtachProc(ctx context.Context, pid int) (dtachProcRow, error) {
	// #nosec G204 -- the command and flags are compile-time literals; the only
	// variable is a numeric pid, passed as its own argument (never through a shell).
	cmd := exec.CommandContext(
		ctx, "ps", "-ww", "-o", "pid=,ppid=,tty=,lstart=,args=", "-p", strconv.Itoa(pid),
	)
	cmd.Env = dtachProcEnv()
	out, err := cmd.Output()
	glog.V(2).Infof("dtach ps lookup pid=%d error=%v", pid, err)
	if err != nil {
		return dtachProcRow{}, errors.Wrapf(ctx, err, "ps -p %d failed", pid)
	}
	return parseDtachProc(ctx, string(out), pid)
}

// parseDtachProc reads one `ps -ww -o pid=,ppid=,tty=,lstart=,args= -p <pid>`
// row. The lstart column is five space-separated tokens and args is last
// because it contains spaces. An error names only the pid — never the args.
func parseDtachProc(ctx context.Context, output string, pid int) (dtachProcRow, error) {
	for _, line := range strings.Split(output, "\n") {
		select {
		case <-ctx.Done():
			return dtachProcRow{}, errors.Wrap(ctx, ctx.Err(), "parse dtach proc cancelled")
		default:
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		rowPID, err := strconv.Atoi(fields[0])
		if err != nil || rowPID != pid {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			return dtachProcRow{}, errors.Errorf(ctx, "parse ppid for pid %d failed", pid)
		}
		started, ok := parseDtachProcStart(strings.Join(fields[3:8], " "))
		if !ok {
			return dtachProcRow{}, errors.Errorf(ctx, "parse start time for pid %d failed", pid)
		}
		tty := fields[2]
		switch {
		case tty == "??" || tty == "":
			tty = ""
		case !strings.HasPrefix(tty, "/dev/"):
			tty = "/dev/" + tty
		}
		return dtachProcRow{
			PID:     pid,
			PPID:    ppid,
			TTY:     tty,
			Started: started,
			Args:    strings.TrimSpace(strings.Join(fields[8:], " ")),
		}, nil
	}
	return dtachProcRow{}, errors.Errorf(ctx, "ps returned no row for pid %d", pid)
}

// isUnixSocket reports whether path exists and is a unix-domain socket.
func isUnixSocket(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSocket != 0
}

// dtachFastFallback reports whether the single-pid lookup could not decide
// structurally (a live process whose `ps` row failed, or the hop bound was
// reached) and the full snapshot may be tried. A timeout never falls back: an
// overloaded host must return a retry at once instead of starting the 3 s
// snapshot that lost the answer.
func dtachFastFallback(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.DeadlineExceeded)
}

// dtachProcFailure classifies a failed single-pid `ps` read for pid: a timeout
// or an unprovable process is lookup-failed, a dead pid is not-wrapped, and
// only a live process whose row could not be read asks for the snapshot
// fallback.
func dtachProcFailure(
	ctx context.Context,
	err error,
	pid int,
) (DtachSocketState, bool) {
	if !dtachFastFallback(ctx, err) {
		glog.V(2).Infof("dtach socket lookup pid %d: %v", pid, err)
		return DtachSocketLookupFailed, false
	}
	alive, unknown := processState(pid)
	if unknown {
		return DtachSocketLookupFailed, false
	}
	if !alive {
		return DtachSocketNotWrapped, false
	}
	return "", true
}

// dtachStartMatches reports whether the registry procStart agrees with the ps
// start time; an absent or unparsable procStart cannot contradict the row.
func dtachStartMatches(procStart string, started time.Time) bool {
	want, ok := parseDtachProcStart(procStart)
	if !ok {
		return true
	}
	return want.Equal(started)
}

// fastDtachIdentity resolves the session's dtach socket from its registry pid
// with single-pid `ps` reads — the parent chain to the dtach server whose argv
// carries the socket — and proves the process identity on the way.
//
// ⚠️ It returns fallback=true only for structural cases (a live process whose
// `ps` row could not be read, or the hop bound reached). A timeout or a failed
// read is DtachSocketLookupFailed, never "not dtach" (#763's rule stays).
func (w *wrapperPaneTextWriter) fastDtachIdentity(
	ctx context.Context,
	record sessionProcessRecord,
) (identity dtachIdentity, state DtachSocketState, fallback bool) {
	pid := record.PID
	var sessionStart time.Time
	for hop := 0; hop < dtachAncestorHops; hop++ {
		select {
		case <-ctx.Done():
			return dtachIdentity{}, DtachSocketLookupFailed, false
		default:
		}
		if pid <= 1 {
			return dtachIdentity{}, DtachSocketNotWrapped, false
		}
		row, err := w.readDtachProc(ctx, pid)
		if err != nil {
			state, fallback = dtachProcFailure(ctx, err, pid)
			return dtachIdentity{}, state, fallback
		}
		if hop == 0 {
			sessionStart = row.Started
			if !dtachStartMatches(record.ProcStart, row.Started) {
				// The pid now names a different process: the record is stale.
				return dtachIdentity{}, DtachSocketNotWrapped, false
			}
		}
		if socket := dtachSocketFromArgs(row.Args); socket != "" {
			if !isUnixSocket(socket) {
				return dtachIdentity{}, DtachSocketLookupFailed, false
			}
			return dtachIdentity{
				SessionPID:   record.PID,
				SessionStart: sessionStart,
				ServerPID:    row.PID,
				ServerStart:  row.Started,
				Socket:       socket,
			}, DtachSocketFound, false
		}
		pid = row.PPID
	}
	return dtachIdentity{}, "", true
}

// rememberDtachIdentity stores what the lookup resolved for sessionID, so the
// pre-write check can tell a replaced process or server from the one resolved.
func (w *wrapperPaneTextWriter) rememberDtachIdentity(
	sessionID string,
	identity dtachIdentity,
) {
	w.dtachIdentitiesMu.Lock()
	defer w.dtachIdentitiesMu.Unlock()
	if w.dtachIdentities == nil {
		w.dtachIdentities = map[string]dtachIdentity{}
	}
	w.dtachIdentities[sessionID] = identity
}

// resolvedDtachIdentity returns the identity the last lookup resolved for
// sessionID, if any.
func (w *wrapperPaneTextWriter) resolvedDtachIdentity(
	sessionID string,
) (dtachIdentity, bool) {
	w.dtachIdentitiesMu.Lock()
	defer w.dtachIdentitiesMu.Unlock()
	identity, ok := w.dtachIdentities[sessionID]
	return identity, ok
}

// snapshotDtachIdentity resolves the session's socket and identity from the
// full process snapshot — the structural fallback used only when a single-pid
// `ps` row cannot be read for a live process. It applies the same start-time
// and live-socket checks as the fast path, so the pre-write check can verify a
// fallback-resolved socket the same way.
func (w *wrapperPaneTextWriter) snapshotDtachIdentity(
	ctx context.Context,
	record sessionProcessRecord,
) (dtachIdentity, DtachSocketState) {
	snap, err := w.readDtachSnapshot(ctx)
	if err != nil {
		glog.V(2).Infof("dtach snapshot for session: %v", err)
		return dtachIdentity{}, DtachSocketLookupFailed
	}
	socket, server, ok := snap.dtachServerForPID(record.PID)
	if !ok {
		return dtachIdentity{}, DtachSocketNotWrapped
	}
	sessionRow, hasSession := snap[record.PID]
	if !hasSession || !dtachStartMatches(record.ProcStart, sessionRow.Started) {
		return dtachIdentity{}, DtachSocketNotWrapped
	}
	if !isUnixSocket(socket) {
		return dtachIdentity{}, DtachSocketLookupFailed
	}
	return dtachIdentity{
		SessionPID:   record.PID,
		SessionStart: sessionRow.Started,
		ServerPID:    server.PID,
		ServerStart:  server.Started,
		Socket:       socket,
	}, DtachSocketFound
}

// DtachSocketVerify re-proves that socket still belongs to sessionID's current
// process identity. It runs immediately before a socket write: a stale record,
// a reused pid, a replaced dtach server or a socket path re-created for another
// session answers false, so the caller retries and writes nothing.
func (w *wrapperPaneTextWriter) DtachSocketVerify(
	ctx context.Context,
	sessionID string,
	socket string,
) bool {
	lookupCtx, cancel := context.WithTimeout(ctx, dtachLookupTimeout)
	defer cancel()
	record, ok, err := w.boundedRegistryLookup(lookupCtx, sessionID)
	if err != nil || !ok || record.PID <= 0 {
		return false
	}
	identity, state, fallback := w.fastDtachIdentity(lookupCtx, record)
	if fallback {
		identity, state = w.snapshotDtachIdentity(ctx, record)
	}
	if state != DtachSocketFound || identity.Socket != socket {
		return false
	}
	if prev, ok := w.resolvedDtachIdentity(sessionID); ok {
		if prev.SessionPID != identity.SessionPID ||
			!prev.SessionStart.Equal(identity.SessionStart) ||
			prev.ServerPID != identity.ServerPID ||
			!prev.ServerStart.Equal(identity.ServerStart) {
			return false
		}
	}
	return true
}

// DtachSocketLookup resolves the dtach socket hosting the session's claude
// process and reports what the lookup proved.
//
// ⚠️ A failed or timed-out lookup is DtachSocketLookupFailed, not
// DtachSocketNotWrapped. Reading it as "not under dtach" refused the delivery
// with `no pane on …` and lost the board answer (`ps snapshot failed:
// signal: killed`).
//
// ⚠️ The fast single-pid path runs first; the full `ps -axww` snapshot is only
// a fallback for structural cases and never the first attempt. A timeout on the
// fast path returns a retry at once — starting the 3 s snapshot on an
// overloaded host is the loss this lookup removes.
func (w *wrapperPaneTextWriter) DtachSocketLookup(
	ctx context.Context,
	sessionID string,
) (string, DtachSocketState) {
	started := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, dtachLookupTimeout)
	defer cancel()
	record, ok, err := w.boundedRegistryLookup(lookupCtx, sessionID)
	if err != nil {
		// A registry read that timed out or failed is a failed lookup: the
		// duration line still records it so the 24 h reading covers every lookup.
		glog.V(2).Infof(
			"dtach socket lookup session=%s path=%s state=%s duration_ms=%d error=%v",
			shortID(sessionID), "fast", DtachSocketLookupFailed,
			time.Since(started).Milliseconds(), err,
		)
		return "", DtachSocketLookupFailed
	}
	if !ok || record.PID <= 0 {
		return "", DtachSocketNotWrapped
	}
	identity, state, fallback := w.fastDtachIdentity(lookupCtx, record)
	path := "fast"
	if fallback {
		path = "snapshot"
		identity, state = w.snapshotDtachIdentity(ctx, record)
	}
	// Success-path evidence: `path=fast` proves the full process snapshot did not
	// run at answer time (SC4), and `duration_ms` is the reading the 24 h
	// percentile is taken from (SC3).
	glog.V(2).Infof(
		"dtach socket lookup session=%s path=%s state=%s duration_ms=%d",
		shortID(sessionID), path, state, time.Since(started).Milliseconds(),
	)
	if state != DtachSocketFound {
		return "", state
	}
	w.rememberDtachIdentity(sessionID, identity)
	return identity.Socket, DtachSocketFound
}

// registryLookupOutcome is one session-registry lookup's result.
type registryLookupOutcome struct {
	record sessionProcessRecord
	ok     bool
	err    error
}

// boundedRegistryLookup runs the session-registry lookup under ctx's deadline:
// a stalled registry read returns at the deadline instead of holding the whole
// socket lookup past its budget. The read itself cannot be interrupted, so it
// runs on a background runner; a late result is dropped (the channel is
// buffered once) and the caller answers `lookup-failed`.
func (w *wrapperPaneTextWriter) boundedRegistryLookup(
	ctx context.Context,
	sessionID string,
) (sessionProcessRecord, bool, error) {
	resultCh := make(chan registryLookupOutcome, 1)
	// run.BackgroundRunner rather than a raw goroutine: a raw goroutine outside
	// a main entry point is barred by go-concurrency/no-raw-go-func.
	runner := run.NewBackgroundRunner(context.WithoutCancel(ctx))
	if err := runner.Run(func(context.Context) error {
		record, ok, err := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
		resultCh <- registryLookupOutcome{record: record, ok: ok, err: err}
		return nil
	}); err != nil {
		return sessionProcessRecord{}, false, errors.Wrap(ctx, err, "start registry lookup")
	}
	select {
	case res := <-resultCh:
		return res.record, res.ok, res.err
	case <-ctx.Done():
		return sessionProcessRecord{}, false, errors.Wrap(ctx, ctx.Err(), "registry lookup")
	}
}

// DtachSocket resolves the dtach socket hosting the session's claude process.
func (w *wrapperPaneTextWriter) DtachSocket(ctx context.Context, sessionID string) (string, bool) {
	socket, state := w.DtachSocketLookup(ctx, sessionID)
	return socket, state == DtachSocketFound
}

// SessionStatus returns the session's own live status from the Claude Code
// session registry.
func (w *wrapperPaneTextWriter) SessionStatus(
	ctx context.Context,
	sessionID string,
) (string, bool) {
	record, ok, _ := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
	if !ok {
		return "", false
	}
	status := strings.ToLower(strings.TrimSpace(record.Status))
	return status, status != ""
}

// DtachTerminal names the terminal holding the socket's attach client.
func (w *wrapperPaneTextWriter) DtachTerminal(ctx context.Context, socket string) string {
	if socket == "" {
		return "unknown"
	}
	snap, err := w.readDtachSnapshot(ctx)
	if err != nil {
		return "unknown"
	}
	return snap.terminalForSocket(socket)
}

// DtachScreen reads the session's rendered screen.
//
// ⚠️ It attaches a SHORT-LIVED second dtach client with `-r ctrl_l`, which makes
// Claude Code repaint its whole screen into the pty, and captures that repaint.
// dtach supports simultaneous clients: the operator's own client stays attached
// and keeps receiving after this one exits. The capture pty is sized to the
// session's own pty (TIOCGWINSZ on the claude tty) so the attach does not resize
// the session.
func (w *wrapperPaneTextWriter) DtachScreen(
	ctx context.Context,
	sessionID string,
	socket string,
) (string, bool) {
	if socket == "" {
		return "", false
	}
	rows, cols := w.dtachPTYSize(ctx, sessionID)
	master, slave, err := OpenPTY(ctx, rows, cols)
	if err != nil {
		glog.V(2).Infof("dtach screen for session %s: open pty: %v", shortID(sessionID), err)
		return "", false
	}
	defer master.Close()
	defer slave.Close()
	// #nosec G204 -- dtach is the resolved binary; socket is read from the session's own argv.
	cmd := exec.CommandContext(ctx, "dtach", "-a", socket, "-r", "ctrl_l", "-E")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		glog.V(2).Infof("dtach screen for session %s: attach: %v", shortID(sessionID), err)
		return "", false
	}
	screen, ok := ReadPTYUntilQuiet(master, dtachScreenTimeout, dtachScreenQuiet)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !ok || strings.TrimSpace(screen) == "" {
		return "", false
	}
	return screen, true
}

// DtachSendText writes text through the socket without Enter (`dtach -p`).
func (w *wrapperPaneTextWriter) DtachSendText(
	ctx context.Context,
	socket string,
	text string,
) error {
	if socket == "" {
		return errors.New(ctx, "no dtach socket to write to")
	}
	runCtx, cancel := context.WithTimeout(ctx, dtachSendTimeout)
	defer cancel()
	// #nosec G204 -- dtach is the resolved binary; socket is the session's own socket path; text is on stdin.
	cmd := exec.CommandContext(runCtx, "dtach", "-p", socket)
	cmd.Stdin = strings.NewReader(text)
	cmd.WaitDelay = 500 * time.Millisecond
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.Wrapf(
			ctx,
			err,
			"dtach -p %s failed: %s",
			socket,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

// dtachPTYSize returns the size the capture pty must use: the session's own pty
// size when readable, else the defaults.
func (w *wrapperPaneTextWriter) dtachPTYSize(ctx context.Context, sessionID string) (int, int) {
	record, ok, _ := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
	if !ok || record.PID <= 0 {
		return dtachDefaultRows, dtachDefaultCols
	}
	tty := processTTY(ctx, record.PID)
	if tty == "" {
		return dtachDefaultRows, dtachDefaultCols
	}
	if rows, cols, sizeOK := readTTYSize(tty); sizeOK && rows > 0 && cols > 0 {
		return rows, cols
	}
	return dtachDefaultRows, dtachDefaultCols
}

// processTTY returns the tty device of pid, or "" when it has none.
func processTTY(ctx context.Context, pid int) string {
	runCtx, cancel := context.WithTimeout(ctx, paneTextTimeout)
	defer cancel()
	// #nosec G204 -- the command and flags are compile-time literals; pid is numeric.
	raw, err := exec.CommandContext(runCtx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	tty := strings.TrimSpace(string(raw))
	if tty == "" || tty == "??" {
		return ""
	}
	if !strings.HasPrefix(tty, "/dev/") {
		return "/dev/" + tty
	}
	return tty
}

// readTTYSize reads a terminal's current window size.
func readTTYSize(tty string) (int, int, bool) {
	// #nosec G304 -- tty is a device path read from ps for the session's own pid.
	file, err := os.OpenFile(tty, os.O_RDONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return 0, 0, false
	}
	defer file.Close()
	ws, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws == nil {
		return 0, 0, false
	}
	return int(ws.Row), int(ws.Col), true
}

// SetPTYSize sets a pty's window size, clamping out-of-range values to the
// capture defaults. It is exported so the menu route can restore a session's
// layout before detaching its own client.
func SetPTYSize(ctx context.Context, file *os.File, rows, cols int) error {
	if rows < 1 || rows > 65535 {
		rows = dtachDefaultRows
	}
	if cols < 1 || cols > 65535 {
		cols = dtachDefaultCols
	}
	//nolint:gosec // G115: rows and cols are clamped to 1..65535 above.
	winsize := &unix.Winsize{Row: uint16(rows), Col: uint16(cols)}
	if err := unix.IoctlSetWinsize(int(file.Fd()), unix.TIOCSWINSZ, winsize); err != nil {
		return errors.Wrap(ctx, err, "set pty size failed")
	}
	return nil
}

// ReadPTYUntilQuiet reads the pty until it has been quiet for quiet, or total
// elapsed, and returns what was captured.
func ReadPTYUntilQuiet(master *os.File, total, quiet time.Duration) (string, bool) {
	fd := int(master.Fd())
	deadline := time.Now().Add(total)
	buf := make([]byte, 0, 8192)
	var lastData time.Time
	for {
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
		if len(buf) > 0 && now.Sub(lastData) >= quiet {
			break
		}
		//nolint:gosec // G115: fd is a non-negative pty descriptor.
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 100)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			break
		}
		if n == 0 || fds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		chunk := make([]byte, 65536)
		read, err := unix.Read(fd, chunk)
		if err != nil || read <= 0 {
			break
		}
		buf = append(buf, chunk[:read]...)
		lastData = time.Now()
		if len(buf) >= dtachScreenMaxBytes {
			break
		}
	}
	return string(buf), len(buf) > 0
}

// Compile-time guard: the writer is the production dtach delivery.
var _ DtachDelivery = (*wrapperPaneTextWriter)(nil)

var _ DtachSocketResolver = (*wrapperPaneTextWriter)(nil)
