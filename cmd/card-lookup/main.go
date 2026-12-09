// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command card-lookup resolves a dedup key to its latest-answered attention
// card. Go port of claude-supervisor's scripts/attention-card-lookup.py; the
// interface (subcommands, flags, stdout lines, exit codes) is identical.
//
// A dedup key can carry SEVERAL cards: the store's suppression is open-scoped,
// so once an item is answered the same key writes a NEW row rather than
// returning the old one. `latest` filters to ANSWERED cards (which answer
// governs a row); `recent` takes the newest card by created_at whatever its
// state (which card carries a hold). The two are different questions and
// neither substitutes for the other.
//
// The only read that sees a key's answered cards is
// GET /api/1.0/attention/history. That read is PAGED and the default page is a
// trap (the store returns 1000 recent items without `limit`), so the limit is
// raised deliberately (default 50000) and tunable via --limit /
// $ATTENTION_HISTORY_LIMIT.
//
// Ordering is by answered_at (latest) / created_at (recent); an undecidable
// ordering is REFUSED rather than guessed.
//
// Exit codes: 0 ok · 3 no cards / none answered / no created_at · 2 refused
// (ambiguous or bad input) · 1 store unreadable (`FAILED:`).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/attention-controller/pkg/version"
)

const (
	// defaultStore is the local board the daemon serves.
	defaultStore = "http://localhost:18080"
	// defaultTimeout matches the Python ATTENTION_STORE_TIMEOUT default (10s).
	defaultTimeout = 10.0
	// defaultHistoryLimit matches the Python default; the store's own default
	// page is 1000 and a key's cards routinely fall outside it.
	defaultHistoryLimit = 50000
	// minPrefix is the shortest prefix treated as evidence of a key.
	minPrefix = 8

	exitOK        = 0
	exitFailed    = 1
	exitRefused   = 2
	exitNoCards   = 3
	answeredState = "answered"
	closedState   = "closed"
)

// item is the subset of an attention item this command reads.
type item struct {
	ItemID     string         `json:"item_id"`
	DedupKey   string         `json:"dedup_key"`
	State      string         `json:"state"`
	AnsweredAt string         `json:"answered_at"`
	CreatedAt  string         `json:"created_at"`
	Answer     map[string]any `json:"answer"`
}

func (it item) answerValue() string {
	if v, ok := it.Answer["value"].(string); ok {
		return v
	}
	return ""
}

func main() {
	if version.PrintIfRequested(os.Stdout, os.Args[1:]) {
		return
	}
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout))
}

// run parses argv and dispatches to one subcommand.
func run(ctx context.Context, argv []string, out io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprintln(out, "REFUSED: a subcommand is required (latest|recent|list)")
		return exitRefused
	}
	cmd := argv[0]
	if cmd != "latest" && cmd != "recent" && cmd != "list" {
		fmt.Fprintf(out, "REFUSED: unknown subcommand '%s' (latest|recent|list)\n", cmd)
		return exitRefused
	}
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	key := flags.String("dedup-key", "", "the dedup key (exact or a prefix of at least 8 chars)")
	store := flags.String("store", defaultStoreURL(), "attention store base URL")
	limit := flags.Int("limit", historyLimit(), "history page limit")
	if err := flags.Parse(argv[1:]); err != nil {
		fmt.Fprintf(out, "REFUSED: %v\n", err)
		return exitRefused
	}
	if strings.TrimSpace(*key) == "" {
		fmt.Fprintln(out, "REFUSED: --dedup-key is empty")
		return exitRefused
	}
	items, code := fetchHistory(ctx, *store, *limit, out)
	if code != exitOK {
		return code
	}
	switch cmd {
	case "latest":
		return cmdLatest(items, *key, out)
	case "recent":
		return cmdRecent(items, *key, out)
	default:
		return cmdList(items, *key, out)
	}
}

