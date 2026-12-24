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
	"github.com/golang/glog"
	"golang.org/x/sys/unix"
)

// The dtach socket arm's bounds and defaults.
const (
	// dtachProbeTimeout bounds one `ps` snapshot used to resolve a session's
	// dtach socket and its attach client's terminal.
	dtachProbeTimeout = 3 * time.Second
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

// dtachProc is one `ps` row reduced to the fields the dtach join reads.
type dtachProc struct {
	PID  int
	PPID int
	// TTY is the normalized device path ("/dev/ttys042") or "" when the process
	// has no controlling terminal.
	TTY  string
	Args string
}

// dtachSnapshot is one `ps` read keyed by pid.
type dtachSnapshot map[int]dtachProc

// parseDtachSnapshot reads `ps -axww -o pid=,ppid=,tty=,args=` output. The args
// column is last because it contains spaces.
func parseDtachSnapshot(output string) dtachSnapshot {
	snap := dtachSnapshot{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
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
		tty := fields[2]
		switch {
		case tty == "??" || tty == "":
			tty = ""
		case !strings.HasPrefix(tty, "/dev/"):
			tty = "/dev/" + tty
		}
		snap[pid] = dtachProc{
			PID:  pid,
			PPID: ppid,
			TTY:  tty,
			Args: strings.TrimSpace(strings.Join(fields[3:], " ")),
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

// socketForPID walks pid's ancestors looking for a `dtach` argv and returns its
// socket. "" means the process is not dtach-wrapped.
func (s dtachSnapshot) socketForPID(pid int) string {
	for hop := 0; hop < dtachAncestorHops; hop++ {
		proc, ok := s[pid]
		if !ok || pid <= 1 {
			return ""
		}
		if socket := dtachSocketFromArgs(proc.Args); socket != "" {
			return socket
		}
		pid = proc.PPID
	}
	return ""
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

// readDtachSnapshot reads one `ps` snapshot for the dtach join.
func readDtachSnapshot(ctx context.Context) (dtachSnapshot, error) {
	runCtx, cancel := context.WithTimeout(ctx, dtachProbeTimeout)
	defer cancel()
	// #nosec G204 -- the command and flags are compile-time literals.
	out, err := exec.CommandContext(runCtx, "ps", "-axww", "-o", "pid=,ppid=,tty=,args=").Output()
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

// DtachSocketLookup resolves the dtach socket hosting the session's claude
// process and reports what the lookup proved.
//
// ⚠️ A failed or timed-out `ps` snapshot is DtachSocketLookupFailed, not
// DtachSocketNotWrapped. Reading it as "not under dtach" refused the delivery
// with `no pane on …` and lost the board answer (measured 2026-12-23: card
// a849af4b, session 62dd8eaf, `ps snapshot failed: signal: killed`).
func (w *wrapperPaneTextWriter) DtachSocketLookup(
	ctx context.Context,
	sessionID string,
) (string, DtachSocketState) {
	record, ok, err := w.sessionRegistry().lookup(ctx, w.sessionsDir(), sessionID)
	if err != nil {
		return "", DtachSocketLookupFailed
	}
	if !ok || record.PID <= 0 {
		return "", DtachSocketNotWrapped
	}
	snap, err := w.readDtachSnapshot(ctx)
	if err != nil {
		glog.V(2).Infof("dtach socket for session %s: %v", shortID(sessionID), err)
		return "", DtachSocketLookupFailed
	}
	socket := snap.socketForPID(record.PID)
	if socket == "" {
		return "", DtachSocketNotWrapped
	}
	return socket, DtachSocketFound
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
