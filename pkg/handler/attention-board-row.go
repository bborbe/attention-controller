// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package-level note: this file holds the board's per-card derivations — an item
// plus its resolved provenance and delivery report into the render data the
// board JSON carries (see attention-board-view.go). The React frontend renders
// the card from that JSON; nothing here renders HTML.
package handler

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// boardRow is one item paired with what could be resolved about its origin,
// plus the values derived from the pair. It is the one builder the board JSON
// and the SSE stream's change detection both read, so the two cannot disagree
// about what a card shows.
type boardRow struct {
	Item       pkg.Item
	Provenance pkg.Provenance
	// Risk is the derived risk class: the declared level, raised and never
	// lowered by the production-touching marker (see pkg.RiskOf).
	Risk pkg.Risk
	// BlastRadius is the consequence class's blast-radius statement. Empty for
	// a routine card.
	BlastRadius string
	// DeliveryStatus is the store's DERIVED delivery status for this card's
	// answer. ⚠️ Empty means the read failed, and empty renders no marker — it is
	// deliberately not one of the statuses, so a failed read can never be
	// mistaken for `never_attempted`.
	DeliveryStatus pkg.DeliveryStatus
	// AnsweredAt is when the answer arrived. It is what lets Undeliverable tell an
	// answer that went nowhere from a card nobody has answered yet.
	AnsweredAt *libtime.DateTime
	// DeliveryAttemptedAt is when the attempting arm recorded its outcome. Nil
	// when no attempt record exists — the honest absence, never a zero instant.
	DeliveryAttemptedAt *libtime.DateTime
	// PendingDeliveryStatus is the durable pending-delivery state of this card's
	// answer.
	PendingDeliveryStatus string
	// PendingDeliveryReason is the board presentation text for the waiting
	// reason.
	PendingDeliveryReason string
	// PendingDeliveryReasonCode is the machine reason code behind
	// PendingDeliveryReason.
	PendingDeliveryReasonCode string
	// DeliveryReason is why the last attempt ended as it did, in the arm's own
	// words. Empty when the arm wrote none, which renders no reason line rather
	// than a placeholder.
	DeliveryReason string
	// FailedReason is why a reopened card's answer failed to reach its session,
	// as the delivery arm reported it. Empty unless the card was reopened, so the
	// renderer shows nothing rather than a blank line.
	FailedReason string
	// Jump is the copyable command handing a non-`message` item back to the
	// session that raised it. Empty when no pane resolved, and for a `message`
	// item.
	Jump string
	// JumpURL is the board-relative path that hands this row back to its
	// session. Set for every class. Empty when no pane resolved.
	JumpURL string
	// NoJump explains why this row carries no jump control, and is empty
	// whenever it carries one.
	NoJump string
	// Speak reports whether a tts server is configured.
	Speak bool
	// TaskURL, GoalURL and TopicURL open the item's vault task, the goal that
	// task names first, and the topic page listing that goal. Each is empty when
	// it did not resolve — an unresolvable value is absent, never a stand-in.
	TaskURL  string
	GoalURL  string
	TopicURL string
	// SubjectName and SubjectHref are the card's About line — what the card is
	// ABOUT, which for a manager's blocker card is a row it does not own. Both
	// are empty when the item declares no subject, when the named page no longer
	// exists, or when it names another vault; a link already carried by the
	// provenance line is dropped there rather than shown twice.
	SubjectName string
	SubjectHref string
	// Claim is the live hook invocation holding this card, or nil when no
	// invocation is waiting. It is what lets the board offer a decision only
	// where the decision can actually be released.
	Claim *pkg.Claim
	// Record is the record-derived part of a card served from the session
	// record: the question channel, the question kind and the projected
	// activity. Nil for a card that is not record-derived.
	Record *recordCardInfo
}

