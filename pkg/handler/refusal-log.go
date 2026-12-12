// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// RefusalEntry is one refused answer, as the record of it carries the facts.
//
// It exists so the refusal is a value rather than a format string: the
// criterion asks the line to name the item, the declared identity, the reason
// and the recorded client, and a caller can only assert that if the fields are
// addressable. Formatting lives in the sink, not here.
type RefusalEntry struct {
	// ItemID is the card the refused answer named.
	ItemID pkg.ItemID
	// Declared is the arm the body claimed, recorded as evidence and never as
	// proof — it is exactly what could not be verified.
	Declared string
	// Outcome is what the check established (unverified or unavailable).
	Outcome AnswererOutcome
	// Reason names which check failed and why, in the verifier's own words.
	Reason string
	// UserAgent and RemoteAddr are the recorded client, read from the request
	// itself. ⚠️ RemoteAddr is the only member a caller cannot spoof; UserAgent
	// is caller-set, so it is evidence, not identity.
	UserAgent  string
	RemoteAddr string
}

// RefusalLogger records a refused answer.
//
// ⚠️ It is a port rather than a direct glog call because the refusal's content
// is a criterion: a spec cannot read glog's files, so a log line nobody can
// assert against is a log line nobody can prove. The production sink writes the
// line; a spec supplies its own and reads the entry back.
//
// It must never be able to fail the request: a refusal has already been decided
// by the time the sink is called, and a sink error must not turn a 401 into a
// 500. Implementations are expected to swallow their own failures, and the
// caller recovers a panic regardless.
type RefusalLogger interface {
	Refused(entry RefusalEntry)
}

// NewGlogRefusalLogger returns the production sink: one V(1) line per refusal.
func NewGlogRefusalLogger() RefusalLogger {
	return glogRefusalLogger{}
}

// glogRefusalLogger writes the refusal to glog.
type glogRefusalLogger struct{}

// Refused writes the line and swallows a sink failure.
//
// glog's own writers can abort the process on an I/O error; a refusal record
// must not be able to do that, so the write is guarded the same way the
// observer's is.
func (glogRefusalLogger) Refused(entry RefusalEntry) {
	defer func() { _ = recover() }()
	glog.V(1).Infof(
		"answerer refused item=%q declared=%q outcome=%s reason=%q client=%q remote=%q",
		entry.ItemID.String(),
		entry.Declared,
		entry.Outcome.String(),
		entry.Reason,
		entry.UserAgent,
		entry.RemoteAddr,
	)
}
