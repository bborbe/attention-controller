// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlog

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

// redaction patterns, ported from the Python writer's module constants.
//
// ⚠️ redact() and scrubDetail() are deliberately two functions, not one with a
// flag. redact() feeds EventItemID, so widening it would move every dedup key
// ever written; only scrubDetail() may apply the bare assignment form, because
// that is the one place a detail reaches a state file.
var (
	// authHeaderPattern matches `Authorization: <value>` and
	// `Authorization: Bearer <value>`, replacing the whole value.
	authHeaderPattern = regexp.MustCompile(`(?i)(authorization\s*:\s*)(?:bearer\s+)?\S+`)
	// bareBearerPattern matches a bare `Bearer <value>` outside a header.
	bareBearerPattern = regexp.MustCompile(`(?i)\b(bearer)\s+\S+`)
	// assignSecretPattern matches a bare `NAME=value` assignment whose name is
	// credential-shaped. It is applied by scrubDetail only.
	assignSecretPattern = regexp.MustCompile(
		`(?i)\b([A-Za-z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|APIKEY|API_KEY|ACCESS_KEY|PRIVATE_KEY)[A-Za-z0-9_]*\s*=\s*)([^\s"'&;]+)`,
	)
)

// redact replaces the header and bare-bearer credential forms. It is the
// ceiling on what EventItemID hashes and on what a detail may carry.
func redact(text string) string {
	text = authHeaderPattern.ReplaceAllString(text, `${1}[REDACTED]`)
	text = bareBearerPattern.ReplaceAllString(text, `${1} [REDACTED]`)
	return text
}

// scrubDetail applies redact and then the bare `NAME=value` assignment form.
func scrubDetail(text string) string {
	text = redact(text)
	return assignSecretPattern.ReplaceAllString(text, `${1}<redacted>`)
}

// ScrubDetail is the exported form of scrubDetail, for a caller that must
// compare a raw value against a detail this package already scrubbed.
//
// ⚠️ The comparison it serves is exact, so both sides must be scrubbed the same
// way. An event's detail is scrubbed before it is stored; the wrapper's park
// carries the command RAW. Comparing them without this call makes every
// credential-bearing command look like a different command, and the card is then
// left unbound — and therefore undeliverable.
func ScrubDetail(text string) string {
	return scrubDetail(text)
}

// The `redact()` patterns (`_SECRET` and `_BEARER`) of the Python hook
// `attention-log.py`, the writer this package was ported from. That hook masks more header names than redact()
// does, and its event ids hash its own masked text, so the id of an event it
// wrote can only be recomputed with the same patterns.
var (
	hookSecretPattern = regexp.MustCompile(
		`(?i)\b(authorization|proxy-authorization|cookie|set-cookie|x-api-key|api[-_]?key` +
			`|access[-_]?token|refresh[-_]?token|bearer|password|passwd|secret|private[-_]?key` +
			`|client[-_]?secret)\b\s*[:=]\s*(?:Bearer\s+|Basic\s+)?\S+`,
	)
	hookBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`)
)

// hookRedact is the Python hook's `redact()`.
func hookRedact(text string) string {
	text = hookSecretPattern.ReplaceAllString(text, `${1}: [REDACTED]`)
	return hookBearerPattern.ReplaceAllString(text, `Bearer [REDACTED]`)
}

// FullDetailForItem reports whether itemID is the event id of the uncut raw
// detail, and returns that detail in the masked form the event's writer used.
//
// The id hashes the WHOLE masked detail while the stored detail is cut at
// DetailLimit, so this is the only proof that a long command is the one an
// event describes. ⚠️ It is an exact match, never a prefix: two commands that
// share their first DetailLimit characters have different ids. Two commands
// that differ only inside a masked credential share one, as they already do for
// a detail that was not cut.
//
// Both writers are tried: the Go hook masks with scrubDetail, the Python hook
// with hookRedact.
func FullDetailForItem(itemID, sessionID, kind, rawDetail string) (string, bool) {
	if itemID == "" {
		return "", false
	}
	scrubbed := scrubDetail(rawDetail)
	if EventItemID(sessionID, kind, scrubbed) == itemID {
		return scrubbed, true
	}
	masked := hookRedact(rawDetail)
	if hashEventSeed(sessionID, kind, masked) == itemID {
		return masked, true
	}
	return "", false
}

// EventItemID is the event log's dedup key:
// sha256(sessionID + ":" + kind + ":" + redact(detail)), hex, over the whole
// untruncated detail.
//
// ⚠️ It is NOT the store's ItemIDGenerator (pkg/item-id-generator.go, a random
// 128-bit store id). This id is the join key the readers use.
func EventItemID(sessionID, kind, detail string) string {
	return hashEventSeed(sessionID, kind, redact(detail))
}

// hashEventSeed hashes an event identity whose detail is already masked.
func hashEventSeed(sessionID, kind, maskedDetail string) string {
	sum := sha256.Sum256([]byte(sessionID + ":" + kind + ":" + maskedDetail))
	return hex.EncodeToString(sum[:])
}
