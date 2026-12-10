// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command operator-ask-card answers: does a session's parked operator ask have a
// live card? Go port of claude-supervisor's scripts/operator-ask-card.py; the
// interface (flags, the one output line, exit codes) is identical.
//
// A session that ends its turn on a waiting closer (`pick` / `review:` /
// `you run:` / `approve:`) is parked until someone answers a card. Resolve by
// SESSION, never by parsing an id out of the closer: the id-less form is the
// common one, and the store item carries `producer_id`, which IS the asking
// session, so that is the join.
//
// Three cases, not one rule:
//
//	(a) a waiting-verb closer naming no id, with no card for that session → NO-CARD
//	(b) a `pick` naming no id whose mirror card IS in the store      → CARD
//	(c) a closer naming an id the store does not hold                 → NO-CARD
//
// An unreadable store is UNKNOWN, never NO-CARD: NO-CARD is an accusation, and a
// failed or malformed read cannot support it. `NOT-AN-ASK` is narrower than the
// fleet's `ask` class — a plain status line (`done — all green`, `waiting for
// CI`) is a real ask for the fleet but waits on no card, so it is NOT-AN-ASK.
//
// Prints one line, `<verdict>\t<detail>`. Exit 0 for any verdict; 2 on a usage error.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/bborbe/attention-controller/pkg/version"
)

const (
	defaultStore   = "http://localhost:18080"
	defaultTimeout = 5.0
	noCard         = "NO-CARD"
	card           = "CARD"
	notAnAsk       = "NOT-AN-ASK"
	unknown        = "UNKNOWN"
	exitOK         = 0
	exitUsage      = 2
)

var (
	// waitingVerbRe — the four verbs whose turn end leaves a session waiting on
	// an operator answer. `pick` is the only colon-less verb.
	waitingVerbRe = regexp.MustCompile(`(?i)^(?:pick\b|review:|approve:|you\s+run:)`)
	// itemIDRe — a full 32-hex item id.
	itemIDRe = regexp.MustCompile(`(?i)\b[0-9a-f]{32}\b`)
	// closerPrefixRe — `👤 You:` and the markdown noise panes wrap it in.
	closerPrefixRe = regexp.MustCompile(`(?i)^\s*(?:\*\*)?\s*👤\s*You:\s*(?:\*\*)?`)
	// leadingNoiseRe — any leading non-word character (emoji, emphasis, nbsp).
	leadingNoiseRe = regexp.MustCompile(`^[^\w]+`)
)

// item is one attention item as a loosely-typed object.
type item map[string]any

func (it item) str(key string) string {
	if v, ok := it[key].(string); ok {
		return v
	}
	return ""
}

// normalizeCloser strips the `👤 You:` prefix, HTML entities and leading markers.
func normalizeCloser(text string) string {
	s := html.UnescapeString(text)
	s = closerPrefixRe.ReplaceAllString(s, "")
	return leadingNoiseRe.ReplaceAllString(s, "")
}

// isWaitingAsk reports whether the closer parks the session on an operator answer.
func isWaitingAsk(closer string) bool {
	return waitingVerbRe.MatchString(normalizeCloser(closer))
}

// openItems validates and filters — one implementation for both the store and a
// fixture, so a fixture can never certify behaviour the live read cannot produce.
func openItems(raw []item) ([]item, error) {
	open := make([]item, 0, len(raw))
	for _, it := range raw {
		if it == nil {
			return nil, fmt.Errorf("an item is not an object")
		}
		if it.str("state") != "open" {
			continue
		}
		if it.str("item_id") == "" {
			return nil, fmt.Errorf("an open item carries no item_id")
		}
		open = append(open, it)
	}
	return open, nil
}

// fetchOpen reads the store's open items. A non-2xx, a refused connection or a
// malformed body all raise, and the caller turns that into UNKNOWN.
func fetchOpen(ctx context.Context, store string, timeout time.Duration) ([]item, error) {
	url := strings.TrimRight(store, "/") + "/api/1.0/attention"
	client := &http.Client{Timeout: timeout}
	//nolint:gosec // the store URL is operator config (flag/env), not untrusted input
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // the store URL is operator config (flag/env), not untrusted input
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseItems(body)
}

func parseItems(body []byte) ([]item, error) {
	var raw []item
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	return openItems(raw)
}

func loadFixture(path string) ([]item, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseItems(body)
}

// cardForSession returns the open item whose producer_id is sid, or nil.
func cardForSession(items []item, sid string) item {
	if sid == "" {
		return nil
	}
	for _, it := range items {
		if it.str("producer_id") == sid {
			return it
		}
	}
	return nil
}

// verdict returns (verdict, detail). It never raises for well-formed items.
func verdict(closer, sid string, items []item) (string, string) {
	if sid == "" {
		return unknown, "no session id to join on"
	}
	if !isWaitingAsk(closer) {
		return notAnAsk, "the closer does not park the session on an operator answer"
	}
	named := itemIDRe.FindAllString(closer, -1)
	if len(named) > 0 {
		held := map[string]struct{}{}
		for _, it := range items {
			held[strings.ToLower(it.str("item_id"))] = struct{}{}
		}
		var missing []string
		for _, n := range named {
			if _, ok := held[strings.ToLower(n)]; !ok {
				missing = append(missing, strings.ToLower(n))
			}
		}
		if len(missing) > 0 {
			return noCard, fmt.Sprintf(
				"closer names %s, which the store does not hold open",
				missing[0],
			)
		}
		return card, fmt.Sprintf("closer names %s, which is open", strings.ToLower(named[0]))
	}
	if it := cardForSession(items, sid); it != nil {
		return card, fmt.Sprintf("open card %s for this session", it.str("item_id"))
	}
	return noCard, "no open card in the store for this session"
}

func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout))
}

func run(ctx context.Context, argv []string, out io.Writer) int {
	flags := flag.NewFlagSet("operator-ask-card", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	closer := flags.String("closer", "", "the closer's whole 👤 You: line")
	sid := flags.String("session", "", "the asking session id")
	store := flags.String("store", defaultStoreURL(), "attention store base URL")
	fixture := flags.String("fixture", "", "read items from a JSON file instead")
	if err := flags.Parse(argv); err != nil {
		return exitUsage
	}
	if *closer == "" || *sid == "" {
		return exitUsage
	}
	var items []item
	var err error
	if *fixture != "" {
		items, err = loadFixture(*fixture)
	} else {
		items, err = fetchOpen(ctx, *store, seconds(defaultTimeout))
	}
	if err != nil {
		// An unreadable store is UNKNOWN, never NO-CARD.
		fmt.Fprintf(out, "%s\tstore unreadable (%v)\n", unknown, err)
		return exitOK
	}
	v, detail := verdict(*closer, *sid, items)
	fmt.Fprintf(out, "%s\t%s\n", v, detail)
	return exitOK
}

func defaultStoreURL() string {
	if v := strings.TrimSpace(os.Getenv("ATTENTION_STORE_URL")); v != "" {
		return v
	}
	return defaultStore
}

func seconds(v float64) time.Duration {
	return time.Duration(v * float64(time.Second))
}
