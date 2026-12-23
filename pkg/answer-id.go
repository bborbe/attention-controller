// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	"github.com/bborbe/validation"
)

// AnswerID is the immutable identity of one answer generation.
//
// It is generated when the operator's decision is first committed — the same
// write that stamps AnsweredAt — and is carried unchanged through every
// delivery retry, resume and transport change. A genuinely revised answer (a
// fresh answer generation after a reopen or a parked re-answer) receives a new
// id, so a consumption receipt naming an answer id names exactly one decision
// and can never settle a superseded answer.
//
// Absent on answers recorded before this field existed; a reader treats an
// empty id as a pre-change answer rather than as an error.
type AnswerID string

// String returns the answer id as a string.
func (a AnswerID) String() string {
	return string(a)
}

// Validate returns an error when the answer id is empty.
func (a AnswerID) Validate(ctx context.Context) error {
	if a == "" {
		return errors.Wrap(ctx, validation.Error, "answer id is empty")
	}
	return nil
}
