// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// HistoryEach walks the same population History(0, 0) returns and hands each
// item to visit as it is decoded, without collecting the items.
//
// ⚠️ It exists for a caller that folds the population into an aggregate. The
// slice History returns holds every decoded item at once; over the ~40,000 rows
// this store carries, that live set is what turned a metrics scrape into a GC
// storm. The walk, the marker skip, the expiry narrowing and the order are
// History's, so the population folded here is the population History would have
// returned — same items, same order, same exclusions.
//
// A visitor error stops the walk and is returned unchanged; a cancelled context
// stops it at the next row.
func (a *attentionStore) HistoryEach(ctx context.Context, visit func(Item) error) error {
	if err := a.ensureHistoryIndex(ctx); err != nil {
		return errors.Wrap(ctx, err, "ensure history index failed")
	}
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		_, walkErr := a.walkHistoryPage(
			ctx,
			tx,
			0,
			0,
			historyPageFullRow,
			func(item Item, _ []byte) error { return visit(item) },
		)
		return walkErr
	})
	if err != nil {
		return errors.Wrap(ctx, err, "history each failed")
	}
	return nil
}
