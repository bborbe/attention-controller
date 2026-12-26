// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"reflect"
	"sync"

	"github.com/bborbe/attention-controller/pkg"
)

// boardRowCache carries rendered board rows from one board read to the next,
// keyed by the inputs each row is derived from, so a repeated read of an
// unchanged board builds no rows.
//
// ⚠️ It mirrors the stream renderer's carry-over (rowInput in
// attention-stream.go): a row is re-derived only when what it derives from
// changed. The board read path builds its rows through the same newBoardRow,
// so an unchanged read reuses the rendered pkg.BoardItem instead of calling
// newBoardRow again — and the regex consequence classification inside it
// (ItemConsequence) runs only when a row actually changes.
//
// ⚠️ The cache stores the INPUT beside the rendered row and compares the two on
// every read. A stale entry can never serve a stale row: an input that differs
// rebuilds the row. That is also why concurrent reads need no lock around the
// build — a race can only cost an extra build, never a wrong answer.
type boardRowCache struct {
	mu   sync.Mutex
	rows map[pkg.ItemID]cachedBoardRow
	// built counts the rows rebuilt since the cache was created. It is the
	// evidence a read of an unchanged board builds none: the specs read it to
	// assert the skip, and no production path depends on it.
	built int
}

// cachedBoardRow is one rendered row and the inputs it was derived from.
type cachedBoardRow struct {
	input boardRowInput
	row   pkg.BoardItem
}

// newBoardRowCache creates an empty cache.
func newBoardRowCache() *boardRowCache {
	return &boardRowCache{rows: map[pkg.ItemID]cachedBoardRow{}}
}

// boardRowInput is everything one row's render data is derived from. Two equal
// inputs produce an identical row, which is what makes carrying a row over
// exact rather than approximate.
//
// ⚠️ It mirrors the stream renderer's rowInput and adds the two inputs that
// newBoardRow resolves internally rather than taking from the caller: the
// resolved subject page (lookup) and the session→page join (pages). Without
// them a subject page that appeared or vanished, or a manager page stamped
// since the last read, would keep a cached row that no longer matches what an
// uncached build renders.
type boardRowInput struct {
	item        pkg.Item
	provenance  pkg.Provenance
	report      *pkg.DeliveryReport
	pending     *pkg.PendingDelivery
	claim       *pkg.Claim
	record      *recordCardInfo
	subjectName string
	subjectPath string
}

// equal reports whether two inputs would render identically.
//
// ⚠️ DeepEqual on the item, not `==`: Item carries slices, so the struct is
// not comparable. The comparison is still far cheaper than the work it
// replaces.
func (r boardRowInput) equal(other boardRowInput) bool {
	return r.provenance == other.provenance &&
		r.subjectName == other.subjectName &&
		r.subjectPath == other.subjectPath &&
		reflect.DeepEqual(r.report, other.report) &&
		reflect.DeepEqual(r.pending, other.pending) &&
		reflect.DeepEqual(r.item, other.item) &&
		reflect.DeepEqual(r.claim, other.claim) &&
		reflect.DeepEqual(r.record, other.record)
}

// newBoardRowInput captures the inputs one row is derived from: the resolved
// provenance with the session→page join applied (what newBoardRow will use),
// the delivery report, the pending-delivery record, the live claim and the
// resolved subject page.
func newBoardRowInput(
	ctx context.Context,
	item pkg.Item,
	provenance pkg.Provenance,
	report *pkg.DeliveryReport,
	pending *pkg.PendingDelivery,
	claim *pkg.Claim,
	record *recordCardInfo,
	vaultName string,
	lookup SubjectPageLookup,
	pages *pkg.SessionPageIndex,
) boardRowInput {
	subjectName, subjectPath := resolveSubject(ctx, vaultName, lookup, item)
	return boardRowInput{
		item:        item,
		provenance:  withManagerPage(provenance, item, pages),
		report:      report,
		pending:     pending,
		claim:       claim,
		record:      record,
		subjectName: subjectName,
		subjectPath: subjectPath,
	}
}

