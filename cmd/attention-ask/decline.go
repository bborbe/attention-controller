// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// declineCarrierSuffix is the carrier written only by `decline --declined`.
const declineCarrierSuffix = ".decline.json"

// runDecline implements `decline --worker <sid> --dedup-key <key> [--declined] [--reason <text>]`.
// A manager records that it answered (or declined) a worker's routed question,
// writing the `<worker>.answer.json` carrier the manager-first gate reads and,
// with --declined, the `<worker>.decline.json` carrier. Ported from
// attention-ask.py's cmd_decline.
func runDecline(args []string, out io.Writer) int {
	var worker, dedupKey, reason string
	var declined bool
	flags := flag.NewFlagSet("decline", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&worker, "worker", "", "")
	flags.StringVar(&dedupKey, "dedup-key", "", "")
	flags.BoolVar(&declined, "declined", false, "")
	flags.StringVar(&reason, "reason", "", "")
	if err := flags.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "attention-ask decline: %v\n", err)
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "attention-ask decline: unexpected positional argument")
		return 2
	}
	worker = strings.TrimSpace(worker)
	if worker == "" {
		fmt.Fprintln(out,
			"REFUSED: --worker is required — the session id of the worker whose "+
				"question you are answering.")
		return 2
	}
	if strings.Contains(worker, "/") || strings.Contains(worker, `\`) ||
		strings.Contains(worker, "..") {
		fmt.Fprintln(out, "REFUSED: --worker must be a session id, not a path.")
		return 2
	}
	dedupKey = strings.TrimSpace(dedupKey)
	if dedupKey == "" {
		fmt.Fprintln(out,
			"REFUSED: --dedup-key is required — it ties this answer to the "+
				"question that was routed, so a later post can match it.")
		return 2
	}
	verdict := "answered"
	if declined {
		verdict = "declined"
	}
	wroteAnswer := recordAnswer(worker, dedupKey, verdict, reason)
	wroteDecline := true
	if declined {
		wroteDecline = writeCarrier(worker, declineCarrierSuffix, map[string]any{
			"dedup_key":   dedupKey,
			"reason":      reason,
			"declined_at": managerNowSeconds(),
		})
	}
	if !wroteAnswer || !wroteDecline {
		fmt.Fprintf(
			out, "FAILED: could not write the carrier under %s\n", attentionStateDir(),
		)
		return 1
	}
	fmt.Fprintf(out, "RECORDED: %s for %s (%s)\n", verdict, worker, dedupKey)
	return 0
}

// recordAnswer stamps that a manager answered or declined one routed question,
// keyed by dedup_key — the `<worker>.answer.json` writer the manager-first gate
// reads for conditions (b) and (d).
func recordAnswer(worker, dedupKey, verdict, reason string) bool {
	record := readCarrier(worker, answerCarrierSuffix)
	if record == nil {
		record = map[string]any{}
	}
	answers, _ := record["answers"].(map[string]any)
	if answers == nil {
		answers = map[string]any{}
	}
	answers[dedupKey] = map[string]any{
		"verdict":     verdict,
		"reason":      reason,
		"answered_at": managerNowSeconds(),
	}
	return writeCarrier(worker, answerCarrierSuffix, map[string]any{"answers": answers})
}

// managerNowSeconds is the current time as Unix seconds — the same `time.time()`
// value attention-ask.py writes into the carriers.
func managerNowSeconds() float64 {
	return float64(managerClock.Now().Time().UnixNano()) / 1e9
}
