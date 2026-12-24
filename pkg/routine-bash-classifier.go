// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

const (
	// RoutineBashClassifierDefault is the classifier the Bash rule runs when the
	// setting is empty: claude-wrapper's permission-tier subcommand. The
	// marketplace clone's scripts/permission-tier.py was deleted
	// (claude-supervisor e0f2dbecb, 2026-12-21) and replaced by this Go
	// subcommand, so the default is the stable Homebrew cask symlink the
	// launchd job's PATH already resolves.
	RoutineBashClassifierDefault = "/opt/homebrew/bin/claude-wrapper"

	// RoutineBashClassifierSubcommand is the claude-wrapper subcommand that
	// rates a tool call: `--payload <Tool: text>` for a stored card, or
	// `--tool Bash --input -` with the command on stdin.
	RoutineBashClassifierSubcommand = "permission-tier"

	// RoutineBashClassifierOff disables the Bash rule — the rollback.
	RoutineBashClassifierOff = "off"

	// RoutineBashClassifierTimeout is the most one gate can delay a settle cycle.
	RoutineBashClassifierTimeout = 5 * time.Second

	// PermissionTierTimeout bounds one permission-tier classification at card
	// push time. It is longer than RoutineBashClassifierTimeout on purpose: the
	// push sits outside the settle cycle, and a deadline hit routes a
	// manager-rated card to the operator (the fail-closed direction). On
	// 2026-12-22 host load averages of 47–77 pushed `claude-wrapper
	// permission-tier` (13 ms normally) past the then-shared 5 s deadline 14
	// times, and 10 manager-rated cards reached the operator. Matches the 20 s
	// `attention-ask` already allows the same subcommand.
	PermissionTierTimeout = 20 * time.Second

	// routineBashClassifierOutputCap bounds what the classifier's stdout may
	// occupy. A larger answer is not a verdict.
	routineBashClassifierOutputCap = 64 * 1024
)

// The classifier's tiers. Only allowlist is ever an allow.
const (
	RoutineBashTierAllowlist = "allowlist"
	RoutineBashTierManager   = "manager"
	RoutineBashTierOperator  = "operator"
)

//counterfeiter:generate -o ../mocks/routine-bash-classifier.go --fake-name RoutineBashClassifier . RoutineBashClassifier

// RoutineBashClassifier rates a Bash command with claude-supervisor's
// permission classifier.
type RoutineBashClassifier interface {
	// Classify returns the tier the classifier assigned to command.
	//
	// ⚠️ Every failure is an error, never a tier: a non-zero exit, a deadline, a
	// launch failure, oversized or unparseable output, and a missing or unknown
	// tier. The error text never carries the command or the classifier's output.
	Classify(ctx context.Context, command string) (string, error)
}

// PermissionTierer rates a stored attention card by the classifier's tier.
//
// ⚠️ It takes the card PAYLOAD, not a command: every permission card carries the
// `Tool: text` form, and the classifier's `--payload` route splits that into the
// tool name and the tool's own input — so an `Edit` / `Write` / `mcp__*` card is
// rated by its own rules instead of the Bash ones. The bridge does not parse the
// form itself: a second copy of that parser would drift from the script's.
type PermissionTierer interface {
	// ClassifyPayload returns the tier the classifier assigned to payload.
	//
	// ⚠️ Every failure is an error, never a tier — the same contract as
	// Classify. The error text never carries the payload or the output.
	ClassifyPayload(ctx context.Context, payload string) (string, error)
}

// fullPayloadPermissionTierer rates a permission payload the caller holds in
// full, not cut at the store cap. It is optional and unexported so a tierer that
// implements only PermissionTierer keeps the capped call and fails closed on a
// cut payload.
type fullPayloadPermissionTierer interface {
	// ClassifyFullPayload returns the tier the classifier assigned to the full
	// payload. The payload goes on stdin, never argv, so it does not appear in
	// the process list.
	ClassifyFullPayload(ctx context.Context, payload string) (string, error)
}

// NewRoutineBashClassifier creates the exec client.
//
// The binary and its fixed leading arguments (the `permission-tier` subcommand)
// are injected so a spec can drive the real exec path against a fake classifier.
func NewRoutineBashClassifier(
	binary string,
	binaryArgs []string,
	timeout time.Duration,
) RoutineBashClassifier {
	return newRoutineBashClassifier(binary, binaryArgs, timeout)
}

