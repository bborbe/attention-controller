// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command board-count prints the attention board's own undimmed-card count,
// with the board URL. Go port of claude-supervisor's scripts/attention-board.py;
// the interface (--store / --timeout / --json, the stdout lines and the exit
// codes) is identical to the Python it replaces.
//
// The line is `Board page: <n> undimmed cards`, and that name is load-bearing.
// It counts the cards the page RENDERED, not the items the store HOLDS open:
// GET /api/1.0/attention is a superset (measured 2026-10-01, 4 API items against
// 2 rendered cards, stable across repeated fetches), so neither number may be
// quoted as the other. The store reading is claude-supervisor's
// scripts/attention-store.py, printed beside this line.
//
// The count is over rendered <li> rows that carry a data-item-id, excluding any
// whose class list contains the `dimmed` token (an answered card). The class is
// matched on its tokens, never on the attribute text, which also carries a
// risk-* class: an exact-string match on `class="item"` reads zero rather than
// erroring, and the zero is indistinguishable from an empty board (measured
// 2026-10-24, every row carried a risk-* class and the old literal matched none).
// <script> and <style> bodies are stripped before counting, because the board's
// own script names data-item-id on every row it reads (10 occurrences on a page
// of ~82 rows); a raw-text count is inflated (~12% on the live page).
//
// `board unavailable` is a branch, not an error message. Refused, timed out,
// non-200 and unparseable all take the same branch: one line on stdout, one exit
// code, and the reason on stderr so stdout stays the single literal the caller's
// fallback contract names.
//
//	exit 0   the count line is on stdout
//	exit 3   the board was unreachable; `board unavailable` is on stdout
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/version"
)

const (
	// defaultStore is the local board the daemon serves.
	defaultStore = "http://localhost:18080"
	// defaultTimeout is the Python default (5.0 seconds).
	defaultTimeout = 5.0
	// unavailable is the single literal a caller's fallback contract names.
	unavailable = "board unavailable"
	// exitOK is the count line printed.
	exitOK = 0
	// exitUnavailable is the board unreachable branch.
	exitUnavailable = 3
	// exitRefused is a flag-parse error (argparse's exit 2).
	exitRefused = 2
)

// Rendered markup only: a <script>/<style> body can carry the string being
// counted, and an inflated count reads as a pass. Python's single
// `<script|style …>.*?</\1>` alternation is split into two regexps because RE2
// (Go) has no backreferences; the sequential application is equivalent for the
// well-formed markup this reads.
var (
	scriptBody = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	styleBody  = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	rowTag     = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	classAttr  = regexp.MustCompile(`\bclass="([^"]*)"`)
	itemIDAttr = regexp.MustCompile(`\bdata-item-id="`)
)

// dimmed is the class token that marks an answered card.
const dimmed = "dimmed"

// fetcher returns the board page or an error. Every failure is the caller's one
// branch, so the signature carries no error taxonomy.
type fetcher func(ctx context.Context, store string, timeout time.Duration) (string, error)

func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	flags := flag.NewFlagSet("board-count", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Print the attention board's undimmed-card count and URL.")
		fmt.Fprintln(flags.Output(), "Flags:")
		flags.PrintDefaults()
	}
	store := flags.String(
		"store",
		defaultStoreURL(),
		"board base URL (default $ATTENTION_STORE_URL or http://localhost:18080)",
	)
	timeout := flags.Float64("timeout", defaultTimeout, "seconds to wait for the board (default 5)")
	asJSON := flags.Bool("json", false, "emit one JSON object instead of the line")
	if err := flags.Parse(os.Args[1:]); err != nil {
		os.Exit(exitRefused)
	}
	os.Exit(run(
		context.Background(),
		fetchBoard,
		*store,
		seconds(*timeout),
		*asJSON,
		os.Stdout,
		os.Stderr,
	))
}

// run is the testable body: fetch, count, print, return the exit code.
func run(
	ctx context.Context,
	fetch fetcher,
	store string,
	timeout time.Duration,
	asJSON bool,
	stdout, stderr io.Writer,
) int {
	store = strings.TrimRight(store, "/")
	html, err := fetch(ctx, store, timeout)
	if err != nil {
		// One branch for every failure. The reason goes to stderr so the caller's
		// chat line stays the single literal the fallback contract names.
		fmt.Fprintln(stdout, unavailable)
		fmt.Fprintf(stderr, "(%T: %v)\n", err, err)
		return exitUnavailable
	}
	open := countOpenCards(html)
	if asJSON {
		fmt.Fprintf(
			stdout,
			"{\"open\": %d, \"url\": %s, \"available\": true}\n",
			open,
			jsonString(store),
		)
	} else {
		fmt.Fprintf(stdout, "Board page: %d undimmed cards — %s\n", open, store)
	}
	return exitOK
}

// countOpenCards counts the board's undimmed cards. See the package comment for
// the predicate.
func countOpenCards(html string) int {
	rendered := styleBody.ReplaceAllString(scriptBody.ReplaceAllString(html, ""), "")
	open := 0
	for _, tag := range rowTag.FindAllString(rendered, -1) {
		if !itemIDAttr.MatchString(tag) {
			continue
		}
		if classes := classAttr.FindStringSubmatch(tag); classes != nil {
			if hasToken(classes[1], dimmed) {
				continue
			}
		}
		open++
	}
	return open
}

// hasToken reports whether token is one of the whitespace-separated class tokens.
func hasToken(classes, token string) bool {
	for _, field := range strings.Fields(classes) {
		if field == token {
			return true
		}
	}
	return false
}

// fetchBoard reads the board page over HTTP. A non-200, a refused connection and
// a timeout all return an error, which the caller treats as one branch.
func fetchBoard(ctx context.Context, store string, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, store+"/", nil)
	if err != nil {
		return "", berrors.Wrap(ctx, err, "build board request failed")
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", berrors.Errorf(ctx, "HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// defaultStoreURL mirrors the Python: $ATTENTION_STORE_URL, else the local board.
func defaultStoreURL() string {
	if value := strings.TrimSpace(os.Getenv("ATTENTION_STORE_URL")); value != "" {
		return value
	}
	return defaultStore
}

// seconds converts the Python-style float seconds to a duration.
func seconds(value float64) time.Duration {
	return time.Duration(value * float64(time.Second))
}

// jsonString renders s as a JSON string literal without Go's HTML escaping, so
// the --json line matches Python's json.dumps byte for byte on a plain URL.
func jsonString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimRight(b.String(), "\n")
}
