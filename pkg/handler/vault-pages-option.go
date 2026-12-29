// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// Option configures a board handler at construction.
//
// ⚠️ It is an option rather than a positional parameter because the handlers are
// built in two dozen places — every board spec, the page, the stream — and a new
// required argument would turn a one-line dependency into a sweep across all of
// them. A handler built with no option behaves exactly as it did before: it
// resolves no session→page link, which is what a spec with no vault-api fixture
// wants.
type Option func(*handlerOptions)

// handlerOptions is what the options accumulate.
type handlerOptions struct {
	pages           *vaultapi.Pages
	subjectLookup   SubjectPageLookup
	vaultName       string
	records         pkg.SessionRecordStore
	recordProjector pkg.SessionRecordProjector
	questionEnded   pkg.QuestionEndedChecker
}

// WithVaultPages gives the handler the goal/topic snapshot its session→page
// index is built from.
func WithVaultPages(pages *vaultapi.Pages) Option {
	return func(o *handlerOptions) {
		o.pages = pages
	}
}

// WithSubjectPageLookup gives the board its subject-existence check. Without
// it no subject link renders — the same fail-closed answer a failed lookup
// gives — so a spec with no vault-api fixture sees no link.
func WithSubjectPageLookup(lookup SubjectPageLookup) Option {
	return func(o *handlerOptions) {
		o.subjectLookup = lookup
	}
}

// WithVaultName overrides the vault name derived from -vault-dir with the
// configured -vault-name. A vault reachable through a differently named path
// would otherwise resolve subject links against a vault vault-api never named.
func WithVaultName(name string) Option {
	return func(o *handlerOptions) {
		o.vaultName = name
	}
}

// WithSessionRecords serves the board's session-question cards from the session
// records: the open questions routed to the operator, each with its projected
// activity, question channel and kind. Without it the board keeps serving the
// attention store's items — the pre-switch behaviour.
func WithSessionRecords(
	records pkg.SessionRecordStore,
	projector pkg.SessionRecordProjector,
) Option {
	return func(o *handlerOptions) {
		o.records = records
		o.recordProjector = projector
	}
}

// WithQuestionEndedChecker gives the board the transcript evidence that a
// session record's open question is provably over. A record card whose question
// ended is omitted from the board: the record's question is retired only by a
// hook event or a newer question, so a cancelled menu — which emits no hook
// event — would otherwise leave the card on the board until the next question.
// Without it the board keeps rendering every open record question.
func WithQuestionEndedChecker(checker pkg.QuestionEndedChecker) Option {
	return func(o *handlerOptions) {
		o.questionEnded = checker
	}
}

// applyOptions folds the options into one struct.
func applyOptions(opts []Option) handlerOptions {
	var options handlerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	return options
}
