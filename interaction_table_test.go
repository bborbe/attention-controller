// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The interaction table in README.md is the contract between the two daemons.
// This test fails when a cross-daemon route appears in the code but not in the
// table, when a table row names a route the code does not have, and when a route
// this repo serves is neither documented nor explicitly classified as
// not-cross-daemon.
//
// Scope: the table's HTTP block only. The non-HTTP block (state folders, exec)
// is checked by the grep probes in the task that owns it, not here.
//
// Known limitation: a path built as base + variable + suffix is seen as its
// literal prefix. A new suffix on an already-listed prefix is therefore not
// caught; a new prefix is. Route registrations are compared exactly.

const (
	interactionTableStart = "<!-- interaction-table:start -->"
	interactionTableEnd   = "<!-- interaction-table:end -->"

	// thisRepo and otherRepo are the two names used in the table's Direction
	// column.
	thisRepo  = "attention-controller"
	otherRepo = "claude-supervisor"
)

// otherNamespace lists the route prefixes this repo calls on the other daemon.
// A path literal under one of these prefixes is a cross-daemon call.
var otherNamespace = []string{

	"/api/1.0/sessions",
	"/api/1.0/sweep",
	"/api/1.0/panes",
}

// ownRouteAllowList names the routes this repo serves that are NOT cross-daemon
// calls: no other daemon calls them. Every registered route must be either a
// table row or one of these, so a newly added route fails this test until it is
// classified rather than shipping undocumented.
var ownRouteAllowList = []string{

	"/api/1.0/attention/{itemID}/cancel",
	"/api/1.0/attention/{itemID}/claim",
	"/api/1.0/attention/{itemID}/claim-answer",
	"/api/1.0/attention/{itemID}/consume-answer",
	"/api/1.0/attention/{itemID}/flag",
	"/api/1.0/attention/{itemID}/hide",
	"/api/1.0/attention/{itemID}/rate",
	"/api/1.0/attention/{itemID}/retry-delivery",
	"/api/1.0/attention/{itemID}/seen",
	"/api/1.0/attention/{itemID}/speak",
	"/api/1.0/attention/{itemID}/unflag",
	"/api/1.0/attention/{itemID}/unhide",
	"/api/1.0/attention/board",
	"/api/1.0/attention/misroutes",
	"/api/1.0/attention/stream",
	"/api/1.0/metrics/watcher-cycle",
	"/api/1.0/session-heartbeat/{sessionID}",

	// The session-record reads. The write route is NOT here: it authenticates a
	// child token, so it exists to be called across the daemon boundary and is
	// listed in the interaction table instead. These three are read by this
	// daemon's own board.
	"/api/1.0/session-record",
	"/api/1.0/session-record/{sessionID}",
	"/api/1.0/session-record/stream",
}

var (
	goLiteral = regexp.MustCompile(`"(/api/1\.0/[^"]*)"`)
	pyLiteral = regexp.MustCompile(`(/api/1\.0/[A-Za-z0-9_{}?=&./%:+-]*)`)
	goRoute   = regexp.MustCompile(`\.Path\("(/api/1\.0/[^"]*)"\)|mux\.Handle\("(/api/1\.0/[^"]*)"`)
	varSeg    = regexp.MustCompile(`\{[^}]*\}`)
	pathRe    = regexp.MustCompile(`\.Path\("(/api/1\.0/[^"]*)"\)`)
	methodRe  = regexp.MustCompile(`http\.Method(Get|Post|Patch|Put|Delete|Head|Options)`)
)

type row struct {
	method    string
	route     string
	direction string
}

func norm(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimSuffix(p, "/")
	return varSeg.ReplaceAllString(p, "{x}")
}

func isVar(seg string) bool { return strings.HasPrefix(seg, "{") }

// covers reports whether a table route and a code path name the same route.
// The code path may be a PREFIX of the table route, because a client builds a
// path as a literal prefix plus variables ("/api/1.0/sessions/" + id +
// "/answer"). It may not be longer than the table route: a new suffix on a
// listed prefix is exactly the undocumented call this test exists to catch.
func covers(rowRoute, lit string) bool {
	r := strings.Split(norm(rowRoute), "/")
	l := strings.Split(norm(lit), "/")
	if len(l) > len(r) {
		return false
	}
	for i := range l {
		if r[i] == l[i] || (isVar(r[i]) && (isVar(l[i]) || l[i] != "")) {
			continue
		}
		return false
	}
	return true
}

