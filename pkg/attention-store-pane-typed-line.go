// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strconv"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
)

// RecordTypedLine writes the line about to be typed into the pane.
func (a *attentionStore) RecordTypedLine(
	ctx context.Context,
	pane int,
	line PaneTypedLine,
) error {
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.paneTypedLines.Add(ctx, tx, strconv.Itoa(pane), line)
	})
	if err != nil {
		return errors.Wrap(ctx, err, "record pane typed line failed")
	}
	return nil
}

// TypedLines returns every recorded pane line, keyed by pane.
func (a *attentionStore) TypedLines(ctx context.Context) (map[int]PaneTypedLine, error) {
	result := map[int]PaneTypedLine{}
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.paneTypedLines.Map(
			ctx,
			tx,
			func(ctx context.Context, key string, line PaneTypedLine) error {
				pane, convErr := strconv.Atoi(key)
				if convErr != nil {
					// An unreadable key cannot name a pane; skipping it beats
					// failing every restore because of one stray row.
					return nil
				}
				result[pane] = line
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read pane typed lines failed")
	}
	return result, nil
}

// ClearTypedLine removes the record once that line is proven submitted.
func (a *attentionStore) ClearTypedLine(ctx context.Context, pane int) error {
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.paneTypedLines.Remove(ctx, tx, strconv.Itoa(pane))
	})
	if err != nil {
		return errors.Wrap(ctx, err, "clear pane typed line failed")
	}
	return nil
}
