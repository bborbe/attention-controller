// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
)

// managerParkAnswerRow is one `park:` history row reduced to the fields the
// answered view reads.
//
// ⚠️ It exists so the page is decoded once, narrowly, instead of as `Items`. The
// park page is ~7 MB of ~10,000 rows and `Item` carries ~30 fields; the view keeps
// these four for a few hundred sessions. A narrow row is the whole point of the
// change — decoding the same body into full Items is what cost 20.73 % of the wake
// path (v0.147.3, pid 54249).
type managerParkAnswerRow struct {
	DedupKey   DedupKey         `json:"dedup_key"`
	ProducerID string           `json:"producer_id"`
	ItemID     ItemID           `json:"item_id"`
	CreatedAt  libtime.DateTime `json:"created_at"`
	// AnsweredAt is when the operator answered, which is the only field the
	// suppression may compare against a park clock.
	//
	// ⚠️ `created_at` is the ASK time. Comparing it to `park_since` (the first
	// wake pass that observed the park) fails for the normal first-park case — the
	// question was asked before the park clock started — so the suppression never
	// fired (found by the bot review on #555, 2026-12-12).
	AnsweredAt libtime.DateTime `json:"answered_at"`
	Answer     *Answer          `json:"answer"`
}

// managerAnswerView projects the answered `park:` rows onto their 8-char session
// prefixes.
//
// ⚠️ It takes the page BODY rather than a decoded `Items` slice, because the body
// is what `HistoryJSON` already has: that call serves the cached encoded page and
// decodes nothing, while `History` adds a whole-body `json.Unmarshal` into `Items`.
// The rows, their order and the last-write-wins fold are exactly what that second
// half produced — this replaces it, not the page.
//
// ⚠️ A row whose key is not `park:`-prefixed is skipped exactly as before, which
// is the guard that makes a mis-filtered page behave like no answer at all rather
// than like an answer for the empty session.
func managerAnswerView(ctx context.Context, body []byte) (*ManagerAnswerView, error) {
	view := &ManagerAnswerView{
		ByProducer:    make(map[string]ManagerParkAnswer),
		AliasProducer: make(map[string]string),
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if _, err := decoder.Token(); err != nil {
		return nil, errors.Wrap(ctx, err, "open park answer page failed")
	}
	for decoder.More() {
		var row managerParkAnswerRow
		if err := decoder.Decode(&row); err != nil {
			return nil, errors.Wrap(ctx, err, "decode park answer row failed")
		}
		if row.Answer == nil {
			continue
		}
		answer := ManagerParkAnswer{
			ItemID:     row.ItemID,
			CreatedAt:  row.CreatedAt,
			AnsweredAt: row.AnsweredAt,
		}
		answer.Answer = row.Answer.Value
		// ⚠️ Keyed by PRODUCER, not only by the `park:` prefix. A park re-post is
		// suppressed by an answer to the QUESTION card too (its dedup key is a
		// hash, not `park:`), which is how six sessions ended up with an answered
		// question card beside an open, unanswerable park card on 2026-12-12.
		// The 8-char alias is kept so a `park:` row still resolves the way it did.
		//
		// ⚠️ NEWEST row wins. The page is newest-first, so a plain assignment keeps
		// the OLDEST row — and `managerAnswerCoversCurrentPark` asks "was there an
		// answer after the park began", which an old answer always fails even when
		// a fresh one sits beside it. That is the fold that would defeat the
		// suppression after the caller was fixed (found by the bot review on #555).
		if row.ProducerID != "" {
			keepNewest(view.ByProducer, row.ProducerID, answer)
		}
		session := strings.TrimPrefix(string(row.DedupKey), "park:")
		if session != "" && session != string(row.DedupKey) {
			if keepNewest(view.ByProducer, session, answer) && row.ProducerID != "" {
				view.AliasProducer[session] = row.ProducerID
			}
		}
	}
	return view, nil
}

// managerAnswerViewFor returns the slice of this view that belongs to ONE
// manager's parked producer set: entries keyed by a producer id in fullIDs, plus
// the 8-char session aliases whose source producer id is in fullIDs.
//
// ⚠️ An alias is matched through AliasProducer (the producer id its `park:` row
// carried), never by prefix: two producer ids sharing an 8-char prefix would
// otherwise admit one manager's alias answer into another manager's view and
// suppress its park — the #555 per-manager isolation invariant. A view built
// without AliasProducer (hand-built in tests) falls back to the exact
// managerSessionPrefix(id) match.
//
// ⚠️ A nil receiver stays nil: a failed store read is never an empty view,
// because an empty view is a positive claim the re-post acts on.
func (v *ManagerAnswerView) managerAnswerViewFor(fullIDs []ProducerID) *ManagerAnswerView {
	if v == nil || len(fullIDs) == 0 {
		return nil
	}
	ids := make(map[string]struct{}, len(fullIDs))
	aliases := make(map[string]struct{}, len(fullIDs))
	for _, id := range fullIDs {
		session := string(id)
		ids[session] = struct{}{}
		aliases[managerSessionPrefix(session)] = struct{}{}
	}
	filtered := &ManagerAnswerView{ByProducer: make(map[string]ManagerParkAnswer)}
	for key, answer := range v.ByProducer {
		if _, ok := ids[key]; ok {
			filtered.ByProducer[key] = answer
			continue
		}
		if producer, ok := v.AliasProducer[key]; ok {
			if _, keep := ids[producer]; keep {
				filtered.ByProducer[key] = answer
			}
			continue
		}
		if _, ok := aliases[key]; ok {
			filtered.ByProducer[key] = answer
		}
	}
	return filtered
}

// keepNewest stores answer under key unless a newer ANSWER already holds it,
// reporting whether this answer was stored.
func keepNewest(view map[string]ManagerParkAnswer, key string, answer ManagerParkAnswer) bool {
	if prev, ok := view[key]; ok && !answer.AnsweredAt.Time().After(prev.AnsweredAt.Time()) {
		return false
	}
	view[key] = answer
	return true
}
