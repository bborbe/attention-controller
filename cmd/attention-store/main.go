// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command attention-store is the Go port of claude-supervisor's
// attention-store.py: it prints the attention STORE's open-item count and its
// per-producer split.
//
// It is the companion reading to cmd/board-count. The two answer different
// questions: board-count is how many cards the BOARD RENDERED; this is how many
// items the STORE holds open (`GET /api/1.0/attention?state=open`). A round that
// prints only the board line has no reading of how much the fleet is actually
// carrying — `Board page: 0 undimmed cards` beside a store of 52 reads as an
// empty board.
//
//	Store: 9 open — attention-unforwarded-closers 8, 5b29b81a 1 · cron 8/9 (89%)
//
// Rows are sorted by count descending, then producer id, so consecutive rounds
// compare line-for-line. `cron` counts items whose `producer_kind` is `cron` —
// the store's own classification, so the share covers every cron producer.
//
// Exit codes: 0 the count line is on stdout; 3 the store was unreachable and
// `store unavailable` is on stdout (the reason goes to stderr). `store
// unavailable` is one branch for refused / timed out / non-200 / unparseable,
// mirroring board-count's `board unavailable`.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultStoreURL = "http://localhost:18080"
	defaultTimeout  = 5 * time.Second
	defaultLimit    = 500

	// cronKind is the producer kind the store assigns to a cron tick. The share
	// is computed from this field rather than a list of producer ids, so a new
	// cron producer is counted without editing this file.
	cronKind = "cron"

	unavailable     = "store unavailable"
	exitOK          = 0
	exitUnavailable = 3
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable entry point.
func run(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("attention-store", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	store := flags.String(
		"store",
		storeURL(),
		"store base URL (default $ATTENTION_STORE_URL or "+defaultStoreURL+")",
	)
	timeout := flags.Float64("timeout", 5.0, "seconds to wait for the store (default 5)")
	limit := flags.Int(
		"limit",
		defaultLimit,
		"maximum items to read; a full page is reported truncated (default 500)",
	)
	asJSON := flags.Bool("json", false, "emit one JSON object instead of the line")
	if err := flags.Parse(args); err != nil {
		fmt.Fprintf(errOut, "attention-store: %v\n", err)
		return 2
	}

	base := strings.TrimRight(*store, "/")
	items, err := fetchItems(base, time.Duration(*timeout*float64(time.Second)), *limit)
	if err != nil {
		// One branch for every failure, as board-count does for the board.
		fmt.Fprintln(out, unavailable)
		fmt.Fprintf(errOut, "(%v)\n", err)
		return exitUnavailable
	}

	if *asJSON {
		renderJSON(items, *limit, out)
	} else {
		fmt.Fprintln(out, renderLine(items, *limit))
	}
	return exitOK
}

// storeURL prefers $ATTENTION_STORE_URL, else the localhost default.
func storeURL() string {
	if value := strings.TrimSpace(os.Getenv("ATTENTION_STORE_URL")); value != "" {
		return value
	}
	return defaultStoreURL
}

// item is the two fields this reading needs from each store item.
type item struct {
	ProducerID   string `json:"producer_id"`
	ProducerKind string `json:"producer_kind"`
}

// fetchItems GETs the open items. A bare list or an `{"items": [...]}` envelope
// are both accepted; a dict WITHOUT a list `items` is refused rather than read
// as empty — defaulting to `[]` would print `Store: 0 open` on a shape change,
// the silent undercount this command exists to prevent.
func fetchItems(store string, timeout time.Duration, limit int) ([]item, error) {
	url := store + "/api/1.0/attention?state=open&limit=" + strconv.Itoa(limit)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url) // #nosec G704 -- host is trusted env config
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("unexpected response shape: %w", err)
	}
	var items []item
	if err := json.Unmarshal(raw, &items); err == nil {
		return items, nil
	}
	var envelope struct {
		Items []item `json:"items"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Items != nil {
		return envelope.Items, nil
	}
	return nil, fmt.Errorf("unexpected response shape: object without an items list")
}

// producerCount is one row of the per-producer split.
type producerCount struct {
	Producer string
	Count    int
}

// producerSplit counts items per producer_id, descending by count then id.
func producerSplit(items []item) []producerCount {
	counts := make(map[string]int, len(items))
	for _, it := range items {
		producer := it.ProducerID
		if producer == "" {
			producer = "<unknown>"
		}
		counts[producer]++
	}
	out := make([]producerCount, 0, len(counts))
	for producer, count := range counts {
		out = append(out, producerCount{Producer: producer, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Producer < out[j].Producer
	})
	return out
}

// cronCount counts items the store classifies as a cron producer.
func cronCount(items []item) int {
	count := 0
	for _, it := range items {
		if it.ProducerKind == cronKind {
			count++
		}
	}
	return count
}

// shareLine renders the cron share as `cron <c>/<n> (<pct>%)`, or `(n/a)` on an
// empty store.
func shareLine(total, cron int) string {
	if total == 0 {
		return fmt.Sprintf("cron %d/%d (n/a)", cron, total)
	}
	return fmt.Sprintf(
		"cron %d/%d (%d%%)",
		cron,
		total,
		int(math.Round(100*float64(cron)/float64(total))),
	)
}

// renderLine builds the one-line reading. A page that comes back exactly full is
// reported truncated rather than silently undercounted.
func renderLine(items []item, limit int) string {
	total := len(items)
	parts := make([]string, 0, total)
	for _, pc := range producerSplit(items) {
		parts = append(parts, fmt.Sprintf("%s %d", pc.Producer, pc.Count))
	}
	line := fmt.Sprintf("Store: %d open", total)
	if len(parts) > 0 {
		line += " — " + strings.Join(parts, ", ")
	}
	line += " · " + shareLine(total, cronCount(items))
	if total >= limit {
		line += fmt.Sprintf(" (truncated at %d)", limit)
	}
	return line
}

// renderJSON emits the same reading as one JSON object.
func renderJSON(items []item, limit int, out io.Writer) {
	producers := make(map[string]int, len(items))
	for _, pc := range producerSplit(items) {
		producers[pc.Producer] = pc.Count
	}
	payload := map[string]interface{}{
		"open":      len(items),
		"producers": producers,
		"cron":      cronCount(items),
		"truncated": len(items) >= limit,
		"available": true,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(out, `{"available":false}`+"\n")
		return
	}
	fmt.Fprintln(out, string(encoded))
}
