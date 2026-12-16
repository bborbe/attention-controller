// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command gate-guard bounds the GATEWAY_SECRET gate-on window on the vault-api
// launchd job.
//
// The gate is a security toggle: while the key is set on the job's plist, every
// unauthenticated client of the vault-api gets 401. It has no expiry and no
// owner, so a window nobody reverts stays open — measured 2026-12-11, eight
// gate-on windows in one day, six of them unowned, the longest two running 34
// and 31 minutes.
//
// Four verbs:
//
//	tick    the guard. Records an unclaimed window, posts a card past the
//	        deadline, and removes the key past the ceiling. Run it on a timer.
//	status  print presence and the recorded window, without changing anything.
//	on      record the owner and deadline of a window an enabler just opened.
//	off     remove the key, reload the job, clear the window — the one verb
//	        the manual unset/bootout/bootstrap sequence collapses into.
//
// ⚠️ It never reads, prints or logs the secret's value. Presence is the only
// fact it needs; removal needs no value either.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/attention-controller/pkg/deploy"
	"github.com/bborbe/attention-controller/pkg/gateguard"
	"github.com/bborbe/attention-controller/pkg/version"
)

const (
	// defaultLabel is the guarded launchd job.
	defaultLabel = "com.github.bborbe.vault-api"
	// defaultBoard is the local board's push route.
	defaultBoard = "http://localhost:18080/api/1.0/attention"
	// exitOK is a completed run.
	exitOK = 0
	// exitFailed is a run that could not complete.
	exitFailed = 1
	// exitRefused is a flag or usage error.
	exitRefused = 2
)

// config is one invocation.
type config struct {
	verb    string
	plist   string
	label   string
	state   string
	board   string
	owner   string
	ttl     time.Duration
	ceiling time.Duration
}

func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	cfg, code := parse(os.Args[1:])
	if code != exitOK {
		os.Exit(code)
	}
	os.Exit(run(context.Background(), cfg, os.Stdout, os.Stderr))
}

// parse reads the verb and its flags. It returns a non-zero code on a usage
// error and prints the usage to stderr.
func parse(args []string) (config, int) {
	cfg := config{
		verb:  "tick",
		label: defaultLabel,
		plist: filepath.Join(homeDir(), "Library/LaunchAgents", defaultLabel+".plist"),
		state: filepath.Join(homeDir(), ".local/state/gate-guard", "vault-api.json"),
		board: defaultBoard,
	}
	if len(args) > 0 {
		cfg.verb = args[0]
		args = args[1:]
	}
	flags := flag.NewFlagSet("gate-guard "+cfg.verb, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(),
			"Bound the GATEWAY_SECRET gate-on window.\n\nVerbs: tick, status, on, off\n\nFlags:\n")
		flags.PrintDefaults()
	}
	flags.StringVar(&cfg.plist, "plist", cfg.plist, "guarded plist path")
	flags.StringVar(&cfg.label, "label", cfg.label, "launchd job label")
	flags.StringVar(&cfg.state, "state", cfg.state, "window state file")
	flags.StringVar(&cfg.board, "board", cfg.board, "board push route")
	flags.StringVar(&cfg.owner, "owner", "", "session id recording the window (on)")
	flags.DurationVar(&cfg.ttl, "ttl", gateguard.DefaultTTL, "deadline after the window opens")
	flags.DurationVar(
		&cfg.ceiling,
		"ceiling",
		gateguard.DefaultCeiling,
		"hard limit before removal",
	)
	if err := flags.Parse(args); err != nil {
		return cfg, exitRefused
	}
	switch cfg.verb {
	case "tick", "status", "off":
	case "on":
		if cfg.owner == "" {
			fmt.Fprintln(os.Stderr, "on: --owner is required")
			return cfg, exitRefused
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown verb %q — want tick, status, on or off\n", cfg.verb)
		return cfg, exitRefused
	}
	return cfg, exitOK
}

// run builds the guard and dispatches the verb. It is the testable body.
func run(ctx context.Context, cfg config, stdout, stderr io.Writer) int {
	guard := &gateguard.Guard{
		Plist:   cfg.plist,
		Label:   cfg.label,
		UID:     os.Getuid(),
		TTL:     cfg.ttl,
		Ceiling: cfg.ceiling,
		Store:   &gateguard.FileStore{Path: cfg.state},
		Cards:   &deploy.HTTPCardPoster{URL: cfg.board},
		Logf: func(format string, args ...any) {
			fmt.Fprintf(stderr, "gate-guard: "+format+"\n", args...)
		},
	}
	if cfg.verb == "status" {
		return status(ctx, guard, stdout, stderr)
	}
	var outcome gateguard.Outcome
	var err error
	switch cfg.verb {
	case "tick":
		outcome, err = guard.Tick(ctx)
	case "on":
		outcome, err = guard.Record(ctx, cfg.owner)
	case "off":
		outcome, err = guard.Remove(ctx)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gate-guard: %v\n", err)
		return exitFailed
	}
	printOutcome(outcome, stdout)
	return exitOK
}

// status prints presence and the window, changing nothing.
func status(ctx context.Context, guard *gateguard.Guard, stdout, stderr io.Writer) int {
	present, err := gateguard.KeyPresent(ctx, guard.Runner(), guard.Plist)
	if err != nil {
		fmt.Fprintf(stderr, "gate-guard: %v\n", err)
		return exitFailed
	}
	window, err := guard.Store.Load(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "gate-guard: %v\n", err)
		return exitFailed
	}
	line := map[string]any{"present": present}
	if window != nil {
		line["window"] = window
	}
	data, err := json.Marshal(line)
	if err != nil {
		fmt.Fprintf(stderr, "gate-guard: %v\n", err)
		return exitFailed
	}
	fmt.Fprintln(stdout, string(data))
	return exitOK
}

// printOutcome prints one operator-readable line.
func printOutcome(outcome gateguard.Outcome, stdout io.Writer) {
	switch outcome.Kind {
	case gateguard.OutcomeOff:
		fmt.Fprintln(stdout, "gate off")
	case gateguard.OutcomeWithin:
		fmt.Fprintf(stdout, "gate on, within window (owner %s, age %s)\n",
			outcome.Window.Owner, outcome.Age.Round(time.Second))
	case gateguard.OutcomeOverdue:
		fmt.Fprintf(stdout, "gate overdue — card posted (owner %s, age %s)\n",
			outcome.Window.Owner, outcome.Age.Round(time.Second))
	case gateguard.OutcomeHealed:
		fmt.Fprintf(stdout, "gate removed — job reloaded (backup %s)\n", outcome.Backup)
	}
}

// homeDir returns the user's home, or "." when it cannot be read.
func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}