// serves reports whether a registered route serves a table row. The match is
// exact after wildcard normalisation, except that a registration ending in "/"
// is a mux subtree and serves everything beneath it. Exactness matters: a
// registration like "/api/1.0/attention/stream" must NOT be read as an instance
// of "/api/1.0/attention/{itemID}", or every new child route would silently
// pass as documented.
func serves(registeredRoute, rowRoute string) bool {
	if norm(registeredRoute) == norm(rowRoute) {
		return true
	}
	return strings.HasSuffix(registeredRoute, "/") &&
		strings.HasPrefix(norm(rowRoute), norm(registeredRoute)+"/")
}

func readTable(t *testing.T) []row {
	t.Helper()
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	var rows []row
	in := false
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == interactionTableStart {
			in = true
			continue
		}
		if line == interactionTableEnd {
			in = false
			continue
		}
		if !in || !strings.HasPrefix(line, "|") {
			continue
		}
		if r, ok := parseRow(line); ok {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		t.Fatalf("no rows parsed between %s and %s", interactionTableStart, interactionTableEnd)
	}
	return rows
}

func parseRow(line string) (row, bool) {
	cells := strings.Split(line, "|")
	if len(cells) < 4 {
		return row{}, false
	}
	method := strings.TrimSpace(cells[1])
	if method == "Method" || strings.HasPrefix(method, "---") {
		return row{}, false
	}
	return row{
		method:    method,
		route:     strings.TrimSpace(cells[2]),
		direction: strings.TrimSpace(cells[3]),
	}, true
}

