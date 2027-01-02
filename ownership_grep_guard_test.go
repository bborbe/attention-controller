// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// This file is the CI guard for the three ownership-grep patterns:
// PW (`wezterm cli`), PS (state-root writes) and PF (frontmatter parsing).
// It fails the build when a non-exempt file matches a pattern, so a new
// non-owner match cannot reopen the zero.
//
// The guard lives in a *_test.go file on purpose: the canonical EX exclusion
// set excludes *_test.go, so the guard's own pattern literals are never hits.
// Keep every pattern literal in this file.

const (
	ogPatternPW = `wezterm cli`
	ogPatternPS = `~/\.claude/state|\.claude/state|"\.claude", *"state"`
	ogPatternPF = `[Ff]rontmatter[A-Z][A-Za-z]*|SplitFrontmatter|ParseFrontmatter|readFrontmatter|yaml\.Unmarshal|yaml\.NewDecoder|yaml\.safe_load`
)

// ogPathspecs is the canonical extension set and EX exclusion set.
var ogPathspecs = []string{
	"*.go", "*.py", "*.sh", "*.ts", "*.tsx",
	":(exclude,glob)**/vendor/**",
	":(exclude,glob)**/node_modules/**",
	":(exclude,glob)**/.venv/**",
	":(exclude,glob)**/testdata/**",
	":(exclude,glob)**/e2e/**",
	":(exclude,glob)**/test/**",
	":(exclude,glob)**/tests/**",
	":(exclude,glob)**/*_test.go",
	":(exclude,glob)**/*_test.py",
	":(exclude,glob)**/test_*.py",
	":(exclude,glob)**/*.test.ts",
	":(exclude,glob)**/*.spec.ts",
}

// ogExemption is a permanent, path-keyed exemption.
type ogExemption struct {
	path string
}

// ogGuard is one pattern guard.
type ogGuard struct {
	pattern    string
	writeProbe bool
	// ownedFolders are the shared-state folders this repo owns; a write to
	// one of them is allowed by the PS write-primitive probe.
	ownedFolders []string
	exemptions   []ogExemption
}

var ogGuards = []ogGuard{
	{pattern: ogPatternPW},
	{
		pattern:      ogPatternPS,
		writeProbe:   true,
		ownedFolders: []string{"attention", "command-approval"},
	},
	{
		pattern: ogPatternPF,
	},
}

type ogHit struct {
	path string
	line int
	text string
}

type ogViolation struct {
	guard  string
	path   string
	line   int
	text   string
	folder string
}

func ogGuardName(pattern string) string {
	switch pattern {
	case ogPatternPW:
		return "PW"
	case ogPatternPS:
		return "PS"
	default:
		return "PF"
	}
}

func ogAllowed(guard ogGuard, path string) bool {
	for _, exemption := range guard.exemptions {
		if exemption.path == path {
			return true
		}
	}
	return false
}

func ogOwned(guard ogGuard, folder string) bool {
	for _, owned := range guard.ownedFolders {
		if owned == folder {
			return true
		}
	}
	return false
}

func ogScanRepo(root string, guard ogGuard) ([]ogViolation, error) {
	hits, err := ogGrep(root, guard.pattern)
	if err != nil {
		return nil, err
	}
	if guard.writeProbe {
		return ogWriteViolations(root, guard, hits)
	}
	violations := make([]ogViolation, 0)
	for _, hit := range hits {
		if ogAllowed(guard, hit.path) {
			continue
		}
		violations = append(violations, ogViolation{
			guard: ogGuardName(guard.pattern),
			path:  hit.path,
			line:  hit.line,
			text:  hit.text,
		})
	}
	return violations, nil
}

func ogGrep(root, pattern string) ([]ogHit, error) {
	args := make([]string, 0, 6+len(ogPathspecs))
	args = append(args, "-C", root, "grep", "-nE", pattern, "--")
	args = append(args, ogPathspecs...)
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("git grep %q: %w", pattern, err)
	}
	return ogParseHits(string(out)), nil
}

