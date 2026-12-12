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
	DedupKey  DedupKey         `json:"dedup_key"`
	ItemID    ItemID           `json:"item_id"`
	CreatedAt libtime.DateTime `json:"created_at"`
	Answer    *Answer          `json:"answer"`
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
	view := &ManagerAnswerView{BySession: make(map[string]ManagerParkAnswer)}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if _, err := decoder.Token(); err != nil {
		return nil, errors.Wrap(ctx, err, "open park answer page failed")
	}
	for decoder.More() {
		var row managerParkAnswerRow
		if err := decoder.Decode(&row); err != nil {
			return nil, errors.Wrap(ctx, err, "decode park answer row failed")
		}
		session := strings.TrimPrefix(string(row.DedupKey), "park:")
		if session == "" || session == string(row.DedupKey) {
			continue
		}
		answer := ManagerParkAnswer{ItemID: row.ItemID, CreatedAt: row.CreatedAt}
		if row.Answer != nil {
			answer.Answer = row.Answer.Value
		}
		view.BySession[session] = answer
	}
	return view, nil
}
