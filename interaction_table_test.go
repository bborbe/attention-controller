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
// table, and when a table row names a route the code does not have.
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
}

var (
	goLiteral = regexp.MustCompile(`"(/api/1\.0/[^"]*)"`)
	pyLiteral = regexp.MustCompile(`(/api/1\.0/[A-Za-z0-9_{}?=&./%:+-]*)`)
	goRoute   = regexp.MustCompile(`\.Path\("(/api/1\.0/[^"]*)"\)|mux\.Handle\("(/api/1\.0/[^"]*)"`)
	varSeg    = regexp.MustCompile(`\{[^}]*\}`)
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
		switch {
		case line == interactionTableStart:
			in = true
			continue
		case line == interactionTableEnd:
			in = false
			continue
		}
		if !in || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			continue
		}
		method := strings.TrimSpace(cells[1])
		route := strings.TrimSpace(cells[2])
		if method == "Method" || strings.HasPrefix(method, "---") {
			continue
		}
		rows = append(rows, row{method: method, route: route, direction: strings.TrimSpace(cells[3])})
	}
	if len(rows) == 0 {
		t.Fatalf("no rows parsed between %s and %s", interactionTableStart, interactionTableEnd)
	}
	return rows
}

// scan walks the repo and returns every path literal and every registered
// route template, keyed by the file that holds it.
func scan(t *testing.T) (literals map[string]string, routes map[string]string) {
	t.Helper()
	literals = map[string]string{}
	routes = map[string]string{}
	err := filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "vendor", "node_modules", "testdata", "tests":
				return filepath.SkipDir
			}
			return nil
		}
		name := info.Name()
		var re *regexp.Regexp
		switch {
		case strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go"):
			re = goLiteral
		case strings.HasSuffix(name, ".py"):
			re = pyLiteral
		default:
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			lit := m[1]
			if lit == "" {
				lit = m[2]
			}
			literals[lit] = path
		}
		if re == goLiteral {
			for _, m := range goRoute.FindAllStringSubmatch(string(raw), -1) {
				rt := m[1]
				if rt == "" {
					rt = m[2]
				}
				routes[rt] = path
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return literals, routes
}

func TestInteractionTableCoversEveryCrossDaemonCall(t *testing.T) {
	rows := readTable(t)
	literals, routes := scan(t)
	checkLiteralsAreListed(t, rows, literals)
	checkServedRoutesExist(t, rows, routes)
	checkCallerRowsExist(t, rows, literals)
}

// checkLiteralsAreListed fails when this repo holds a cross-daemon path the
// table does not list.
func checkLiteralsAreListed(t *testing.T, rows []row, literals map[string]string) {
	t.Helper()
	for lit, file := range literals {
		if !isCrossDaemon(lit) {
			continue
		}
		covered := false
		for _, r := range rows {
			if r.direction == thisRepo+" → "+otherRepo && covers(r.route, lit) {
				covered = true
				break
			}
		}
		if !covered {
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
		served := false
		for rt := range routes {
			if covers(r.route, rt) {
				served = true
				break
			}
		}
		if !served {
			t.Errorf("table row %s %s is served by this repo but no registered route matches it", r.method, r.route)
		}
	}
}

// checkCallerRowsExist fails when a table row names this repo as the caller of
// a route it never calls.
func checkCallerRowsExist(t *testing.T, rows []row, literals map[string]string) {
	t.Helper()
	for _, r := range rows {
		if r.direction != thisRepo+" → "+otherRepo {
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
			t.Errorf("table row %s %s names this repo as the caller but no call site matches it", r.method, r.route)
		}
	}
}

func isCrossDaemon(lit string) bool {
	for _, prefix := range otherNamespace {
		if strings.HasPrefix(norm(lit), norm(prefix)) {
			return true
		}
	}
	return false
}
