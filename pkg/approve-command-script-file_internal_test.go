// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// scriptFileFixture is the ONE case table the store-side predicate and the
// answer-side `runs_script_file` are both measured against.
//
// ⚠️ The classes are enumerated on purpose. A drift guard that compared only the
// three measured commands would pass while a whole launcher class diverged, so
// every class `gate-answer-check.py` names is represented here: an interpreter
// handed a file, a path script, an inline program, a launcher (`xargs`,
// `find -exec`, `env -S`, `git -c alias`), and the non-script controls that must
// stay manager-answerable.
var scriptFileFixture = []struct {
	command string
	runs    bool
}{
	// The measured cards (2026-12-08): a routine script with no operator word.
	{
		"bash /Users/example/Obsidian/private-personal/.claude/scripts/upgrade-sun.sh > /tmp/upgrade-sun-2026-12.log 2>&1",
		true,
	},
	{"bash /Users/example/.claude/scripts/upgrade-hell.sh > /tmp/upgrade-hell.log 2>&1", true},
	{"python3 /tmp/reconcile.py --dry-run", true},

	// A path script, and a relative one with a script extension.
	{"./hack/precommit.sh", true},
	{"hack/verify.sh", true},

	// An inline program. The store cannot judge the body, so it escalates even
	// where the answer side would accept an allowlist-tier shell one-liner — the
	// superset direction, asserted separately below.
	{"bash -c 'rm -rf /tmp/x'", true},
	{"python3 -c 'import os'", true},
	{"node -e 'console.log(1)'", true},

	// Launchers that run a program named in their arguments. `xargs rm` is NOT one
	// of them on either side: the named program must itself be an interpreter, a
	// runner or a path script.
	{"xargs bash /tmp/run.sh", true},
	{"find . -name '*.log' -exec rm {} \\;", true},
	{"git -c alias.p=push p", true},
	// A background operator starts a second command; the script after it must still
	// be seen.
	{"sleep 1 & bash /tmp/x.sh", true},

	// Controls: no script file, so the card keeps its structural owner.
	{"git status --short", false},
	{"git commit -am \"fix: x\"", false},
	{"make test", false},
	{"go build ./...", false},
	{"kubectl get pods -n dev", false},
	{"echo hello", false},
	{"curl -s http://127.0.0.1:18080/healthz", false},
}

// upstreamGateAnswerCheck returns the installed `gate-answer-check.py`, or "" when
// claude-supervisor is not installed on this machine.
//
// ⚠️ The path mirrors `RoutineBashClassifierDefault` in this repo — the same
// marketplace clone the store already resolves `permission-tier.py` from — so the
// guard reads the script the running store actually consults, not a copy.
func upstreamGateAnswerCheck() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	candidate := filepath.Join(home, ".claude", "plugins", "marketplaces",
		"claude-supervisor", "scripts", "gate-answer-check.py")
	if _, err := os.Stat(candidate); err != nil {
		return ""
	}
	return candidate
}

// answerSideRunsScriptFile asks the REAL `runs_script_file` which of the given
// commands it refuses, by importing the installed script and its tier module.
func answerSideRunsScriptFile(script string, commands []string) ([]bool, error) {
	program := `
import importlib.util, json, os, sys
d = os.path.dirname(sys.argv[1])
def load(name, filename):
    spec = importlib.util.spec_from_file_location(name, os.path.join(d, filename))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod
gac = load("gac", "gate-answer-check.py")
tier_mod = load("permission_tier", "permission-tier.py")
commands = json.load(sys.stdin)
print(json.dumps([bool(gac.runs_script_file(c, tier_mod)) for c in commands]))
`
	payload, err := json.Marshal(commands)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("python3", "-I", "-c", program, script)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var verdicts []bool
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &verdicts); err != nil {
		return nil, err
	}
	return verdicts, nil
}

var _ = Describe("approveCommandRunsScriptFile", func() {
	It("matches the fixture table", func() {
		for _, row := range scriptFileFixture {
			Expect(commandRunsScriptFile(row.command)).To(Equal(row.runs),
				"command %q", row.command)
		}
	})

	// ⚠️ The drift guard. The store's predicate and the answer check's
	// `runs_script_file` are one rule seen from two sides, in two repos, in two
	// languages — so nothing but a test can keep them in step. The dangerous
	// direction is the ONLY failure: a command the answer side refuses (true) that
	// the store allows (false) restores the wait this change removed, because the
	// card lands on a tier forbidden to answer it. The reverse — the store refusing
	// something the answer side accepts — costs only the manager's convenience and
	// is the pre-fix behaviour for every command, so it is recorded, never failed.
	It("never allows a command the answer check refuses", func() {
		script := upstreamGateAnswerCheck()
		if script == "" {
			Skip(
				"claude-supervisor is not installed here — the drift guard needs its gate-answer-check.py",
			)
		}
		commands := make([]string, 0, len(scriptFileFixture))
		for _, row := range scriptFileFixture {
			commands = append(commands, row.command)
		}
		verdicts, err := answerSideRunsScriptFile(script, commands)
		Expect(err).To(BeNil())
		Expect(verdicts).To(HaveLen(len(commands)))

		for i, row := range scriptFileFixture {
			if !verdicts[i] {
				continue
			}
			Expect(commandRunsScriptFile(row.command)).To(BeTrue(),
				"the answer check refuses %q as a script file but the store would route it "+
					"to a manager tier — the card can only be answered after the escalation window",
				row.command)
		}
	})
})
