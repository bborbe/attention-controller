// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"path"
	"regexp"
	"strings"
)

// scriptFileInterpreters are the interpreters whose file operand is a program no
// answer-side check has read. It mirrors `INTERPRETERS` in claude-supervisor's
// `scripts/gate-answer-check.py`; `approve-command-script-file_internal_test.go`
// fails when the two disagree on the fixture table.
var scriptFileInterpreters = []string{
	"sh", "bash", "zsh", "dash", "ksh", "fish", "python", "python3", "node",
	"deno", "bun", "perl", "ruby", "php", "tsx", "ts-node",
}

// scriptFileRunnerWords launch a program named in their arguments — the named
// program is unseen code. It mirrors `RUNNER_WORDS` in the same script.
//
// ⚠️ `make`, package-manager scripts and `go run` are deliberately absent, on
// both sides: they build or test the session's own worktree, which is what most
// briefs name, and treating them as script files would escalate nearly every
// build a worker runs.
var scriptFileRunnerWords = []string{
	"uv", "uvx", "npx", "pnpx", "bunx", "pipx", "poetry", "pdm", "hatch", "rye",
}

// scriptFileInlineEInterpreters take `-e <program>` rather than `-c`.
var scriptFileInlineEInterpreters = []string{"node", "deno", "bun", "perl", "ruby", "php"}

// scriptFileWrapperWords run the command after them and are skipped to reach the
// real command word. Mirrors `WRAPPER_WORDS` in the same script.
var scriptFileWrapperWords = []string{
	"env", "time", "nohup", "exec", "nice", "command", "builtin",
}

// scriptFileExtensions is the file-extension set that makes a bare path a
// program. Mirrors `SCRIPT_EXT` in the same script.
var scriptFileExtensions = regexp.MustCompile(`\.(sh|bash|zsh|py|js|mjs|cjs|ts|rb|pl|php)$`)

// scriptFilePythonVersion matches `python3` and its point releases, which the
// answer check normalises to `python3` before looking the interpreter up.
var scriptFilePythonVersion = regexp.MustCompile(`^python3(\.\d+)?$`)

// scriptFileEnvSplit matches `env -S` / `env --split-string`, which re-splits a
// string into argv and so hides the real command word from a static read.
var scriptFileEnvSplit = regexp.MustCompile(`(^|\s)env\s(.*\s)?(-S|--split-string)`)

// scriptFileAssignment matches a leading `NAME=value` environment assignment,
// which sits between a wrapper word and the command it runs.
var scriptFileAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// approveCommandRunsScriptFile reports whether the command an approve card
// carries runs a script file — a program whose body no check on the answer side
// has read.
//
// ⚠️ This is the store-side half of one rule the answer side already enforces.
// claude-supervisor's `gate-answer-check.py` refuses a script-file command in
// clause 3 ("Bash runs a script file — unseen code") for BOTH card mechanisms,
// so no manager may answer such a card. The store's classifier, meanwhile, rates
// a routine script like `bash …/upgrade-sun.sh` at the manager tier ("no
// operator-only form in any segment"), so `resolveTarget` fell through to the
// producer's structural owner — a tier forbidden to answer it. The card then sat
// until the escalation window expired: measured on card 15e69dd4…, ten minutes
// hidden from the operator, and the same on two more.
//
// ⚠️ The predicate is deliberately a SUPERSET of the answer check's, never a
// subset. Over-reserving a card sends it to the operator, which is the pre-fix
// behaviour for every command and costs nothing but the manager's convenience;
// under-reserving restores the wait. So every ambiguity — an unterminated quote,
// a command word holding whitespace, an inline program the store cannot judge —
// reads as a script file.
//
// A payload carrying no command returns false, exactly as
// `approveCommandIsOperatorOnly` does: `approveCommandManagerVerdict` then returns
// false too and the card stays with the operator, so the fail-open direction is
// unchanged.
func approveCommandRunsScriptFile(payload Payload) bool {
	command, _, ok := ParseApprovePayload(payload)
	if !ok {
		return false
	}
	return commandRunsScriptFile(command)
}

// commandRunsScriptFile reports whether any segment of a shell command runs code
// no check here has read.
func commandRunsScriptFile(command string) bool {
	segments, ok := splitShellSegments(command)
	if !ok {
		return true
	}
	for _, segment := range segments {
		// ⚠️ Read on the RAW segment: `env -S 'a b'` hides the command word inside a
		// string that is re-split at run time, so the flag must be seen before the
		// segment is tokenised.
		if scriptFileEnvSplit.MatchString(segment) {
			return true
		}
		words, ok := splitShellWords(segment)
		if !ok {
			return true
		}
		words = stripScriptFileWrappers(words)
		if len(words) == 0 {
			continue
		}
		if strings.ContainsAny(words[0], " \t") {
			return true
		}
		if argvRunsScriptFile(words) {
			return true
		}
	}
	return false
}

// stripScriptFileWrappers drops the leading wrapper words and environment
// assignments, so `env FOO=bar bash x.sh` is judged as `bash x.sh`.
func stripScriptFileWrappers(words []string) []string {
	for len(words) > 0 {
		if containsString(scriptFileWrapperWords, words[0]) {
			words = words[1:]
			continue
		}
		if scriptFileAssignment.MatchString(words[0]) {
			words = words[1:]
			continue
		}
		break
	}
	return words
}