// newRoutineBashClassifier builds the concrete client, so one construction can
// serve both interfaces the type implements.
func newRoutineBashClassifier(
	binary string,
	binaryArgs []string,
	timeout time.Duration,
) *routineBashClassifier {
	return &routineBashClassifier{
		binary:     binary,
		binaryArgs: append([]string(nil), binaryArgs...),
		timeout:    timeout,
	}
}

type routineBashClassifier struct {
	binary     string
	binaryArgs []string
	timeout    time.Duration
}

// Classify runs `<binary> <binaryArgs…> --tool Bash --input -` with the command
// on stdin.
//
// ⚠️ The command is a headless child's text, so it reaches the classifier only
// on stdin — never in argv, never through a shell.
func (c *routineBashClassifier) Classify(ctx context.Context, command string) (string, error) {
	return c.run(ctx, []string{"--tool", "Bash", "--input", "-"}, command)
}

// ClassifyPayload runs `<binary> <binaryArgs…> --payload <payload>`.
//
// ⚠️ The payload goes on argv, unlike a Bash command: `--payload` has no stdin
// form, and a card payload is bounded — the classifier itself rates a payload
// cut at its own cap `operator` — so argv cannot grow without bound. The payload
// is operator-facing card text that the board already displays; it is not a
// credential, and `childEnv` still keeps the service's environment out of reach.
func (c *routineBashClassifier) ClassifyPayload(
	ctx context.Context,
	payload string,
) (string, error) {
	return c.run(ctx, []string{"--payload", payload}, "")
}

// ClassifyFullPayload runs `<binary> <binaryArgs…> --payload-full --payload -`
// with the full payload on stdin.
//
// ⚠️ The full text can be up to the producer's 4,000-rune detail, so it reaches
// the classifier only on stdin — never in argv, where the process list would
// show it. The classifier's capped `--payload <text>` path is unchanged.
func (c *routineBashClassifier) ClassifyFullPayload(
	ctx context.Context,
	payload string,
) (string, error) {
	return c.run(ctx, []string{"--payload-full", "--payload", "-"}, payload)
}

// run executes the classifier with argv after the binary and its fixed leading
// arguments, feeding stdin, and reads the one JSON verdict it prints.
func (c *routineBashClassifier) run(
	ctx context.Context,
	argv []string,
	stdin string,
) (string, error) {
	commandCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	full := make([]string, 0, len(c.binaryArgs)+len(argv))
	full = append(full, c.binaryArgs...)
	full = append(full, argv...)
	// #nosec G204 -- the binary and its subcommand are operator configuration;
	// the gate-supplied command is stdin and the payload is stored card text.
	cmd := exec.CommandContext(commandCtx, c.binary, full...)
	cmd.Env = childEnv()
	cmd.Stdin = strings.NewReader(stdin)
	stdout := &cappedBuffer{limit: routineBashClassifierOutputCap}
	cmd.Stdout = stdout
	// ⚠️ Its own process group, killed as a group: a classifier that forked a
	// child would otherwise leave it holding stdout open past the deadline.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// ⚠️ WaitDelay is the per-call timeout, not a short fixed bound. A fixed
	// 250 ms expired after the classifier had already exited whenever the stdout
	// copy goroutine was slow to run under host load (2026-12-23/24 window:
	// 8 permission-tier cards and 13 routine Bash gates failed as
	// `class=waitdelay output held open`, none of them a timeout). The bound
	// still caps the call — a child that holds stdout past the deadline is still
	// a `class=waitdelay` error and still routes the card to the operator.
	cmd.WaitDelay = c.timeout
	err := cmd.Run()
	// ⚠️ The group is killed only when Run hit the deadline or the WaitDelay:
	// then a member still holds the group (and so its id) alive. After a clean
	// exit the id may already belong to an unrelated group.
	deadlineHit := commandCtx.Err() != nil
	waitDelayHit := errors.Is(err, exec.ErrWaitDelay)
	if cmd.Process != nil && (deadlineHit || waitDelayHit) {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		// ⚠️ A process killed by the deadline is NOT a verdict.
		if deadlineHit {
			return "", errors.Errorf(ctx, "classifier class=timeout did not complete")
		}
		// ⚠️ Nor is one whose output a leftover child still held open.
		if waitDelayHit {
			return "", errors.Errorf(ctx, "classifier class=waitdelay output held open")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", errors.Errorf(ctx, "classifier class=exit code=%d", exitErr.ExitCode())
		}
		return "", errors.Errorf(ctx, "classifier class=launch failed")
	}
	if stdout.overflow {
		return "", errors.Errorf(
			ctx,
			"classifier class=oversize output over %d bytes",
			stdout.limit,
		)
	}
	var verdict struct {
		Tier *string `json:"tier"`
	}
	// ⚠️ The parse error is not wrapped: its text quotes the classifier's output.
	if err := json.Unmarshal(bytes.TrimSpace(stdout.buf.Bytes()), &verdict); err != nil {
		return "", errors.Errorf(ctx, "classifier class=parse output is not one JSON object")
	}
	if verdict.Tier == nil {
		return "", errors.Errorf(ctx, "classifier class=parse output has no tier")
	}
	switch *verdict.Tier {
	case RoutineBashTierAllowlist, RoutineBashTierManager, RoutineBashTierOperator:
		return *verdict.Tier, nil
	default:
		return "", errors.Errorf(ctx, "classifier class=tier unknown tier")
	}
}