func ogParseHits(output string) []ogHit {
	var hits []ogHit
	for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		number, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		hits = append(hits, ogHit{path: parts[0], line: number, text: parts[2]})
	}
	return hits
}

func ogWriteViolations(root string, guard ogGuard, hits []ogHit) ([]ogViolation, error) {
	byPath := map[string][]ogHit{}
	var order []string
	for _, hit := range hits {
		if _, ok := byPath[hit.path]; !ok {
			order = append(order, hit.path)
		}
		byPath[hit.path] = append(byPath[hit.path], hit)
	}
	violations := make([]ogViolation, 0)
	for _, path := range order {
		if ogAllowed(guard, path) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		folders := ogStateWriteFolders(
			filepath.Join(root, filepath.Dir(path)), path, string(content),
		)
		for _, folder := range folders {
			if ogOwned(guard, folder) {
				continue
			}
			hit := byPath[path][0]
			violations = append(violations, ogViolation{
				guard:  "PS",
				path:   path,
				line:   hit.line,
				text:   hit.text,
				folder: folder,
			})
		}
	}
	return violations, nil
}

var (
	ogFolderInPath = regexp.MustCompile(`\.claude/state/([A-Za-z0-9_-]+)`)
	ogFolderInJoin = regexp.MustCompile(`"\.claude"\s*,\s*"state"\s*,\s*"([A-Za-z0-9_-]+)"`)
	ogStateRef     = regexp.MustCompile(ogPatternPS)
	ogGoWriteCall  = regexp.MustCompile(`\bos\.(MkdirAll|CreateTemp|Rename|WriteFile|Create)\(`)
	ogGoOpenFile   = regexp.MustCompile(`\bos\.OpenFile\(`)
	ogPyOpenCall   = regexp.MustCompile(`\bopen\(`)
	ogPyWriteMode  = regexp.MustCompile(`['"](?:w|a|wb|ab|x|xb)['"]`)
	ogTsWriteCall  = regexp.MustCompile(`\b(?:writeFileSync|writeFile|appendFileSync|appendFile)\(`)
	ogShWriteCall  = regexp.MustCompile(`(?:^|[^>&0-9-])>>?\s*([^\s;|&)]+)`)
	ogDotWrite     = regexp.MustCompile(`\.(?:WriteString|Write|write_text|write)\(`)
	ogIdentifier   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

var ogKeywords = map[string]bool{
	"os": true, "fmt": true, "err": true, "nil": true, "true": true, "false": true,
	"func": true, "return": true, "var": true, "if": true, "else": true,
	"string": true, "int": true, "byte": true, "filepath": true, "strings": true,
	"strconv": true, "json": true, "context": true, "append": true, "make": true,
	"len": true, "open": true, "with": true, "as": true, "home": true,
	"defer": true, "range": true, "for": true, "new": true, "error": true,
	"bool": true, "uint": true, "uint32": true, "int64": true, "float64": true,
	"io": true, "bytes": true, "time": true, "regexp": true, "glog": true,
	"errors": true, "join": true, "args": true,
}

// ogStateWriteFolders classifies the write primitives in one file the PS grep
// named and resolves each to the shared-state folder it writes. A write
// whose target does not resolve to a state folder is not a write hit.
func ogStateWriteFolders(dir, path, content string) []string {
	ext := strings.ToLower(filepath.Ext(path))
	var folders []string
	seen := map[string]bool{}
	for _, expr := range ogWriteExprs(ext, content) {
		folder, ok := ogResolveFolder(expr, content, dir, 0, map[string]bool{})
		if !ok || seen[folder] {
			continue
		}
		seen[folder] = true
		folders = append(folders, folder)
	}
	return folders
}

// ogWriteExprs returns the path expressions of every write primitive in the
// file content, by extension. Calls are scanned over the whole content so a
// multi-line call is classified like a single-line one.
func ogWriteExprs(ext, content string) []string {
	var exprs []string
	switch ext {
	case ".go":
		exprs = ogGoWriteExprs(content)
	case ".py":
		exprs = ogPyWriteExprs(content)
	case ".ts", ".tsx":
		exprs = ogTsWriteExprs(content)
	case ".sh":
		exprs = ogShWriteExprs(content)
	}
	return append(exprs, ogDotWriteExprs(content)...)
}

func ogGoWriteExprs(content string) []string {
	var exprs []string
	for _, loc := range ogGoWriteCall.FindAllStringSubmatchIndex(content, -1) {
		name := content[loc[2]:loc[3]]
		exprs = append(exprs, ogPathArgs(name, ogCallArgs(content, loc[1]))...)
	}
	for _, loc := range ogGoOpenFile.FindAllStringIndex(content, -1) {
		args, call := ogCall(content, loc[1])
		if strings.Contains(call, "O_WRONLY") || strings.Contains(call, "O_CREATE") {
			exprs = append(exprs, ogPathArgs("OpenFile", args)...)
		}
	}
	return exprs
}

func ogPyWriteExprs(content string) []string {
	var exprs []string
	for _, loc := range ogPyOpenCall.FindAllStringIndex(content, -1) {
		args, _ := ogCall(content, loc[1])
		if len(args) > 1 && ogPyWriteMode.MatchString(args[1]) {
			exprs = append(exprs, args[0])
		}
	}
	return exprs
}

func ogTsWriteExprs(content string) []string {
	locs := ogTsWriteCall.FindAllStringIndex(content, -1)
	exprs := make([]string, 0, len(locs))
	for _, loc := range locs {
		exprs = append(exprs, ogPathArgs("writeFile", ogCallArgs(content, loc[1]))...)
	}
	return exprs
}

func ogShWriteExprs(content string) []string {
	var exprs []string
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, match := range ogShWriteCall.FindAllStringSubmatch(line, -1) {
			exprs = append(exprs, match[1])
		}
	}
	return exprs
}

