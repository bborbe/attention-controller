// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"regexp"
	"strings"
)

var (
	// approveFenceRe captures the command from a fenced code block in the card
	// payload. It tolerates a language tag, which the helper does not emit today
	// but a hand-written card may carry.
	approveFenceRe = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\n(.*?)\n```")
	// approveCwdRe captures the `cwd: `...`` line of the payload.
	approveCwdRe = regexp.MustCompile("(?m)^cwd: `([^`]+)`$")
)

// ParseApprovePayload returns the command and cwd an approve card's payload
// carries, and whether it carries a command at all.
//
// ⚠️ This is the ONE parser for the approve payload. The helper that renders the
// card and the store that tiers it both call it, so the command the store rates
// and the command the helper executes cannot drift. They used to be two copies:
// `parsePayload` in `cmd/approve-run` carried its own patterns, and a second copy
// is exactly what would let a card be tiered on one command and run another —
// which is the mismatch `TestApprovePayloadCommandIsTheExecutedCommand` pins.
func ParseApprovePayload(payload Payload) (command string, cwd string, ok bool) {
	body := payload.String()
	match := approveFenceRe.FindStringSubmatch(body)
	if match == nil {
		return "", "", false
	}
	command = strings.TrimSpace(match[1])
	if command == "" {
		return "", "", false
	}
	if found := approveCwdRe.FindStringSubmatch(body); found != nil {
		cwd = strings.TrimSpace(found[1])
	}
	return command, cwd, true
}
