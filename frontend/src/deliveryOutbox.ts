// deliveryOutbox.ts — the board's delivery-outbox badge, derived purely from the
// board read. A card whose answer never reached its asking session (or is still
// being retried) is counted here, so a silent loss becomes a visible count
// instead of a question the operator meets again with no explanation.
//
// Modelled on vault-ui's SyncLevel (vault-ui frontend/src/syncLog.ts):
// none / ok / slow / failed. The amber threshold reuses that file's SLOW_MS.
import type { BoardItem } from "./types";
import { recordedAnswer } from "./itemView";

// A retrying answer older than this turns the badge amber — the same threshold
// vault-ui uses for a write still waiting (syncLog.ts SLOW_MS = 10000).
export const SLOW_MS = 10000;

// OLDER_THAN_MS is the age past which a lost answer is offered to the bulk
// "Clear all older than 24 h" control. Nothing is ever cleared automatically.
export const OLDER_THAN_MS = 24 * 60 * 60 * 1000;

export type DeliveryLevel = "none" | "ok" | "slow" | "failed";

export interface DeliveryEntry {
  itemID: string;
  title: string;
  // The card's delivery status as the badge reports it: `retrying` while an arm
  // is still trying, `failed` once an attempt gave up (or the card reopened).
  status: "retrying" | "failed";
  // Why the last attempt ended as it did, in the arm's own words. Empty when no
  // arm recorded one.
  reason: string;
  // How long the answer has been outstanding, in ms. Null when neither the live
  // answer nor the preserved failed answer carries a time.
  ageMs: number | null;
  // The operator's recorded answer, as text — from the live `answer` /
  // `answers` (or `decision`) of a retrying card, from `failed_answer.value`
  // of a reopened (failed) card, whose live answer fields are cleared. Empty
  // when the card carries no answer.
  answer: string;
}

// statusOf reads the one delivery fact the badge counts. It prefers the derived
// board status and falls back to the stored `answer_delivery` fact: a REOPENED
// card is `open` again, so its derived status can read `never_attempted` after
// the reopen even though its answer DID fail to arrive — `failed_returned` is
// the stored record that survives the reopen (pkg/handler/attention-board-row.go
// Undeliverable, pkg/answer-delivery.go).
function statusOf(item: BoardItem): "retrying" | "failed" | null {
  const derived = item.board?.delivery_status ?? "";
  // The last attempt failed but the answer is still queued for another one, so
  // it is not lost, and the bulk Clear must not cancel that delivery.
  if (derived === "failed" && item.board?.pending_delivery_status === "waiting") return "retrying";
  if (derived === "failed") return "failed";
  if (derived === "retrying") return "retrying";
  if (item.answer_delivery === "failed_returned") return "failed";
  if (item.answer_delivery === "failed_closed") return "failed";
  return null;
}

function answeredAtMs(item: BoardItem): number | null {
  const raw = item.answered_at ?? item.failed_answer?.answered_at;
  if (!raw) return null;
  const ms = new Date(raw).getTime();
  return Number.isFinite(ms) ? ms : null;
}

// deliveryEntries lists every card whose answer is retrying or failed — answered
// or reopened — in the board's own order.
export function deliveryEntries(items: BoardItem[], now: number): DeliveryEntry[] {
  const entries: DeliveryEntry[] = [];
  for (const item of items) {
    const status = statusOf(item);
    if (status === null) continue;
    const at = answeredAtMs(item);
    entries.push({
      itemID: item.item_id,
      title: (item.payload || item.item_id).replace(/\s+/g, " ").trim(),
      status,
      reason:
        item.board?.delivery_reason ||
        item.board?.failed_reason ||
        item.failed_answer?.reason ||
        "",
      ageMs: at === null ? null : Math.max(0, now - at),
      answer: recordedAnswer(item),
    });
  }
  return entries;
}

// oldLostEntries are the entries the bulk "Clear all older than 24 h" control
// may close: lost (failed) answers whose answer is older than 24 h. A retrying
// answer is never touched by the bulk Clear, and an entry with no known age is
// left to its own Clear control.
export function oldLostEntries(entries: DeliveryEntry[]): DeliveryEntry[] {
  return entries.filter(
    (entry) => entry.status === "failed" && entry.ageMs !== null && entry.ageMs > OLDER_THAN_MS,
  );
}

// deliveryLevel mirrors vault-ui's SyncLevel:
//
//	none   — nothing to show (badge hidden)
//	failed — at least one answer failed (red)
//	slow   — an answer has been retrying longer than SLOW_MS (amber)
//	ok     — answers are retrying but none is late yet (neutral)
export function deliveryLevel(entries: DeliveryEntry[]): DeliveryLevel {
  if (entries.length === 0) return "none";
  if (entries.some((e) => e.status === "failed")) return "failed";
  if (entries.some((e) => e.status === "retrying" && (e.ageMs ?? 0) >= SLOW_MS)) return "slow";
  return "ok";
}
