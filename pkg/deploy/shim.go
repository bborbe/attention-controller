// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package deploy

import (
	"context"
	"debug/buildinfo"
	"os"
	"regexp"
	"strings"

	"github.com/bborbe/errors"
)

// shimAssignmentPattern matches a simple shell variable assignment at the start
// of a trimmed line. The sign-at-launch shims name their source binary and
// signed copy this way (BIN=/opt/homebrew/bin/<tool>, SIGNED="$BIN.signed").
var shimAssignmentPattern = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

// shimExecPattern matches an exec line and captures its argument string.
var shimExecPattern = regexp.MustCompile(`^exec\s+(.+)$`)

// shimVarPattern matches a shell variable reference ($NAME or ${NAME}).
var shimVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// ResolveProgram returns the Go binary the launchd job actually executes for
// the program path read from its plist.
//
// ⚠️ A plist's ProgramArguments[0] may name a shell shim rather than a Go
// binary: the sign-at-launch pattern points the job at ~/.local/bin/<tool>.sh,
// which copies the Homebrew cask binary to /opt/homebrew/bin/<tool>.signed,
// signs the copy and execs it, falling back to the plain cask binary. The shim
// carries no Go build identity, so reading the shim as the installed binary
// fails and a deploy gate that stops there aborts every time. This follows the
// shim to its SOURCE binary — the fallback exec target the shim copies and
// signs at launch, not the .signed copy that is stale until the next launch —
// so the gate reads the build that will serve after the restart.
func ResolveProgram(ctx context.Context, program string) (string, error) {
	if _, err := buildinfo.ReadFile(program); err == nil {
		return program, nil
	}
	//nolint:gosec // G304: the program path is the deploy's own plist value, not user input
	data, err := os.ReadFile(program)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "read program %s failed", program)
	}
	targets, err := shimExecTargets(ctx, data)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve program %s failed", program)
	}
	// Reverse order: the sign-at-launch shim execs the .signed copy first and
	// falls back to its source binary last. The source is the build the next
	// launch will sign and serve, while the .signed copy may still be the
	// previous build until the shim runs.
	for i := len(targets) - 1; i >= 0; i-- {
		if _, err := buildinfo.ReadFile(targets[i]); err == nil {
			return targets[i], nil
		}
	}
	return "", errors.Errorf(
		ctx,
		"program %s is not a Go binary and none of its exec targets (%s) is one",
		program,
		strings.Join(targets, ", "),
	)
}

// shimExecTargets reads a shell shim's exec targets in order, expanding the
// simple variable assignments the sign-at-launch pattern uses.
func shimExecTargets(ctx context.Context, script []byte) ([]string, error) {
	vars := map[string]string{}
	var targets []string
	for _, raw := range strings.Split(string(script), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if match := shimAssignmentPattern.FindStringSubmatch(line); match != nil {
			vars[match[1]] = expandShimValue(strings.TrimSpace(match[2]), vars)
			continue
		}
		if match := shimExecPattern.FindStringSubmatch(line); match != nil {
			word := firstShimWord(match[1])
			if word == "" {
				continue
			}
			targets = append(targets, expandShimValue(word, vars))
		}
	}
	if len(targets) == 0 {
		return nil, errors.Errorf(ctx, "shim script names no exec target")
	}
	return targets, nil
}

// firstShimWord returns the first shell word of a command string with its
// surrounding quotes removed.
func firstShimWord(command string) string {
	command = strings.TrimLeft(command, " \t")
	if command == "" {
		return ""
	}
	if quote := command[0]; quote == '"' || quote == '\'' {
		if end := strings.IndexByte(command[1:], quote); end >= 0 {
			return command[1 : 1+end]
		}
		return command[1:]
	}
	if end := strings.IndexAny(command, " \t"); end >= 0 {
		return command[:end]
	}
	return command
}

// expandShimValue strips surrounding quotes and expands $NAME / ${NAME}
// references from the variables assigned earlier in the script. An unknown
// variable is left untouched rather than emptied, so a target is never
// silently truncated into a different path.
func expandShimValue(value string, vars map[string]string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 {
		if (value[0] == '"' && value[len(value)-1] == '"') ||
			(value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
	}
	return shimVarPattern.ReplaceAllStringFunc(value, func(match string) string {
		parts := shimVarPattern.FindStringSubmatch(match)
		name := parts[1]
		if name == "" {
			name = parts[2]
		}
		if resolved, ok := vars[name]; ok {
			return resolved
		}
		return match
	})
}