func ogDotWriteExprs(content string) []string {
	var exprs []string
	for _, line := range strings.Split(content, "\n") {
		for _, loc := range ogDotWrite.FindAllStringIndex(line, -1) {
			if receiver, ok := ogReceiver(line, loc[0]); ok {
				exprs = append(exprs, receiver)
			}
		}
	}
	return exprs
}

// ogPathArgs returns the path-bearing arguments of a write call: both
// arguments of Rename, and only the path argument of every other primitive —
// never the content argument.
func ogPathArgs(name string, args []string) []string {
	if len(args) == 0 {
		return nil
	}
	if name == "Rename" {
		return args
	}
	return args[:1]
}

func ogCallArgs(content string, open int) []string {
	args, _ := ogCall(content, open)
	return args
}

// ogCall returns the top-level arguments of the call whose opening parenthesis
// is at open, and the call's own text.
func ogCall(content string, open int) ([]string, string) {
	end := ogCallEnd(content, open)
	if end < 0 {
		return nil, ""
	}
	return ogSplitArgs(content[open:end]), content[open-1 : end+1]
}

// ogCallEnd returns the index of the closing parenthesis matching the opening
// parenthesis at open, or -1.
func ogCallEnd(content string, open int) int {
	depth := 0
	inString := false
	var quote byte
	for i := open; i < len(content); i++ {
		c := content[i]
		if inString {
			if c == '\\' && quote != '`' {
				i++
				continue
			}
			if c == quote {
				inString = false
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			inString = true
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

// ogSplitArgs splits the top-level comma-separated arguments of a call body.
func ogSplitArgs(body string) []string {
	var args []string
	depth := 0
	inString := false
	var quote byte
	start := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inString {
			if c == '\\' && quote != '`' {
				i++
				continue
			}
			if c == quote {
				inString = false
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			inString = true
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(body[start:i]))
				start = i + 1
			}
		}
	}
	if arg := strings.TrimSpace(body[start:]); arg != "" {
		args = append(args, arg)
	}
	return args
}

func ogReceiver(line string, dot int) (string, bool) {
	if dot <= 0 {
		return "", false
	}
	end := dot
	start := dot
	for start > 0 {
		c := line[start-1]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '.' {
			start--
			continue
		}
		break
	}
	expr := strings.TrimSuffix(line[start:end], ".")
	if expr == "" || strings.HasSuffix(expr, ".") || strings.Contains(expr, "(") {
		return "", false
	}
	return expr, true
}

func ogResolveFolder(expr, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if depth > 6 {
		return "", false
	}
	if folder, ok := ogFolderFromText(expr); ok {
		return folder, true
	}
	for _, token := range ogIdentifier.FindAllString(expr, -1) {
		if ogKeywords[token] || seen[token] {
			continue
		}
		seen[token] = true
		if folder, ok := ogResolveToken(token, content, dir, depth, seen); ok {
			return folder, true
		}
	}
	return "", false
}

func ogFolderFromText(text string) (string, bool) {
	if match := ogFolderInPath.FindStringSubmatch(text); len(match) == 2 {
		return match[1], true
	}
	if match := ogFolderInJoin.FindStringSubmatch(text); len(match) == 2 {
		return match[1], true
	}
	if ogStateRef.MatchString(text) {
		return "", true
	}
	return "", false
}

func ogResolveToken(token, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if folder, ok := ogResolveAssignment(token, content, dir, depth, seen); ok {
		return folder, true
	}
	return ogResolveFunction(token, content, dir, depth, seen)
}

// The resolution below is pure: the same token, file text and directory
// always resolve the same way. The caches keep the guard linear in the
// number of tokens instead of recompiling a regex and re-reading every .go
// file in the directory on every lookup (the guard took ~300 s in CI before
// them).
var (
	ogAssignmentReCache sync.Map // token -> [2]*regexp.Regexp
	ogFuncBodiesCache   sync.Map // content -> map[string]string
	ogDirTextsCache     sync.Map // dir -> []ogFileText
	ogAssignRhsCache    sync.Map // content -> *ogAssignRhs
)

type ogAssignRhs struct {
	mu  sync.Mutex
	rhs map[string][]string
}

type ogFileText struct {
	text string
}

var ogFuncDeclRe = regexp.MustCompile(
	`(?m)^func\s+(?:\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\(`,
)

func ogAssignmentRes(token string) [2]*regexp.Regexp {
	if cached, ok := ogAssignmentReCache.Load(token); ok {
		if res, ok := cached.([2]*regexp.Regexp); ok {
			return res
		}
	}
	quoted := regexp.QuoteMeta(token)
	res := [2]*regexp.Regexp{
		regexp.MustCompile(`(?m)^[ \t]*(?:var\s+|const\s+)?` + quoted + `\s*(?::=|=)\s*(.+)$`),
		regexp.MustCompile(`(?m)^[ \t]*` + quoted + `:\s*(.+?),?$`),
	}
	ogAssignmentReCache.Store(token, res)
	return res
}

func ogDirTexts(dir string) []ogFileText {
	if cached, ok := ogDirTextsCache.Load(dir); ok {
		if texts, ok := cached.([]ogFileText); ok {
			return texts
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		ogDirTextsCache.Store(dir, []ogFileText(nil))
		return nil
	}
	texts := make([]ogFileText, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		texts = append(texts, ogFileText{text: string(raw)})
	}
	ogDirTextsCache.Store(dir, texts)
	return texts
}

func ogAssignmentRhs(token, content string) []string {
	cached, _ := ogAssignRhsCache.LoadOrStore(content, &ogAssignRhs{rhs: map[string][]string{}})
	cache, ok := cached.(*ogAssignRhs)
	if !ok {
		return nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if rhs, ok := cache.rhs[token]; ok {
		return rhs
	}
	var all []string
	for _, re := range ogAssignmentRes(token) {
		for _, match := range re.FindAllStringSubmatch(content, -1) {
			all = append(all, strings.TrimSpace(match[1]))
		}
	}
	cache.rhs[token] = all
	return all
}

func ogResolveAssignment(
	token, content, dir string,
	depth int,
	seen map[string]bool,
) (string, bool) {
	for _, rhs := range ogAssignmentRhs(token, content) {
		if folder, ok := ogResolveFolder(rhs, content, dir, depth+1, seen); ok {
			return folder, true
		}
	}
	return "", false
}

func ogResolveFunction(token, content, dir string, depth int, seen map[string]bool) (string, bool) {
	if body, ok := ogFuncBody(content, token); ok {
		if folder, ok := ogResolveFolder(body, content, dir, depth+1, seen); ok {
			return folder, true
		}
	}
	for _, entry := range ogDirTexts(dir) {
		text := entry.text
		if body, ok := ogFuncBody(text, token); ok {
			if folder, ok := ogResolveFolder(body, text, dir, depth+1, seen); ok {
				return folder, true
			}
		}
	}
	return "", false
}

func ogFuncBodies(content string) map[string]string {
	if cached, ok := ogFuncBodiesCache.Load(content); ok {
		if bodies, ok := cached.(map[string]string); ok {
			return bodies
		}
	}
	bodies := map[string]string{}
	for _, loc := range ogFuncDeclRe.FindAllStringSubmatchIndex(content, -1) {
		name := content[loc[2]:loc[3]]
		if _, seen := bodies[name]; seen {
			continue
		}
		offset := strings.Index(content[loc[1]-1:], "{")
		if offset < 0 {
			continue
		}
		open := loc[1] - 1 + offset
		end := ogBraceEnd(content, open)
		if end < 0 {
			continue
		}
		bodies[name] = content[loc[0] : end+1]
	}
	ogFuncBodiesCache.Store(content, bodies)
	return bodies
}

func ogFuncBody(content, name string) (string, bool) {
	body, ok := ogFuncBodies(content)[name]
	return body, ok
}

// ogBraceEnd returns the index of the closing brace matching the opening brace
// at open, ignoring strings and line comments, or -1.
func ogBraceEnd(content string, open int) int {
	depth := 0
	for i := open; i < len(content); i++ {
		switch c := content[i]; c {
		case '"', '\'', '`':
			i = ogSkipString(content, i, c)
		case '/':
			if i+1 < len(content) && content[i+1] == '/' {
				i = ogLineEnd(content, i)
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// ogSkipString returns the index of the closing quote of the string literal
// opened at start.
func ogSkipString(content string, start int, quote byte) int {
	for i := start + 1; i < len(content); i++ {
		if content[i] == '\\' && quote != '`' {
			i++
			continue
		}
		if content[i] == quote {
			return i
		}
	}
	return len(content)
}

// ogLineEnd returns the index of the newline ending the line at start.
func ogLineEnd(content string, start int) int {
	if idx := strings.IndexByte(content[start:], '\n'); idx >= 0 {
		return start + idx
	}
	return len(content)
}

func ogFormatViolations(violations []ogViolation) string {
	lines := make([]string, 0, len(violations))
	for _, violation := range violations {
		lines = append(lines, fmt.Sprintf("%s %s:%d: %s%s",
			violation.guard, violation.path, violation.line,
			strings.TrimSpace(violation.text), ogFolderNote(violation.folder)))
	}
	return strings.Join(lines, "\n")
}

func ogFolderNote(folder string) string {
	if folder == "" {
		return ""
	}
	return " (writes state/" + folder + ")"
}

func ogRepoRoot() string {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return strings.TrimSpace(string(out))
}

func ogNewGitFixture() string {
	root := ginkgo.GinkgoT().TempDir()
	out, err := exec.Command("git", "init", "-q", root).CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
	return root
}

func ogWrite(root, rel, content string) {
	path := filepath.Join(root, rel)
	gomega.Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(gomega.Succeed())
	gomega.Expect(os.WriteFile(path, []byte(content), 0o644)).To(gomega.Succeed())
}

func ogTrackAll(root string) {
	out, err := exec.Command("git", "-C", root, "add", "-A").CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(out))
}

var _ = ginkgo.Describe("ownership grep guard", func() {
	ginkgo.It("passes on the clean tree", func() {
		for _, guard := range ogGuards {
			violations, err := ogScanRepo(ogRepoRoot(), guard)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
		}
	})

	ginkgo.DescribeTable(
		"fails on a planted match",
		func(guardIndex int, rel, content string) {
			root := ogNewGitFixture()
			ogWrite(root, rel, content)
			ogTrackAll(root)
			violations, err := ogScanRepo(root, ogGuards[guardIndex])
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(violations).NotTo(gomega.BeEmpty())
			gomega.Expect(violations[0].path).To(gomega.Equal(rel))
		},
		ginkgo.Entry("PW matches wezterm cli", 0, "pkg/planted.go",
			"package pkg\n\nvar x = \"wezterm cli\"\n"),
		ginkgo.Entry("PS matches a write to a non-owned state folder", 1, "pkg/planted.go",
			"package pkg\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\n\n"+
				"func plant(home string) error {\n"+
				"\treturn os.WriteFile(filepath.Join(home, \".claude\", \"state\", "+
				"\"worker-manager\", \"x.json\"), []byte(\"{}\"), 0o600)\n}\n"),
		ginkgo.Entry(
			"PS matches a Python write to a non-owned state folder",
			1,
			"pkg/planted.py",
			"import os\n\nwith open(os.path.expanduser(\"~/.claude/state/worker-manager/x.json\"), "+
				"\"w\") as f:\n    f.write(\"{}\")\n",
		),
		ginkgo.Entry(
			"PS matches a TypeScript write to a non-owned state folder",
			1,
			"web/planted.ts",
			"import { writeFileSync } from \"fs\";\n"+
				"writeFileSync(\"/home/u/.claude/state/worker-manager/x.json\", \"{}\");\n",
		),
		ginkgo.Entry(
			"PS matches a shell redirect to a non-owned state folder",
			1,
			"scripts/planted.sh",
			"#!/bin/sh\necho hi > ~/.claude/state/worker-manager/x.json\n",
		),
		ginkgo.Entry("PF matches frontmatter parsing", 2, "pkg/planted.go",
			"package pkg\n\nfunc ParseFrontmatter(s string) {}\n"),
	)

	ginkgo.It("passes a PS read-only reference to a state folder", func() {
		root := ogNewGitFixture()
		ogWrite(root, "pkg/reader.go",
			"package pkg\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\n\n"+
				"func read(home string) ([]byte, error) {\n"+
				"\treturn os.ReadFile(filepath.Join(home, \".claude\", \"state\", "+
				"\"worker-manager\", \"x.json\"))\n}\n")
		ogTrackAll(root)
		violations, err := ogScanRepo(root, ogGuards[1])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
	})

	ginkgo.It("passes a PS write to an owned state folder", func() {
		root := ogNewGitFixture()
		ogWrite(root, "pkg/owned.go",
			"package pkg\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\n\n"+
				"func write(home string) error {\n"+
				"\treturn os.WriteFile(filepath.Join(home, \".claude\", \"state\", "+
				"\"attention\", \"x.json\"), []byte(\"{}\"), 0o600)\n}\n")
		ogTrackAll(root)
		violations, err := ogScanRepo(root, ogGuards[1])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
	})

	ginkgo.It("passes a PW match in an excluded path", func() {
		root := ogNewGitFixture()
		ogWrite(root, "pkg/planted_test.go", "package pkg\n\nvar x = \"wezterm cli\"\n")
		ogWrite(root, "vendor/lib/x.go", "package lib\n\nvar x = \"wezterm cli\"\n")
		ogTrackAll(root)
		violations, err := ogScanRepo(root, ogGuards[0])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(violations).To(gomega.BeEmpty(), ogFormatViolations(violations))
	})

	ginkgo.It("sees the recorded hits, so the clean pass is not vacuous", func() {
		root := ogRepoRoot()
		pfHits, err := ogGrep(root, ogPatternPF)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pfHits).To(gomega.BeEmpty())
		psHits, err := ogGrep(root, ogPatternPS)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(len(psHits)).NotTo(gomega.BeZero())
	})

	ginkgo.It("resolves the owned attnlog write to the attention folder", func() {
		root := ogRepoRoot()
		content, err := os.ReadFile(filepath.Join(root, "pkg/attnlog/store.go"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		folders := ogStateWriteFolders(
			filepath.Join(root, "pkg/attnlog"), "pkg/attnlog/store.go", string(content),
		)
		gomega.Expect(folders).To(gomega.ContainElement("attention"))
	})

})