// fetchHistory reads the store history and returns the item list. A store that
// is down is reported as its own failure, never as "no cards".
func fetchHistory(ctx context.Context, store string, limit int, out io.Writer) ([]item, int) {
	url := fmt.Sprintf(
		"%s/api/1.0/attention/history?limit=%d",
		strings.TrimRight(store, "/"),
		limit,
	)
	client := &http.Client{Timeout: seconds(defaultTimeout)}
	//nolint:gosec // the store URL is operator config (flag/env), not untrusted input
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", store, err)
		return nil, exitFailed
	}
	//nolint:gosec // the store URL is operator config (flag/env), not untrusted input
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", store, err)
		return nil, exitFailed
	}
	defer resp.Body.Close()
	// ⚠️ A non-2xx is a store failure, never an empty history: the Python's
	// urllib raises HTTPError on 4xx/5xx, so it lands in the FAILED branch
	// (exit 1). Parsing an error body as "no cards" would report NO_CARDS (exit
	// 3) and invite the caller to re-post the card this lookup exists to find.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(
			out,
			"FAILED: attention store unreachable at %s (HTTP Error %d)\n",
			store,
			resp.StatusCode,
		)
		return nil, exitFailed
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store unreachable at %s (%v)\n", store, err)
		return nil, exitFailed
	}
	items, err := itemsOf(body)
	if err != nil {
		fmt.Fprintf(out, "FAILED: attention store returned unparseable history (%v)\n", err)
		return nil, exitFailed
	}
	return items, exitOK
}