// lookup returns the cached row for itemID when it was derived from input.
func (c *boardRowCache) lookup(itemID pkg.ItemID, input boardRowInput) (pkg.BoardItem, bool) {
	if c == nil {
		return pkg.BoardItem{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.rows[itemID]
	if !ok || !entry.input.equal(input) {
		return pkg.BoardItem{}, false
	}
	return entry.row, true
}

// replace makes rows the cache's whole population, dropping items that have
// left the board so the map stays bounded by the board's own size.
func (c *boardRowCache) replace(rows map[pkg.ItemID]cachedBoardRow) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = rows
}

// itemsOf is boardItemsOf with this cache: a row whose inputs are unchanged is
// carried over instead of being rebuilt.
func (c *boardRowCache) itemsOf(
	ctx context.Context,
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	provenance pkg.ProvenanceResolver,
	items pkg.Items,
	speakEnabled bool,
	vaultName string,
	lookup SubjectPageLookup,
	pages *pkg.SessionPageIndex,
) []pkg.BoardItem {
	return c.itemsOfWithRecords(
		ctx, store, claims, provenance, items, nil, speakEnabled, vaultName, lookup, pages,
	)
}

// itemsOfWithRecords is itemsOf with the record-derived card info per item id.
func (c *boardRowCache) itemsOfWithRecords(
	ctx context.Context,
	store pkg.AttentionStore,
	claims pkg.ClaimStore,
	provenance pkg.ProvenanceResolver,
	items pkg.Items,
	recordCards map[pkg.ItemID]recordCardInfo,
	speakEnabled bool,
	vaultName string,
	lookup SubjectPageLookup,
	pages *pkg.SessionPageIndex,
) []pkg.BoardItem {
	// ⚠️ Row C — the operator's board renders only items targeted at the operator.
	// A manager-targeted item renders on that manager's gate feed, never here;
	// an item with no target reads as operator (the fail-open default).
	items = operatorTargetedItems(items)
	// Ordered before any row is built, so the JSON board and the page agree on
	// one sequence. See sortBoardItems for why the key is not CreatedAt.
	sortBoardItems(items)
	provenances := provenance.Resolve(ctx, items)
	reports := deliveryReportsOf(ctx, store, items)
	pendingByItem := pendingDeliveriesOf(ctx, store, items)
	claimsByItem := liveClaimsOf(ctx, claims, items)
	result := make([]pkg.BoardItem, 0, len(items))
	next := make(map[pkg.ItemID]cachedBoardRow, len(items))
	for _, item := range items {
		var record *recordCardInfo
		if info, ok := recordCards[item.ItemID]; ok {
			cardInfo := info
			record = &cardInfo
		}
		input := newBoardRowInput(
			ctx,
			item,
			provenances[item.ItemID],
			reports[item.ItemID],
			pendingByItem[item.ItemID],
			claimsByItem[item.ItemID],
			record,
			vaultName,
			lookup,
			pages,
		)
		if cached, ok := c.lookup(item.ItemID, input); ok {
			result = append(result, cached)
			next[item.ItemID] = cachedBoardRow{input: input, row: cached}
			continue
		}
		row := newBoardRowWithSubject(
			item,
			provenances[item.ItemID],
			reports[item.ItemID],
			pendingByItem[item.ItemID],
			claimsByItem[item.ItemID],
			record,
			speakEnabled,
			vaultName,
			input.subjectName,
			input.subjectPath,
			pages,
		)
		entry := pkg.BoardItem{Item: item, Board: newBoardView(row)}
		result = append(result, entry)
		next[item.ItemID] = cachedBoardRow{input: input, row: entry}
		c.recordBuild()
	}
	c.replace(next)
	return result
}

// recordBuild counts one rebuilt row.
func (c *boardRowCache) recordBuild() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.built++
}

// builtRows returns how many rows this cache has rebuilt since it was created.
func (c *boardRowCache) builtRows() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.built
}
