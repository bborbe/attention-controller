# The live permission invocation

A board answer on a `permission` card may release a prompt in a tab session's pane
only while the hook invocation that raised it is live. This page is the contract the
store, the hook and the board implement. Card `049c338e705754f4fd0f80d533475cf1`
(2026-12-03) is the measurement it exists for: the board accepted `decision: allow`
for a tab-session `git push` prompt at 18:27:56Z, the card was closed `undeliverable`
at 18:30:08Z, and the prompt was still open in the pane 25 minutes later.

## Identify: one live invocation

An invocation is identified by a **claim** the hook writes before it waits:

```
POST /api/1.0/attention/<item_id>/claim
{ "invocation_id": "<uuid>", "producer_id": "<session>",
  "expect_digest": "<sha256>", "ttl_seconds": 560 }
```

- `invocation_id` — a UUID the hook generates at start. **Never** the session id, the
  pane id, or the tool call's text: a replacement prompt in the same session or pane
  shares all three, so any of them would let a stale answer reach a new prompt.
- `item_id` — the one card `selectItem` resolved. The claim binds the invocation to
  that card and to no other.
- `producer_id` — the session the prompt was raised in. Recorded for diagnosis; the
  guard keys on the invocation, not on this.
- `expect_digest` — `pkg.PayloadDigest` of the card's **whole** payload. The answer
  guard compares it with the item's current payload, so a card re-pushed with
  different content under the same item id cannot inherit the claim.
- `ttl_seconds` — how long the claim lives. Optional; the hook sends only
  `invocation_id` and `expect_digest`, so the route's default of 560 s applies
  (`HookDeadline + ResolveGrace + FeedGrace` = 540 s + 10 s + 10 s). Capped at 1 h.
  The claim is released explicitly on every exit path; expiry is the backstop for a
  killed hook.

The store keeps at most one live claim per item. A second claim on the same item is
refused with `409` — two hooks cannot answer one prompt.

## Admit: a board answer for a live invocation

`POST /api/1.0/attention/<id>/answer` with `decision: allow|deny` is bound to a live
claim whenever one exists: the store derives `resolved_by = "invocation:" +
invocation_id` — never from the caller — and stamps `answered_at` in the same write.
The claim also records the card's payload digest, and the guard compares it with the
item's current payload: a card re-pushed with different content under the same item id
cannot inherit the claim.

Four refusals, all `409` with nothing recorded:

- a supplied `resolved_by` that does not equal the live claim's resolver;
- an `invocation:`-prefixed `resolved_by` when **no** claim is live (a hook that has
  already given up, or a click queued for a prompt that has been replaced);
- a live claim whose `expect_digest` does not match the item's current payload;
- a board-shaped answer (no resolver, no invocation id) on an **interactive** card
  with no live claim — there is no channel the board can deliver through, so the
  refusal names the pane.

The board's `can_release` and the store's admission are the SAME condition
(`pkg.Item.AnswerDeliverableByBoard`): an open, unanswered `permission` card is
answerable on the board when a live claim holds it **or** when the card's producer
has no pane channel of its own. `worker_mode` (stamped at push time from the
wrapper's own session mode) supplies the second half:

- `headless` — no pane; the wrapper owns its stdin, so a claimless answer is its
  only route. The board renders Allow/Deny with no invocation id.
- `interactive` — a pane and an operator; a claimless answer is refused, and the
  board renders "answer in the pane" with the jump link.
- absent (legacy, created before `worker_mode` existed) — admitted and counted
  rather than stranded, and rendered as answerable, so a pre-existing headless card
  is not dead-ended at deploy time.

**An arm that is not the board reads the invocation from the item.** The board is
not the only surface that answers a `permission` card: a manager woken on a parked
gate answers through `attention-answer.py`, which has no board row to read. The
single-item read (`GET /api/1.0/attention/<id>`) therefore carries the live claim
as `can_release` + `invocation_id`, and that arm sends the id as `invocation_id`
in the answer body. The store derives `resolved_by` from it exactly as it does for
the board. Posting the answering session as `resolved_by` instead is the first
refusal above — measured 2026-12-06 on 102 of 110 woken tier-manager gates, every
one of which then closed unanswered, and a closed permission gate is a deny to the
worker that raised it.

## Settle: who writes what, on what evidence

1. The hook reads the item, sees `answered` with a `resolved_by` naming **its own**
   `invocation_id`, and writes the decision to stdout. Stdout is the release; it
   happens exactly once.
2. The hook then records exactly one `delivered` attempt and exits.
3. The store settles the card to `answered` on that attempt.
4. If the attempt write fails after stdout, the card stays held; once no claim is live
   and the answer is past `AttentionDeliveryBound`, `closeOverdueHeld`
   (`pkg/attention-watcher-job.go`) settles it to `answered` carrying a `failed`
   marker. There is no second delivery and no pane typing.

## Invariants the tests assert

- An answer whose `answered_at` predates this invocation's `started_at` is refused:
  a replacement prompt (same session, same pane, identical tool input) never inherits
  it.
- A claim that expired before the answer, or between the answer and the hook's read,
  delivers nothing.
- Pane typing is not a delivery path for any permission answer — not while the hook
  is live, not after it expired, not after the human answered in the pane.
- A failed `delivered` receipt after stdout changes nothing about the release and is
  recorded, never retried.
- The board renders Allow/Deny exactly where the store admits an answer: a live
  claim, or a headless/legacy card. An interactive card with no live claim renders
  the pane instruction and its jump link, and the store refuses a board-shaped
  decision for it.

## Why the claim and not the item's state

The store cannot infer liveness from a card: an answered-but-held card looks the same
whether a hook is waiting on it or the hook died an hour ago. Binding the answer to a
claim is what makes "the board released this prompt" a statement about an invocation
rather than about a record — the distinction the 2026-12-03 measurement turned on.