// argvRunsScriptFile reports whether one tokenised command runs a script file.
// It mirrors `_argv_runs_script` in `gate-answer-check.py`.
func argvRunsScriptFile(argv []string) bool {
	word := argv[0]
	// `bash<x.sh`: an unspaced redirect feeds a file to the command word.
	if strings.Contains(word, "<") {
		return true
	}
	base := path.Base(word)
	if scriptFilePythonVersion.MatchString(base) {
		base = "python3"
	}
	switch {
	case base == "xargs":
		// Option values make the command's position unknowable, so ANY argument
		// naming an interpreter, a runner or a path script counts.
		for _, arg := range argv[1:] {
			if scriptFileNamesProgram(arg) {
				return true
			}
		}
		return false
	case base == "find":
		for _, arg := range argv[1:] {
			switch arg {
			case "-exec", "-execdir", "-ok", "-okdir":
				return true
			}
		}
		return false
	case containsString(scriptFileRunnerWords, base):
		return true
	case base == "git":
		return gitArgvRunsAlias(argv[1:])
	case containsString(scriptFileInterpreters, base):
		return interpreterArgvRunsScript(base, argv[1:])
	}
	return scriptFilePathRunsScript(word)
}

// interpreterArgvRunsScript reports whether an interpreter was handed a file, a
// module, stdin or an inline program.
func interpreterArgvRunsScript(base string, rest []string) bool {
	inline := "-c"
	if containsString(scriptFileInlineEInterpreters, base) {
		inline = "-e"
	}
	for _, arg := range rest {
		if arg == inline || (len(arg) > len(inline) && strings.HasPrefix(arg, inline)) {
			// An inline program is code no check here has read. The answer side can
			// judge a shell body against its allowlist; the store cannot, so it
			// escalates rather than risk running unreviewed code past a manager.
			return true
		}
	}
	if len(rest) == 0 {
		// A bare interpreter reads stdin, which is a program from somewhere else.
		return true
	}
	for _, arg := range rest {
		if arg == "-m" || arg == "-" || !strings.HasPrefix(arg, "-") {
			return true
		}
	}
	return false
}

// gitArgvRunsAlias reports whether `git -c <alias>` / `git -c <…=!…>` runs a
// shell body, which is unseen code.
func gitArgvRunsAlias(args []string) bool {
	for i, arg := range args {
		var value string
		switch {
		case arg == "-c" && i+1 < len(args):
			value = args[i+1]
		case strings.HasPrefix(arg, "-c") && len(arg) > len("-c"):
			value = arg[len("-c"):]
		default:
			continue
		}
		if strings.Contains(value, "!") || strings.HasPrefix(strings.ToLower(value), "alias.") {
			return true
		}
	}
	return false
}

// scriptFilePathRunsScript reports whether a command word is itself a path
// script: `./x`, `../x`, `~/x`, or a path carrying a script extension.
func scriptFilePathRunsScript(word string) bool {
	if strings.HasPrefix(word, "./") || strings.HasPrefix(word, "../") ||
		strings.HasPrefix(word, "~/") {
		return true
	}
	return strings.Contains(word, "/") && scriptFileExtensions.MatchString(word)
}

// scriptFileNamesProgram reports whether an argument of a launcher names a
// program. Used for `xargs`, whose command position cannot be known.
func scriptFileNamesProgram(arg string) bool {
	base := path.Base(arg)
	if scriptFilePythonVersion.MatchString(base) ||
		containsString(scriptFileInterpreters, base) ||
		containsString(scriptFileRunnerWords, base) {
		return true
	}
	return scriptFilePathRunsScript(arg) || scriptFileExtensions.MatchString(arg)
}

// splitShellSegments splits a command on the operators that start a new command:
// `&&`, `||`, `;`, `|` and newline. It is quote-aware, so a `|` or `;` inside a
// quoted argument does not split. The second return is false when the command
// cannot be read — an unterminated quote — which the caller treats as a script.
func splitShellSegments(command string) ([]string, bool) {
	var (
		segments []string
		current  strings.Builder
		quote    rune
		escaped  bool
	)
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if quote != 0 {
			if r == '\\' && quote == '"' {
				escaped = true
				current.WriteRune(r)
				continue
			}
			if r == quote {
				quote = 0
			}
			current.WriteRune(r)
			continue
		}
		switch r {
		case '\\':
			escaped = true
			current.WriteRune(r)
			continue
		case '\'', '"':
			quote = r
			current.WriteRune(r)
			continue
		case '\n', ';', '|':
			segments = append(segments, current.String())
			current.Reset()
			continue
		case '&':
			// `&&` and a bare `&` both start a new command; `2>&1` merely redirects,
			// and splitting it costs nothing because the command word precedes it.
			segments = append(segments, current.String())
			current.Reset()
			if i+1 < len(runes) && runes[i+1] == '&' {
				i++
			}
			continue
		}
		current.WriteRune(r)
	}
	if quote != 0 {
		return nil, false
	}
	segments = append(segments, current.String())
	return segments, true
}

// splitShellWords tokenises one segment, honouring single and double quotes and
// backslash escapes. The second return is false when the segment cannot be read.
func splitShellWords(segment string) ([]string, bool) {
	var (
		words   []string
		current strings.Builder
		quote   rune
		escaped bool
		started bool
	)
	flush := func() {
		if started {
			words = append(words, current.String())
			current.Reset()
			started = false
		}
	}
	for _, r := range segment {
		if escaped {
			current.WriteRune(r)
			escaped = false
			started = true
			continue
		}
		if quote != 0 {
			if r == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if r == quote {
				quote = 0
				continue
			}
			current.WriteRune(r)
			started = true
			continue
		}
		switch r {
		case '\\':
			escaped = true
			started = true
			continue
		case '\'', '"':
			quote = r
			started = true
			continue
		case ' ', '\t', '\r':
			flush()
			continue
		}
		current.WriteRune(r)
		started = true
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return words, true
}

// containsString reports whether a string is a member of a list.
func containsString(list []string, value string) bool {
	for _, entry := range list {
		if entry == value {
			return true
		}
	}
	return false
}