// scan walks the repo and returns every path literal and every registered
// route template, keyed by the file that holds it.
func scan(t *testing.T) (literals, routes map[string]string, methods map[string][]string) {
	t.Helper()
	literals = map[string]string{}
	routes = map[string]string{}
	methods = map[string][]string{}
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if skipDir(info.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		return collectFile(path, info.Name(), literals, routes, methods)
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return literals, routes, methods
}

func skipDir(name string) bool {
	switch name {
	case ".git", "vendor", "node_modules", "testdata", "tests":
		return true
	}
	return false
}

func collectFile(
	path, name string,
	literals, routes map[string]string,
	methods map[string][]string,
) error {
	re := fileRegex(name)
	if re == nil {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
		literals[firstNonEmpty(m)] = path
	}
	if re != goLiteral {
		return nil
	}
	for _, m := range goRoute.FindAllStringSubmatch(string(raw), -1) {
		routes[firstNonEmpty(m)] = path
	}
	collectMethods(string(raw), methods)
	return nil
}

// collectMethods records the HTTP verbs a gorilla-mux registration declares with
// .Methods(...). A registration that declares none (claude-supervisor's
// mux.Handle handlers dispatch on the request themselves) contributes no entry,
// and the method check skips it rather than guessing.
func collectMethods(raw string, out map[string][]string) {
	pending := ""
	for _, line := range strings.Split(raw, "\n") {
		if m := pathRe.FindStringSubmatch(line); m != nil {
			pending = m[1]
			if _, ok := out[pending]; !ok {
				out[pending] = nil
			}
		}
		if pending == "" {
			continue
		}
		for _, m := range methodRe.FindAllStringSubmatch(line, -1) {
			out[pending] = append(out[pending], strings.ToUpper(m[1]))
		}
	}
}

func fileRegex(name string) *regexp.Regexp {
	switch {
	case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go"):
		return goLiteral
	case strings.HasSuffix(name, ".py"):
		return pyLiteral
	}
	return nil
}

func firstNonEmpty(m []string) string {
	if m[1] != "" {
		return m[1]
	}
	return m[2]
}

func TestInteractionTableCoversEveryCrossDaemonCall(t *testing.T) {
	rows := readTable(t)
	literals, routes, methods := scan(t)
	checkLiteralsAreListed(t, rows, literals)
	checkServedRoutesExist(t, rows, routes)
	checkCallerRowsExist(t, rows, literals)
	checkServedRoutesAreClassified(t, rows, routes)
	checkServedRouteMethods(t, rows, methods)
}

// checkLiteralsAreListed fails when this repo holds a cross-daemon path the
// table does not list.
func checkLiteralsAreListed(t *testing.T, rows []row, literals map[string]string) {
	t.Helper()
	for lit, file := range literals {
		if !isCrossDaemon(lit) {
			continue
		}
		if !listedAsCall(rows, lit) {
			t.Errorf("cross-daemon call %q (%s) is not listed in the interaction table", lit, file)
		}
	}
}

// checkServedRoutesExist fails when a table row claims this repo serves a route
// it does not register.
func checkServedRoutesExist(t *testing.T, rows []row, routes map[string]string) {
	t.Helper()
	for _, r := range rows {
		if r.direction != otherRepo+" → "+thisRepo {
			continue
		}
		if !registered(routes, r.route) {
			t.Errorf(
				"table row %s %s is served by this repo but no registered route matches it",
				r.method,
				r.route,
			)
		}
	}
}

// checkCallerRowsExist fails when a table row names this repo as the caller of
// a route it never calls.
func checkCallerRowsExist(t *testing.T, rows []row, literals map[string]string) {
	t.Helper()
	for _, r := range rows {
		if !strings.HasPrefix(r.direction, thisRepo+" → "+otherRepo) {
			continue
		}
		called := false
		for lit := range literals {
			if covers(r.route, lit) {
				called = true
				break
			}
		}
		if !called {
			t.Errorf(
				"table row %s %s names this repo as the caller but no call site matches it",
				r.method,
				r.route,
			)
		}
	}
}

// checkServedRoutesAreClassified fails when this repo registers a route that is
// neither documented in the table nor named in ownRouteAllowList.
func checkServedRoutesAreClassified(t *testing.T, rows []row, routes map[string]string) {
	t.Helper()
	for rt, file := range routes {
		documented := false
		for _, r := range rows {
			if r.direction == otherRepo+" → "+thisRepo && serves(rt, r.route) {
				documented = true
				break
			}
		}
		if documented {
			continue
		}
		if allowListed(rt) {
			continue
		}
		t.Errorf(
			"route %q (%s) is neither in the interaction table nor in ownRouteAllowList",
			rt,
			file,
		)
	}
}

// checkServedRouteMethods fails when a table row's method contradicts the verb
// the route registration declares. Routes whose registration declares no method
// are skipped: the code is the only source of truth here, and guessing would
// report a defect that does not exist.
func checkServedRouteMethods(t *testing.T, rows []row, methods map[string][]string) {
	t.Helper()
	for _, r := range rows {
		if r.direction != otherRepo+" → "+thisRepo {
			continue
		}
		declared := methodsFor(methods, r.route)
		if len(declared) == 0 {
			continue
		}
		ok := false
		for _, m := range declared {
			if m == r.method {
				ok = true
				break
			}
		}
		if !ok {
			t.Errorf("table row %s %s: the registration declares %v", r.method, r.route, declared)
		}
	}
}

func methodsFor(methods map[string][]string, rowRoute string) []string {
	for rt, ms := range methods {
		if serves(rt, rowRoute) {
			return ms
		}
	}
	return nil
}

func listedAsCall(rows []row, lit string) bool {
	for _, r := range rows {
		// A row whose serving side is not merged yet carries a suffix after the
		// arrow ("... (serving side pending)"); the caller side is still this repo.
		if strings.HasPrefix(r.direction, thisRepo+" → "+otherRepo) && covers(r.route, lit) {
			return true
		}
	}
	return false
}

func registered(routes map[string]string, rowRoute string) bool {
	for rt := range routes {
		if serves(rt, rowRoute) {
			return true
		}
	}
	return false
}

func allowListed(route string) bool {
	for _, a := range ownRouteAllowList {
		if norm(a) == norm(route) {
			return true
		}
	}
	return false
}

func isCrossDaemon(lit string) bool {
	for _, prefix := range otherNamespace {
		if strings.HasPrefix(norm(lit), norm(prefix)) {
			return true
		}
	}
	return false
}