// CanRelease reports whether the board may offer a decision for this row: an
// open, unanswered `permission` card the board can actually deliver.
//
// ⚠️ The AnsweredAt guard is load-bearing. A HELD card (open, answered_at set,
// delivery not yet observed) already carries its verdict; offering a second
// decision there would overwrite a binding the asking prompt is still waiting on.
//
// The claimless half is delegated to pkg.Item.AnswerDeliverableByBoard so the
// page's control and the store's admission cannot disagree: a live claim can
// release a tab prompt, a headless (or legacy) card has the wrapper's stdin as its
// only channel, and an interactive card with no live claim has neither — only its
// pane can release it.
//
// ⚠️ A LEGACY card carries no `worker_mode`, so "the store admits it" is not the
// same as "the board can release it". Whether a pane was RECORDED is the signal,
// not whether it resolved: a card with a recorded pane was raised in a tab
// session and, with no live invocation, only the pane can release it (card
// 049c338e's shape) — including a recorded-but-unroutable pane, where the listing
// proved the pane is not this session's. Only a card with NO recorded pane is a
// headless prompt whose claimless answer is its only channel (92d1eda6's shape).
// A declared mode needs no guess.
//
// ⚠️ The narrowing applies ONLY when no claim is live: a live invocation can
// deliver a legacy card's answer whatever pane was recorded, so hiding the
// control there would refuse a decision the hook would actually release. The
// board is deliberately STRICTER than the store only in the claimless case, never
// looser anywhere: it never offers a control the store would refuse, and it never
// withholds one the hook would deliver.
func (r boardRow) CanRelease() bool {
	if !r.Item.AnswerDeliverableByBoard(r.Claim != nil) {
		return false
	}
	if r.Item.IsLegacyWorkerMode() && r.Claim == nil && r.Provenance.PaneRecorded {
		return false
	}
	return true
}

// Undeliverable reports whether this card's answer failed to reach the asking
// session.
//
// ⚠️ `failed` and `never_attempted` mark; `delivered`, `held` and
// `pre_trail_unknown` do not — see docs/attention-item-timeline.md. The
// AnsweredAt == nil guard is load-bearing: Delivery() derives never_attempted
// for an unanswered item too, so a predicate on the status alone would mark
// every open card.
func (r boardRow) Undeliverable() bool {
	// ⚠️ A REOPENED card is `open` with no answered_at, but its answer DID fail to
	// arrive — AnswerDelivery carries that fact. Without this branch the reopened
	// row would hide the failure marker exactly when the operator most needs to
	// see why their answer did not land.
	//
	// ⚠️ FailedClosedAnswerDelivery is included defensively: the board read
	// (classifyForRead / ReadBoard) excludes closed cards today, so a closed
	// failed_closed row is not rendered on the live board — but any surface that
	// does render a closed row (history, a future read widening) must still
	// mark the lost answer. Pinned by the handler spec, not a visible badge
	// state.
	if r.Item.AnswerDelivery == pkg.FailedReturnedAnswerDelivery ||
		r.Item.AnswerDelivery == pkg.FailedClosedAnswerDelivery {
		return true
	}
	if r.AnsweredAt == nil {
		return false
	}
	// ⚠️ A command-approval card's answer is consumed by the approve-run helper
	// or its executor, never delivered by a watcher arm, so `never_attempted` is
	// its normal state until a consumer records an outcome — not a lost answer.
	// Marking it undeliverable would paint the red failure badge on a healthy
	// held card (approved, waiting for the executor) or a settled declined /
	// hidden / skipped one. An executor-recorded `failed` outcome is a real
	// failure and keeps its marker.
	if pkg.IsCommandApprovalCard(r.Item) {
		return r.DeliveryStatus == pkg.FailedStatus
	}
	return r.DeliveryStatus == pkg.FailedStatus ||
		r.DeliveryStatus == pkg.NeverAttemptedStatus
}

// newBoardRow pairs an item with what could be resolved about its origin and
// derives the values the board JSON carries.
//
// vaultName is the vault's own name, derived once per request by
// vaultNameFromDir. delivery is the store's delivery report for this item, read
// by the caller for the whole board in one transaction; nil when that read
// failed, which renders no delivery stage and no outcome line. claim is the
// item's live hook invocation, or nil when none is waiting.
func newBoardRow(
	ctx context.Context,
	item pkg.Item,
	provenance pkg.Provenance,
	delivery *pkg.DeliveryReport,
	pending *pkg.PendingDelivery,
	claim *pkg.Claim,
	speak bool,
	vaultName string,
	lookup SubjectPageLookup,
	pages *pkg.SessionPageIndex,
) boardRow {
	return newBoardRowWithRecord(
		ctx,
		item,
		provenance,
		delivery,
		pending,
		claim,
		nil,
		speak,
		vaultName,
		lookup,
		pages,
	)
}

