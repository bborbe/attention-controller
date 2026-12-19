// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command deploy restarts the attention board's launchd job and refuses to call
// the deploy done until the board serves the installed build — restoring the
// previous binary when it does not.
//
// It is the gate `make install`, `make launchd-reload` and
// `ac-deploy-attention-controller.sh` all run, so the three entry points cannot
// drift: the readiness proof, the two failure classes and the rollback are
// implemented once, here.
//
// Exit codes, because the callers act on them:
//
//	0  the installed build serves
//	1  the start failed and the previous binary serves again
//	2  the start failed and the board is dark (no .prev, or .prev failed too)
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

// defaultLabel is the launchd job the Mac board runs as.
const defaultLabel = "com.github.bborbe.attention-controller"

// legacyDefaultLabel is the pre-rename job label stopped by default before the
// new job starts, so a direct cmd/deploy invocation also retires it.
const legacyDefaultLabel = "com.bborbe.attention-controller"

func main() {
	// ⚠️ A signal must reach the driver, not kill it. An interrupt between
	// `launchctl bootout` and the readiness proof would otherwise leave the job
	// booted out with no rollback and no verdict — the board dark and nobody
	// told. The driver's own cancel path then stops polling and returns.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// ⚠️ A SECOND interrupt must kill the process. NotifyContext keeps swallowing
	// the signal for as long as its handler is installed, so restoring the
	// default as soon as the first one lands is what leaves the operator an
	// escape hatch when the rollback is the thing that is stuck.
	go func() {
		<-ctx.Done()
		stop()
	}()
	outcome, err := run(ctx, os.Args[1:])
	if err != nil {
		// ⚠️ Exactly one line: for a dark board this line plus the exit code is
		// the whole signal, because no store exists to post a card to.
		_, _ = fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(exitCode(outcome))
}

// exitCode maps an outcome to the process exit code.
//
// ⚠️ 2 means the board is DARK and 3 means nothing was touched. Collapsing the
// two would fire a dark-board alarm for a deploy refused before it restarted
// anything (an unstamped build, an unreadable identity, a flag error).
func exitCode(outcome deploy.Outcome) int {
	switch outcome {
	case deploy.Healthy:
		return 0
	case deploy.RolledBack:
		return 1
	case deploy.Aborted:
		return 3
	default:
		return 2
	}
}

// run parses the flags, wires the real collaborators and runs the driver.
func run(ctx context.Context, args []string) (deploy.Outcome, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return deploy.Aborted, errors.Wrap(ctx, err, "resolve home directory failed")
	}
	flags := flag.NewFlagSet("deploy", flag.ContinueOnError)
	mode := flags.String("mode", string(deploy.InstallMode), "entry point: install or reload")
	bin := flags.String(
		"bin",
		"",
		"installed binary path (default: the Go binary the plist's ProgramArguments[0] resolves to, following a shell shim)",
	)
	guardInstall := flags.String(
		"guard-install", "",
		"refuse when the launchd job runs a different binary than this install destination",
	)
	expect := flags.String(
		"expect", "",
		"commit the board must serve; empty means the installed binary's own identity",
	)
	prev := flags.String("prev", "", "previous binary path (default <bin>.prev)")
	label := flags.String("label", defaultLabel, "launchd job label")
	legacyLabel := flags.String(
		"legacy-label", legacyDefaultLabel,
		"pre-rename launchd job label stopped before the new job starts",
	)
	plist := flags.String(
		"plist", filepath.Join(home, "Library", "LaunchAgents", defaultLabel+".plist"),
		"launchd plist path",
	)
	board := flags.String("board", "http://localhost:18080", "board base URL")
	readinessTimeout := flags.Duration(
		"readiness-timeout", deploy.ReadinessTimeout, "how long a start may take to serve",
	)
	rollbackBudget := flags.Duration(
		"rollback-budget", deploy.RollbackBudget, "how long a rollback may take to serve",
	)
	poll := flags.Duration("poll", deploy.PollInterval, "how often the board is probed")
	if err := flags.Parse(args); err != nil {
		return deploy.Aborted, err
	}
	if *bin == "" {
		resolved, resolveErr := resolveBin(ctx, "", *plist)
		if resolveErr != nil {
			return deploy.Aborted, resolveErr
		}
		*bin = resolved
	}
	if *guardInstall != "" {
		return runGuardInstall(ctx, *bin, *guardInstall)
	}
	if *prev == "" {
		*prev = *bin + ".prev"
	}
	driver := &deploy.Driver{
		Mode: deploy.Mode(*mode),
		Supervisor: &deploy.LaunchctlSupervisor{
			Label:       *label,
			LegacyLabel: *legacyLabel,
			Plist:       *plist,
			UID:         os.Getuid(),
		},
		Prober: newProber(*board),
		Binary: &deploy.FileBinary{Bin: *bin, Prev: *prev},
		Expect: *expect,
		Board: &deploy.HTTPCardPoster{
			URL: strings.TrimSuffix(*board, "/") + "/api/1.0/attention",
		},
		ReadinessTimeout: *readinessTimeout,
		RollbackBudget:   *rollbackBudget,
		PollInterval:     *poll,
		Now:              time.Now,
		Sleep:            time.Sleep,
		Log:              os.Stdout,
	}
	// ⚠️ The outcome comes from Run's own return value, never from classifying
	// the error: a plain wrapped error carries no class, so deriving it would
	// collapse every abort back to "board dark".
	return driver.Run(ctx)
}

// runGuardInstall checks that the install destination is the binary the launchd
// job executes: Healthy when they match, Aborted naming both paths when they do
// not. It runs before the driver so a mismatch never restarts anything.
func runGuardInstall(ctx context.Context, jobBinary, dest string) (deploy.Outcome, error) {
	if err := deploy.GuardInstallPath(ctx, jobBinary, dest); err != nil {
		return deploy.Aborted, err
	}
	_, _ = fmt.Fprintf(
		os.Stdout,
		"install destination matches the launchd job binary: %s\n",
		filepath.Clean(dest),
	)
	return deploy.Healthy, nil
}

// newProber builds the board prober for a base URL.
func newProber(board string) *deploy.HTTPProber {
	base := strings.TrimSuffix(board, "/")
	return &deploy.HTTPProber{
		ReadinessURL: base + "/readiness",
		HealthURL:    base + "/healthz",
		BoardURL:     base + "/",
	}
}

// resolveBin returns the installed binary path: an explicit -bin wins, otherwise
// the path is read from the launchd plist's ProgramArguments[0] and followed
// through a shell shim to the Go binary the job actually executes, so a
// brew-cask install behind a sign-at-launch shim resolves the cask binary
// rather than the shim script (which carries no Go build identity).
func resolveBin(ctx context.Context, flagValue, plist string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	program, err := deploy.ProgramPath(ctx, plist)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve installed binary from %s failed", plist)
	}
	resolved, err := deploy.ResolveProgram(ctx, program)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve installed binary from %s failed", plist)
	}
	return resolved, nil
}
