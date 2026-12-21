// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"sort"

	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

// sortBoardItems orders the board's population by arrival, ascending: the oldest
// card first, the newest last.
//
// ⚠️ The key is (FirstSeenAt, ItemID), NOT CreatedAt. CreatedAt is rewritten on
// every duplicate re-push (updateExistingIfLive), so ordering by it would move a
// card each time its producer re-asked — the jump this ordering exists to remove.
// FirstSeenAt is first-write-wins, so a card's place is fixed when it first
// arrives.
//
// ⚠️ The ItemID tie-break is load-bearing rather than decoration: a batch push
// writes several items inside one transaction and they can share a nanosecond, so
// FirstSeenAt alone is not a total order and two rows could swap between reads.
//
// ⚠️ A nil FirstSeenAt is a row written before the field existed and never
// re-pushed since; it falls back to CreatedAt, the best evidence that row has. It
// is deliberately NOT zero-filled: a zero time would sort every legacy row ahead
// of cards that genuinely arrived first.
//
// The order is neutral between classes — arrival carries no interrupt class, risk
// or producer — which is the condition [[Attention Item Schema]] § The stack does
// not rank puts on any ordering the board adopts.
func sortBoardItems(items pkg.Items) {
	sort.SliceStable(items, func(i, j int) bool {
		left := boardArrivalOf(&items[i]).Time()
		right := boardArrivalOf(&items[j]).Time()
		if !left.Equal(right) {
			return left.Before(right)
		}
		return items[i].ItemID < items[j].ItemID
	})
}

// boardArrivalOf returns the instant a card arrived, for ordering purposes.
func boardArrivalOf(item *pkg.Item) libtime.DateTime {
	if item.FirstSeenAt != nil {
		return *item.FirstSeenAt
	}
	return item.CreatedAt
}

// boardItemsOf pairs every item with the render data the board shows for it.
//
// ⚠️ It builds each entry from newBoardRow — the same builder the SSE stream's
// change detection reads — so the board JSON and the stream derive the jump
// target, the navigation line, the uncovered marker and the timeline through one
// builder rather than two copies.
//
// Provenance and the delivery reports are resolved for the whole board at once:
// the host-wide reads behind them happen once per request, never once per row.
func boardItemsOf(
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
	// ⚠️ Row C — the operator's board renders only items targeted at the operator.
	// A manager-targeted item renders on that manager's gate feed, never here;
	// an item with no target reads as operator (the fail-open default).
	items = operatorTargetedItems(items)
	// Ordered before any row is built, so the JSON board and the page agree on
	// one sequence. See sortBoardItems for why the key is not CreatedAt.
	sortBoardItems(items)
	provenances := provenance.Resolve(ctx, items)
	reports := deliveryReportsOf(ctx, store, items)
	claimsByItem := liveClaimsOf(ctx, claims, items)
	result := make([]pkg.BoardItem, 0, len(items))
	for _, item := range items {
		row := newBoardRow(
			ctx,
			item,
			provenances[item.ItemID],
			reports[item.ItemID],
			claimsByItem[item.ItemID],
			speakEnabled,
			vaultName,
			lookup,
			pages,
		)
		if pending, pendingErr := store.PendingDeliveryFor(ctx, item.ItemID); pendingErr == nil &&
			pending != nil {
			row.PendingDeliveryStatus = string(pending.Status)
			row.PendingDeliveryReason = pending.ReasonCode.BoardText()
			row.PendingDeliveryReasonCode = string(pending.ReasonCode)
		}
		result = append(result, pkg.BoardItem{Item: item, Board: newBoardView(row)})
	}
	return result
}

// liveClaimsOf reads the live claim for every card that could offer a decision,
// and answers an empty map when a read fails.
//
// ⚠️ Only an open, unanswered `permission` card can carry one, so the store is
// asked about those alone — a board of message cards costs no claim reads at
// all. A failed read is swallowed deliberately: the card then renders without a
// decision control, which is the safe direction, because the board must never
// offer a control it cannot honour.
func liveClaimsOf(
	ctx context.Context,
	claims pkg.ClaimStore,
	items pkg.Items,
) map[pkg.ItemID]*pkg.Claim {
	result := make(map[pkg.ItemID]*pkg.Claim, len(items))
	if claims == nil {
		return result
	}
	for _, item := range items {
		if claim := liveClaimFor(ctx, claims, &item); claim != nil {
			result[item.ItemID] = claim
		}
	}
	return result
}