// itemsOf parses the store payload, tolerating a bare list or a wrapper object.
func itemsOf(body []byte) ([]item, error) {
	var list []item
	if err := json.Unmarshal(body, &list); err == nil {
		return list, nil
	}
	var wrapper struct {
		Items []item `json:"items"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, err
	}
	if wrapper.Items == nil {
		return []item{}, nil
	}
	return wrapper.Items, nil
}

// cardsForKey returns the items under key (exact or prefix ≥ minPrefix), or a
// refusal when the prefix resolves to more than one distinct full key.
func cardsForKey(items []item, want string) ([]item, string) {
	matched := map[string]struct{}{}
	for _, it := range items {
		k := it.DedupKey
		if k == "" {
			continue
		}
		if k == want || (len(want) >= minPrefix && strings.HasPrefix(k, want)) {
			matched[k] = struct{}{}
		}
	}
	if len(matched) == 0 {
		return nil, ""
	}
	if len(matched) > 1 {
		keys := make([]string, 0, len(matched))
		for k := range matched {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, fmt.Sprintf(
			"'%s' is a prefix of %d distinct dedup keys (%s) — their cards cannot be ordered against each other. Pass a full key.",
			want,
			len(matched),
			strings.Join(keys, ", "),
		)
	}
	var full string
	for k := range matched {
		full = k
	}
	cards := make([]item, 0, len(items))
	for _, it := range items {
		if it.DedupKey == full {
			cards = append(cards, it)
		}
	}
	return cards, ""
}

// parseTS parses the store's RFC3339 stamps as UTC. A naive stamp (no offset)
// is read as UTC rather than crashing; an unparseable one is nil.
func parseTS(value string) *time.Time {
	if value == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		u := t.UTC()
		return &u
	}
	// Naive: no offset. Read as UTC, matching the Python.
	if t, err := time.Parse("2006-01-02T15:04:05", value); err == nil {
		u := t.UTC()
		return &u
	}
	return nil
}

func isAnsweredState(state string) bool {
	return state == answeredState || state == closedState
}

func cmdLatest(items []item, key string, out io.Writer) int {
	cards, err := cardsForKey(items, key)
	if err != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", err)
		return exitRefused
	}
	if len(cards) == 0 {
		fmt.Fprintf(out, "NO_CARDS: no card carries dedup key '%s'\n", key)
		return exitNoCards
	}
	var leaders []item
	var top *time.Time
	for _, it := range cards {
		if !isAnsweredState(it.State) {
			continue
		}
		ts := parseTS(it.AnsweredAt)
		if ts == nil {
			continue
		}
		if top == nil || ts.After(*top) {
			top = ts
			leaders = []item{it}
		} else if ts.Equal(*top) {
			leaders = append(leaders, it)
		}
	}
	if top == nil {
		fmt.Fprintf(out, "NO_ANSWERED: %d card(s) under '%s', none answered\n", len(cards), key)
		return exitNoCards
	}
	if len(leaders) > 1 {
		ids := make([]string, 0, len(leaders))
		for _, it := range leaders {
			ids = append(ids, shortID(it.ItemID))
		}
		sort.Strings(ids)
		fmt.Fprintf(
			out,
			"REFUSED: %d cards share the maximum answered_at (%s) — %s. The latest-answered card is undecidable, so no card id is quoted.\n",
			len(leaders),
			top.Format(time.RFC3339Nano),
			strings.Join(ids, ", "),
		)
		return exitRefused
	}
	card := leaders[0]
	fmt.Fprintf(out, "ITEM_ID: %s\n", card.ItemID)
	fmt.Fprintf(out, "ANSWERED_AT: %s\n", card.AnsweredAt)
	fmt.Fprintf(out, "ANSWER: %s\n", card.answerValue())
	fmt.Fprintf(out, "CARDS: %d\n", len(cards))
	return exitOK
}

func cmdRecent(items []item, key string, out io.Writer) int {
	cards, err := cardsForKey(items, key)
	if err != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", err)
		return exitRefused
	}
	if len(cards) == 0 {
		fmt.Fprintf(out, "NO_CARDS: no card carries dedup key '%s'\n", key)
		return exitNoCards
	}
	type stamped struct {
		it item
		ts *time.Time
	}
	var have []stamped
	for _, it := range cards {
		if ts := parseTS(it.CreatedAt); ts != nil {
			have = append(have, stamped{it, ts})
		}
	}
	if len(have) == 0 {
		fmt.Fprintf(
			out,
			"NO_CREATED_AT: %d card(s) under '%s', none carrying a parseable created_at\n",
			len(cards),
			key,
		)
		return exitNoCards
	}
	var top *time.Time
	var leaders []item
	for _, s := range have {
		if top == nil || s.ts.After(*top) {
			top = s.ts
			leaders = []item{s.it}
		} else if s.ts.Equal(*top) {
			leaders = append(leaders, s.it)
		}
	}
	if len(leaders) > 1 {
		ids := make([]string, 0, len(leaders))
		for _, it := range leaders {
			ids = append(ids, it.ItemID)
		}
		sort.Strings(ids)
		fmt.Fprintf(
			out,
			"REFUSED: %d cards share the maximum created_at (%s) — %s. The newest card is undecidable, so no card id is quoted.\n",
			len(leaders),
			top.Format(time.RFC3339Nano),
			strings.Join(ids, ", "),
		)
		return exitRefused
	}
	card := leaders[0]
	answered := parseTS(card.AnsweredAt)
	answeredStr := "-"
	if answered != nil {
		answeredStr = answered.Format(time.RFC3339Nano)
	}
	fmt.Fprintf(out, "ITEM_ID: %s\n", card.ItemID)
	fmt.Fprintf(out, "STATE: %s\n", card.State)
	fmt.Fprintf(out, "ANSWERED_AT: %s\n", answeredStr)
	fmt.Fprintf(out, "CARDS: %d\n", len(cards))
	return exitOK
}

func cmdList(items []item, key string, out io.Writer) int {
	cards, err := cardsForKey(items, key)
	if err != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", err)
		return exitRefused
	}
	if len(cards) == 0 {
		fmt.Fprintf(out, "NO_CARDS: no card carries dedup key '%s'\n", key)
		return exitNoCards
	}
	ordered := make([]item, len(cards))
	copy(ordered, cards)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti := parseTS(ordered[i].AnsweredAt)
		tj := parseTS(ordered[j].AnsweredAt)
		if ti == nil && tj == nil {
			return false
		}
		if ti == nil {
			return true
		}
		if tj == nil {
			return false
		}
		return ti.Before(*tj)
	})
	for _, it := range ordered {
		ts := "-"
		if t := parseTS(it.AnsweredAt); t != nil {
			ts = t.Format(time.RFC3339Nano)
		}
		fmt.Fprintf(out, "%-8s  state=%-9s answered=%-25s answer=%s\n",
			shortID(it.ItemID), it.State, ts, it.answerValue())
	}
	fmt.Fprintf(out, "CARDS: %d\n", len(cards))
	return exitOK
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func defaultStoreURL() string {
	if v := strings.TrimSpace(os.Getenv("ATTENTION_STORE_URL")); v != "" {
		return v
	}
	return defaultStore
}

func historyLimit() int {
	if v := strings.TrimSpace(os.Getenv("ATTENTION_HISTORY_LIMIT")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return defaultHistoryLimit
}

func seconds(v float64) time.Duration {
	return time.Duration(v * float64(time.Second))
}