// newBoardRowWithRecord is newBoardRow with the record-derived card info.
func newBoardRowWithRecord(
	ctx context.Context,
	item pkg.Item,
	provenance pkg.Provenance,
	delivery *pkg.DeliveryReport,
	pending *pkg.PendingDelivery,
	claim *pkg.Claim,
	record *recordCardInfo,
	speak bool,
	vaultName string,
	lookup SubjectPageLookup,
	pages *pkg.SessionPageIndex,
) boardRow {
	subjectName, subjectPath := resolveSubject(ctx, vaultName, lookup, item)
	return newBoardRowWithSubject(
		item,
		provenance,
		delivery,
		pending,
		claim,
		record,
		speak,
		vaultName,
		subjectName,
		subjectPath,
		pages,
	)
}

// newBoardRowWithSubject is newBoardRow with the subject page already resolved.
//
// ⚠️ The board read cache resolves the subject once to build the row's input
// and hands the SAME answer here on a miss, so the row a read renders and the
// input it is cached under always come from one lookup. Calling newBoardRow
// from that path instead would look the subject up twice and could cache a row
// under a different answer than it rendered with if the lookup flipped between
// the two calls.
func newBoardRowWithSubject(
	item pkg.Item,
	provenance pkg.Provenance,
	delivery *pkg.DeliveryReport,
	pending *pkg.PendingDelivery,
	claim *pkg.Claim,
	record *recordCardInfo,
	speak bool,
	vaultName string,
	subjectName string,
	subjectPath string,
	pages *pkg.SessionPageIndex,
) boardRow {
	// A session that anchors no task may still manage a goal or topic page, and
	// that page is the only body of work its card can name. The task lookup
	// missed, so the join is made here instead — once per row, against an index
	// the caller built once per request.
	provenance = withManagerPage(provenance, item, pages)
	// Each distinct navigation value renders once: a subject already on the
	// About line is dropped from the provenance line rather than repeated.
	if subjectPath != "" {
		if provenance.TaskPath == subjectPath {
			provenance.TaskName, provenance.TaskPath = "", ""
		}
		if provenance.GoalPath == subjectPath {
			provenance.GoalName, provenance.GoalPath = "", ""
		}
		if provenance.TopicPath == subjectPath {
			provenance.TopicName, provenance.TopicPath = "", ""
		}
	}
	row := boardRow{
		Item:        item,
		Provenance:  provenance,
		Jump:        jumpCommand(item, provenance),
		JumpURL:     jumpURL(item, provenance),
		NoJump:      noJumpReason(item, provenance),
		Speak:       speak,
		TaskURL:     vaultFileURL(vaultName, provenance.TaskPath),
		GoalURL:     vaultFileURL(vaultName, provenance.GoalPath),
		TopicURL:    vaultFileURL(vaultName, provenance.TopicPath),
		SubjectName: subjectName,
		SubjectHref: vaultFileURL(vaultName, subjectPath),
		AnsweredAt:  item.AnsweredAt,
		Risk:        pkg.RiskOf(item, provenance.ProductionTouching),
		BlastRadius: pkg.BlastRadiusOf(item),
		Claim:       claim,
		Record:      record,
	}
	if delivery != nil {
		row.DeliveryStatus = delivery.Status
		row.DeliveryAttemptedAt = delivery.AttemptedAt
		row.DeliveryReason = delivery.Reason
	}
	if pending != nil {
		row.PendingDeliveryStatus = string(pending.Status)
		row.PendingDeliveryReason = pending.ReasonCode.BoardText()
		row.PendingDeliveryReasonCode = string(pending.ReasonCode)
	}
	if item.FailedAnswer != nil {
		row.FailedReason = item.FailedAnswer.Reason
	}
	// Each distinct navigation value renders once: a session name equal to the
	// task title is cleared, because the task link already carries it.
	row.Provenance.SessionName = navigationSessionName(row.Provenance)
	return row
}