// cappedBuffer keeps at most limit bytes and records that more arrived.
//
// ⚠️ It reports every write as accepted, so a chatty child is never blocked on
// a full pipe while the deadline runs out.
type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	if len(p) > room {
		b.overflow = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

// routineBashClassifierPath resolves setting to the classifier path, or "" with
// the reason it is disabled ("off", "not-absolute" or "missing"). It logs
// nothing, so the availability metric can resolve on every scrape.
func routineBashClassifierPath(setting string) (string, string) {
	if setting == RoutineBashClassifierOff {
		return "", "off"
	}
	if setting == "" {
		setting = RoutineBashClassifierDefault
	}
	path := expandHome(setting)
	if !filepath.IsAbs(path) {
		return "", "not-absolute"
	}
	if _, err := os.Stat(path); err != nil {
		return "", "missing"
	}
	return path, ""
}

// ResolveRoutineBashClassifier turns the setting into the classifier path, or ""
// when the Bash rule is disabled.
//
// Empty is the default (claude-wrapper); `off` disables the rule; a path that
// does not exist disables it too and logs one startup warning, because a host
// without claude-wrapper installed has nothing to classify with and refusing to
// boot over it would take the board down.
func ResolveRoutineBashClassifier(setting string) string {
	path, reason := routineBashClassifierPath(setting)
	if path != "" || reason == "off" {
		return path
	}
	logPath := setting
	if logPath == "" {
		logPath = RoutineBashClassifierDefault
	}
	glog.Warningf(
		"job=attention-watcher action=routine_bash_classifier_disabled reason=%s path=%q",
		reason,
		expandHome(logPath),
	)
	return ""
}

// NewDefaultRoutinePolicy builds the settle arm's production policy from the
// classifier setting: the workspace Read rule always, the Bash rule when the
// setting resolves to an existing classifier. The verdict cache expires on the
// wall clock, the same clock the settle arm's hold interval reads.
func NewDefaultRoutinePolicy(setting string) RoutinePolicy {
	path := ResolveRoutineBashClassifier(setting)
	if path == "" {
		return NewRoutinePolicy(nil)
	}
	return NewRoutinePolicy(
		nil,
		WithRoutineBashClassifier(
			NewRoutineBashClassifier(
				path,
				[]string{RoutineBashClassifierSubcommand},
				RoutineBashClassifierTimeout,
			),
			libtime.NewCurrentDateTime(),
		),
	)
}

// NewPermissionTierer creates the payload-classifying client.
//
// The binary and its fixed leading arguments are injected so a spec can drive
// the real exec path — argv included — against a fake classifier.
func NewPermissionTierer(
	binary string,
	binaryArgs []string,
	timeout time.Duration,
) PermissionTierer {
	return newRoutineBashClassifier(binary, binaryArgs, timeout)
}

// NewDefaultPermissionTierer builds the store's permission tierer from the same
// setting the Bash rule reads: nil when the classifier is off, not absolute, or
// missing, so a permission gate then targets the operator — the fail-open
// direction, and the rollback this setting already means for the settle arm.
// It gets PermissionTierTimeout, not the settle arm's shorter deadline.
//
// ⚠️ The nil return is a literal nil, not a typed one: a typed-nil interface is
// non-nil, and the store would then call a nil receiver and panic on every
// permission push.
func NewDefaultPermissionTierer(setting string) PermissionTierer {
	path := ResolveRoutineBashClassifier(setting)
	if path == "" {
		return nil
	}
	return newRoutineBashClassifier(
		path,
		[]string{RoutineBashClassifierSubcommand},
		PermissionTierTimeout,
	)
}

// Compile-time guard.
var _ RoutineBashClassifier = (*routineBashClassifier)(nil)

var _ PermissionTierer = (*routineBashClassifier)(nil)

var _ fullPayloadPermissionTierer = (*routineBashClassifier)(nil)
