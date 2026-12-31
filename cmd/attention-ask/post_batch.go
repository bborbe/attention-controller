// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// runPostBatch implements `post-batch --dedup-key … --task …`. It posts ONE
// card listing every unapproved ready row — never one card per row — and prints
// `ITEM_ID:` + `POLL:` on success. Ported from attention-ask.py's cmd_post_batch:
// the batch payload builder, the producer gate, the manager-first gate and the
// store POST with no options.
func runPostBatch(args []string, out io.Writer) int {
	a, err := parsePostBatchArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "attention-ask post-batch: %v\n", err)
		return 2
	}
	pid := strings.TrimSpace(a.producerID)
	if pid == "" {
		pid = strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	}
	if pid == "" {
		fmt.Fprintln(out,
			"REFUSED: no --producer-id and CLAUDE_CODE_SESSION_ID is unset, so this item "+
				"would have no producer to poll it back. Pass --producer-id explicitly.")
		return 2
	}
	payload, refusal := buildBatchPayload(a.tasks, a.intro, a.hasIntro)
	if refusal != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return 2
	}
	if refusal := validatePostBatchEnums(a); refusal != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return 2
	}
	if !a.force {
		if refusal := managerTwoWayRefusal(payload, a.dedupKey, pid); refusal != "" {
			fmt.Fprintf(out, "REFUSED: %s\n", refusal)
			return 2
		}
	}
	expires, refusal := expiresAtOrDefault(a.expiresAt)
	if refusal != "" {
		fmt.Fprintf(out, "REFUSED: %s\n", refusal)
		return 2
	}
	lref := a.livenessRef
	if lref == "" {
		lref = "owner:" + pid
	}
	body := postBody{
		ProducerID:      pid,
		ProducerKind:    a.producerKind,
		LivenessRef:     lref,
		DedupKey:        a.dedupKey,
		InterruptClass:  a.interruptClass,
		Payload:         payload,
		AnswerMechanism: "message",
		Risk:            a.risk,
		Context:         a.context,
		ExpiresAt:       expires,
	}
	pa := postArgs{
		dedupKey:       a.dedupKey,
		payload:        payload,
		context:        a.context,
		producerID:     pid,
		producerKind:   a.producerKind,
		livenessRef:    lref,
		interruptClass: a.interruptClass,
		risk:           a.risk,
		mechanism:      "message",
		expiresAt:      expires,
	}
	cfg := loadConfig()
	if code := applyManagerFirstGate(pa, &body, false, out); code != 0 {
		return code
	}
	body.ProducerKind = producerKindFor(cfg, body.ProducerID, body.ProducerKind)
	itemID, code := postItem(cfg, body, out)
	if code != 0 {
		return code
	}
	recordPostedCloser(body.ProducerID, "", a.dedupKey, itemID)
	fmt.Fprintf(out, "ITEM_ID: %s\n", itemID)
	fmt.Fprintf(out, "POLL: attention-ask poll %s\n", itemID)
	return 0
}

// postBatchArgs is the parsed command line for `post-batch`.
type postBatchArgs struct {
	dedupKey       string
	tasks          []string
	context        string
	intro          string
	hasIntro       bool
	producerID     string
	producerKind   string
	livenessRef    string
	interruptClass string
	risk           string
	expiresAt      string
	force          bool
}

// parsePostBatchArgs parses the flag vector. A parse error (or a stray
// positional) is returned to the caller as a refused argument.
func parsePostBatchArgs(args []string) (postBatchArgs, error) {
	flags := flag.NewFlagSet("post-batch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var a postBatchArgs
	flags.StringVar(&a.dedupKey, "dedup-key", "", "")
	flags.StringVar(&a.context, "context", "", "")
	flags.Func("intro", "", func(value string) error {
		a.intro = value
		a.hasIntro = true
		return nil
	})
	flags.StringVar(&a.producerID, "producer-id", "", "")
	flags.StringVar(&a.producerKind, "producer-kind", "session", "")
	flags.StringVar(&a.livenessRef, "liveness-ref", "", "")
	flags.StringVar(&a.interruptClass, "interrupt-class", "pick", "")
	flags.StringVar(&a.risk, "risk", "", "")
	flags.StringVar(&a.expiresAt, "expires-at", "", "")
	flags.BoolVar(&a.force, "force", false, "")
	var tasks multiFlag
	flags.Var(&tasks, "task", "")
	if err := flags.Parse(args); err != nil {
		return postBatchArgs{}, err
	}
	if flags.NArg() != 0 {
		return postBatchArgs{}, errors.New("unexpected positional argument")
	}
	if a.dedupKey == "" {
		return postBatchArgs{}, errors.New("--dedup-key is required")
	}
	if len(tasks) == 0 {
		return postBatchArgs{}, errors.New("--task must be given at least once")
	}
	a.tasks = tasks
	return a, nil
}

// validatePostBatchEnums checks the closed-enum flags (producer-kind, risk). It
// returns a refusal message, or "".
func validatePostBatchEnums(a postBatchArgs) string {
	switch a.producerKind {
	case "session", "manager", "agent", "cron", "dark-factory":
	default:
		return fmt.Sprintf("--producer-kind %q is not one of session, manager, agent, "+
			"cron, dark-factory", a.producerKind)
	}
	switch a.risk {
	case "", "routine", "decision", "risk":
	default:
		return fmt.Sprintf("--risk %q is not one of routine, decision, risk", a.risk)
	}
	return ""
}

// buildBatchPayload returns the ONE batched card's payload — a numbered list of
// the task names — or a refusal message. Ported from attention-ask.py's
// build_batch_payload: names are printed verbatim because a task's name is the
// key `vault-cli task approve` takes.
func buildBatchPayload(tasks []string, intro string, hasIntro bool) (string, string) {
	if len(tasks) == 0 {
		return "", "--task must be given at least once"
	}
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		names = append(names, strings.TrimSpace(task))
	}
	for i, name := range names {
		if name == "" {
			return "", fmt.Sprintf("--task must not be empty (entry %d)", i+1)
		}
	}
	numbered := make([]string, 0, len(names))
	for i, name := range names {
		numbered = append(numbered, fmt.Sprintf("%d. %s", i+1, name))
	}
	rows := strings.Join(numbered, "\n")
	if hasIntro {
		intro = strings.TrimSpace(intro)
		if intro == "" {
			return "", "--intro must not be empty"
		}
		return intro + "\n\n" + rows, ""
	}
	return fmt.Sprintf(
		"%d task(s) are ready but unapproved — each sits at `phase: todo`, so "+
			"nothing has been opened and no worker is on them. Reply naming the ones to "+
			"approve; each is approved, then verified and planned, before any session opens."+
			"\n\n%s", len(names), rows,
	), ""
}