// withManagerPage fills a manager's goal or topic from the page whose
// `claude_session_id` names its session, when that session anchors no task.
//
// ⚠️ Three guards, each load-bearing. No index (no configured vault) resolves
// nothing. A row that already resolved a TASK keeps the task's own goal and
// topic — a task's `goals:` list is the authoritative parent, and a page stamp
// must never override it. And an `owner:` liveness ref is skipped outright: it
// names the session the ANSWER belongs to, so joining it would stamp a manager's
// body of work onto a card about somebody else's.
func withManagerPage(
	provenance pkg.Provenance,
	item pkg.Item,
	pages *pkg.SessionPageIndex,
) pkg.Provenance {
	if pages == nil || provenance.TaskPath != "" || pkg.OwnerRef(item) {
		return provenance
	}
	goalName, goalPath, topicName, topicPath := pages.LookupPaths(pkg.SessionIDOf(item))
	provenance.GoalName = goalName
	provenance.GoalPath = goalPath
	provenance.TopicName = topicName
	provenance.TopicPath = topicPath
	return provenance
}

// subjectDirs maps a subject kind to the vault directory its pages live in.
var subjectDirs = map[pkg.SubjectKind]string{
	pkg.SubjectTask:  "25 Tasks",
	pkg.SubjectGoal:  "24 Goals",
	pkg.SubjectTopic: "23 Topics",
}

// SubjectPageLookup reports whether a page exists in the vault, through
// vault-api. It is the one read the board's subject link needs; the handler
// never opens the vault directory itself.
type SubjectPageLookup interface {
	PageExists(ctx context.Context, vault, path string) (bool, error)
}

// resolveSubject turns a card's declared subject into the page it names, or
// into nothing at all.
//
// ⚠️ The existence check is what makes a stored NAME safe to render. A page
// renamed or deleted since the push resolves to no link — silence 7's
// absent-not-stand-in rule — so the stored value can never produce a wrong or
// dangling `obsidian://` href. ⚠️ A subject naming a vault other than the
// configured one also resolves nothing: the board can only open what it can
// reach. A failed lookup fails closed (no link) rather than rendering a link
// that may not exist.
func resolveSubject(
	ctx context.Context,
	vaultName string,
	lookup SubjectPageLookup,
	item pkg.Item,
) (name string, path string) {
	if item.Subject == nil || lookup == nil || vaultName == "" {
		return "", ""
	}
	if item.Subject.Vault != vaultName {
		return "", ""
	}
	dir, ok := subjectDirs[item.Subject.Kind]
	if !ok {
		return "", ""
	}
	pagePath := dir + "/" + item.Subject.Name + ".md"
	exists, err := lookup.PageExists(ctx, vaultName, pagePath)
	if err != nil {
		glog.V(2).Infof("subject page lookup %s failed: %v", pagePath, err)
		return "", ""
	}
	if !exists {
		return "", ""
	}
	return item.Subject.Name, pagePath
}

// recordClient renders the recorded answering client — user agent, then the
// peer address, then a forwarded address in its own parenthetical because it is
// a caller declaration. Empty when the store recorded nothing about the client.
func recordClient(item pkg.Item) string {
	client := item.AnsweredClient
	if client == nil {
		return ""
	}
	parts := make([]string, 0, 2)
	if client.UserAgent != "" {
		parts = append(parts, client.UserAgent)
	}
	if client.RemoteAddr != "" {
		parts = append(parts, "@ "+client.RemoteAddr)
	}
	rendered := strings.TrimSpace(strings.Join(parts, " "))
	if client.ForwardedFor != "" {
		if rendered == "" {
			rendered = "forwarded_for: " + client.ForwardedFor
		} else {
			rendered += " (forwarded_for: " + client.ForwardedFor + ")"
		}
	}
	return rendered
}

// vaultNameFromDir returns the vault's own name — the name an Obsidian URL
// addresses — from the configured vault directory.
//
// Empty in, empty out. ⚠️ The guard is load-bearing: filepath.Base("") is ".",
// so a host with no configured vault would otherwise emit
// `obsidian://open?vault=.` links.
func vaultNameFromDir(vaultDir string) string {
	if vaultDir == "" {
		return ""
	}
	return filepath.Base(vaultDir)
}