// liveClaimFor answers the live claim for ONE card, on the same predicate the
// board uses: only an open, unanswered `permission` card can carry one, and a
// failed read is a card with no claim rather than an error.
//
// ⚠️ ONE predicate, two callers — the board's render and the single-item read.
// A second spelling would let the two disagree about which cards are
// answerable, and the disagreement would surface as a claim-guard refusal the
// answering arm could not explain.
func liveClaimFor(
	ctx context.Context,
	claims pkg.ClaimStore,
	item *pkg.Item,
) *pkg.Claim {
	if claims == nil || item == nil {
		return nil
	}
	if item.AnswerMechanism != pkg.PermissionAnswerMechanism ||
		item.State != pkg.OpenState ||
		item.AnsweredAt != nil {
		return nil
	}
	claim, err := claims.LiveClaim(ctx, item.ItemID)
	if err != nil {
		return nil
	}
	return claim
}

// operatorTargetedItems keeps only the items the operator's board renders —
// those whose target is the operator (or empty, which reads as operator). A
// manager-targeted item belongs on that manager's gate feed.
func operatorTargetedItems(items pkg.Items) pkg.Items {
	out := make(pkg.Items, 0, len(items))
	for _, item := range items {
		if item.Target.IsOperator() {
			out = append(out, item)
		}
	}
	return out
}

// newBoardView projects a row onto the fields the React card renders.
func newBoardView(row boardRow) pkg.BoardView {
	// The invocation id is carried only when a LIVE claim holds the card. A
	// headless or legacy card can be releasable with no claim at all, and the
	// click then sends no id — the store derives nothing and admits the answer
	// through the claimless path.
	invocationID := ""
	if row.CanRelease() && row.Claim != nil {
		invocationID = row.Claim.InvocationID
	}
	return pkg.BoardView{
		JumpURL:                   row.JumpURL,
		JumpCommand:               row.Jump,
		NoJump:                    row.NoJump,
		Uncovered:                 row.Provenance.Uncovered,
		Provenance:                newBoardProvenance(row),
		Timeline:                  row.Timeline(),
		DeliveryStatus:            string(row.DeliveryStatus),
		DeliveryOutcome:           row.DeliveryOutcome(),
		Undeliverable:             row.Undeliverable(),
		DeliveryReason:            row.DeliveryReason,
		FailedReason:              row.FailedReason,
		PendingDeliveryStatus:     row.PendingDeliveryStatus,
		PendingDeliveryReason:     row.PendingDeliveryReason,
		PendingDeliveryReasonCode: row.PendingDeliveryReasonCode,
		SpeakEnabled:              row.Speak,
		Risk:                      row.Risk,
		BlastRadius:               row.BlastRadius,
		CanRelease:                row.CanRelease(),
		InvocationID:              invocationID,
	}
}

// newBoardProvenance carries the navigation line and the info panel's machine
// identity, with the pane folded into one of three shapes: a
// validated pane, else the recorded pane marked unvalidated when the listing
// was unreadable, else `unroutable` when a pane was recorded at all.
func newBoardProvenance(row boardRow) pkg.BoardProvenance {
	p := row.Provenance
	result := pkg.BoardProvenance{
		TaskName:    p.TaskName,
		TaskHref:    row.TaskURL,
		GoalName:    p.GoalName,
		GoalHref:    row.GoalURL,
		TopicName:   p.TopicName,
		TopicHref:   row.TopicURL,
		SubjectName: row.SubjectName,
		SubjectHref: row.SubjectHref,
		SessionName: p.SessionName,
		Host:        p.Host,
		Cwd:         p.Cwd,
		Tool:        p.Tool,
	}
	switch {
	case p.Pane != "":
		result.Pane = p.Pane
	case p.PaneListingUnreadable:
		result.Pane = p.RecordedPane
		result.PaneUnvalidated = true
	case p.PaneRecorded:
		result.Unroutable = true
	}
	return result
}