// obsidianQueryValue escapes one half of an `obsidian://open` query value.
//
// ⚠️ url.QueryEscape with `+` put back to `%20`: Obsidian does not decode `+`
// ([[Deep Link URL Schemes]]). Not url.PathEscape, which leaves `&`, `=` and `+`
// unescaped, so a task named `R&D notes` would open the wrong file.
func obsidianQueryValue(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// vaultFileURL builds `obsidian://open?vault=<vault>&file=<path>` for a vault
// file, both halves escaped and a trailing `.md` dropped. It serves the task,
// goal and topic links alike, so there is one escaper rather than three. Empty
// when either half is empty, so no dangling link is ever produced.
func vaultFileURL(vaultName string, path string) string {
	if vaultName == "" || path == "" {
		return ""
	}
	return "obsidian://open?vault=" + obsidianQueryValue(vaultName) +
		"&file=" + obsidianQueryValue(strings.TrimSuffix(path, ".md"))
}

// jumpPane is the pane a row's control targets. A validated pane wins outright;
// RecordedPane is consulted only when the listing could not be read, and the
// board then marks it unvalidated.
func jumpPane(provenance pkg.Provenance) string {
	if provenance.Pane != "" {
		return provenance.Pane
	}
	if provenance.PaneListingUnreadable {
		return provenance.RecordedPane
	}
	return ""
}

// jumpCommand renders the copyable `/supervisor:jump <pane>` handover for an
// item the board must not answer. Empty for a `message` item and when no pane
// resolved.
func jumpCommand(item pkg.Item, provenance pkg.Provenance) string {
	if item.AnswerMechanism == pkg.MessageAnswerMechanism {
		return ""
	}
	pane := jumpPane(provenance)
	if pane == "" {
		return ""
	}
	return "/supervisor:jump " + pane
}

// jumpURL is the board-relative path the Jump button calls; the board performs
// the jump in-process, so no fleet-jump token reaches the browser. Empty when
// neither a pane nor a session to jump to by id resolved.
func jumpURL(item pkg.Item, provenance pkg.Provenance) string {
	if jumpPane(provenance) == "" && provenance.JumpSessionID == "" {
		return ""
	}
	return "/jump/" + string(item.ItemID)
}

// noJumpReason explains why a row carries no jump control. Empty whenever the
// row carries one; it asks jumpCommand and jumpURL themselves so the
// explanation cannot drift from the control. It names no pane, host or cwd.
func noJumpReason(item pkg.Item, provenance pkg.Provenance) string {
	if jumpCommand(item, provenance) != "" || jumpURL(item, provenance) != "" {
		return ""
	}
	if provenance.PaneRecorded {
		return "The pane recorded for this item does not resolve to this session."
	}
	return "No pane was recorded for this item, so there is no session to jump to."
}

// navigationSessionName is the registry session name, except when it repeats
// the task title the task link already carries, in which case it is empty.
//
// ⚠️ Compared glyph-stripped: the registry name may carry Claude Code's leading
// status glyph (`⚙ …`) while the task title never does. The value returned is
// the registry name as given.
func navigationSessionName(provenance pkg.Provenance) string {
	if pkg.StripStatusGlyph(provenance.SessionName) == pkg.StripStatusGlyph(provenance.TaskName) {
		return ""
	}
	return provenance.SessionName
}

// deliveryReportsOf reads every card's delivery report in ONE transaction, and
// answers an empty map when the read fails.
//
// ⚠️ One read for the whole board, not one per row (measured 2026-11-16: ~2700
// read transactions a second per-row). The failure is swallowed deliberately:
// the report decorates a card already on the board, so a failed read degrades
// the delivery stage to absent rather than failing the whole read.
func deliveryReportsOf(
	ctx context.Context,
	store pkg.AttentionStore,
	items pkg.Items,
) map[pkg.ItemID]*pkg.DeliveryReport {
	reports, err := store.DeliveryReports(ctx, items)
	if err != nil || reports == nil {
		return map[pkg.ItemID]*pkg.DeliveryReport{}
	}
	return reports
}

// pendingDeliveriesOf reads every card's pending-delivery record in ONE
// transaction, and answers an empty map when the read fails.
//
// ⚠️ One read for the whole board, never one read per row (the per-row form
// measured ~2700 read transactions a second per board read). A failed read
// degrades the pending fields to absent rather than failing the board.
func pendingDeliveriesOf(
	ctx context.Context,
	store pkg.AttentionStore,
	items pkg.Items,
) map[pkg.ItemID]*pkg.PendingDelivery {
	pending, err := store.PendingDeliveriesFor(ctx, items)
	if err != nil || pending == nil {
		return map[pkg.ItemID]*pkg.PendingDelivery{}
	}
	return pending
}
