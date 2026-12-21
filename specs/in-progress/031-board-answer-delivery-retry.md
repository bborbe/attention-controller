---
status: approved
approved: "2026-12-21T20:58:22Z"
branch: dark-factory/board-answer-delivery-retry
---

## Summary

- The board shows answered-but-undelivered cards in a visible "ANSWERS AWAITING DELIVERY" section until delivery is resolved: per card — answer saved, the named waiting reason, the session id and a Retry control.
- `POST /api/1.0/attention/<item-id>/retry-delivery` re-evaluates the session and its delivery targets and resets the retry schedule for the current answer generation; it never re-posts the answer and never records a second answer.
- Retry respects operator holds, expiry, existing receipts and uncertain submissions; the original answer and attempt history are preserved.

## Problem

The board hides every answered card from the default queue (`frontend/src/itemView.ts:15` `isStoreHeld` → `hiddenByHideLevel`, `frontend/src/App.tsx:209` `if (hiddenByHideLevel(item, filters.hide)) return false;`), and an undelivered answer is visible only through the header's delivery-outbox badge (`frontend/src/DeliveryBadge.tsx`, `frontend/src/deliveryOutbox.ts`), which lists the card, status, reason and age but offers no per-card action. Measured 2026-12-21 21:30: 24 of 55 answered items carry `board.delivery_status: failed`. The operator cannot see the undelivered answers as a section of the board and cannot retry one.

## Current State

Verified against the branch base on 2026-12-21:

- `pkg/handler/attention-board-view.go:190` `DeliveryReason: row.DeliveryReason`; `frontend/src/DeliveryBadge.tsx:76` renders per-item reasons; `frontend/src/deliveryOutbox.ts` derives the delivery entries from the board read.
- `frontend/src/itemView.ts:15` `isStoreHeld` and `hiddenByHideLevel`; `frontend/src/App.tsx:209` `if (hiddenByHideLevel(item, filters.hide)) return false;`.
- `pkg/board-item.go` `BoardItem` embeds `Item` (so the board read carries `producer_id` and `liveness_ref`) and `BoardView` carries `delivery_status` and `delivery_reason`.
- No `retry-delivery` route exists (`git grep retry-delivery` returns nothing).

## Goal

The operator sees every answer awaiting delivery, why it is waiting and which session it is for, and can retry it from the board without changing the decision.

## Non-goals

- The pending-delivery record, blocker-keyed lifecycle, event-driven wakeups, delivery expiry and backlog reconciliation — sibling spec `pending-answer-delivery`.
- Redesigning the board beyond the delivery section and the retry control.
- Changing the answer endpoint or the answer payload.
- Transferring a decision to a different session.
- A producer-facing poll/drain route (Phase C).

## Assumptions

- The board read (`GET /api/1.0/attention/board`) exposes per-item `board.delivery_status` and `board.delivery_reason` (`pkg/handler/attention-board-view.go:190`) and the item's `producer_id` (`pkg/board-item.go` embeds `Item`).
- The pending-delivery record from the sibling spec is the source of the `waiting` state and the `reason_code`; the board row exposes the pending-delivery status and reason for a waiting answer (a handler addition owned by this spec's prompt 2).
- This spec is blocked on sibling spec `pending-answer-delivery` prompt 1 (the pending-delivery record).

## Desired Behavior

1. **The board renders an "ANSWERS AWAITING DELIVERY" section.** Answered-but-undelivered cards appear in that section until delivery is resolved. Each card shows: answer saved, the named waiting reason, the session id (`producer_id`), and a Retry control. The section renders in the default view (no `hide` parameter) regardless of the answered-card hide filter. The section derives from the board read: the existing `board.delivery_status` / `board.delivery_reason` fields plus the pending-delivery status and reason exposed on the board row by this spec's prompt 2.
2. **The retry endpoint re-evaluates delivery without re-answering.** `POST /api/1.0/attention/<item-id>/retry-delivery` returns `200` with the updated item on success and a non-200 refusal otherwise:
   - **Positive path:** confirm the answer generation is still current, re-evaluate the session and its delivery targets, and reset `next_attempt_at` to now when the previous attempt ended on a recoverable blocker (the sibling spec's recoverable classes) and no `accepted` sub-record or `delivered` attempt record exists for the current answer generation.
   - **Refusals (non-200, record unchanged):** the answer generation is superseded; a receipt (`delivered` / `accepted`) exists; an uncertain submission (`sent_unrecorded`) is recorded; the pending-delivery record's delivery deadline has passed (the item's `expires_at` for a time-sensitive answer, or the pending-delivery `expires_at` when set); an operator hold is active (the sibling spec's hold state / the `held` attempt sub-record); the previous attempt ended on a non-recoverable blocker.
   - **Preservation:** the endpoint never calls the answer endpoint, never writes `answer`, `answered_at` or `decision`, and preserves the original answer and attempt history.
3. **A retry is visible as a delivery attempt.** The retry triggers a delivery attempt on the next transition or sweep: the attempt record's outcome is updated and the attempt count changes; the answer generation (`answer`, `answered_at`) is unchanged and no second answer is recorded.

## Acceptance Criteria

- [ ] **AC1 (task SC5 — retry endpoint):** `POST /api/1.0/attention/<item-id>/retry-delivery` on an answered-but-undelivered item returns HTTP 200 and resets `next_attempt_at` to ≤ now; driving one delivery attempt after the retry writes an attempt record with outcome `delivered` (the answer reaches the session); `answer` and `answered_at` are unchanged and no second answer is recorded. Evidence: `go test ./pkg/handler/... -run TestSuite -args -ginkgo.focus='RetryDelivery' -ginkgo.v` exits 0; the handler test asserts the HTTP 200 response, the store read showing the same `answer` and `answered_at`, `next_attempt_at` ≤ now, and the attempt record written with outcome `delivered` after driving the watcher; refusal specs assert a superseded answer generation, an existing `delivered` attempt record, a `sent_unrecorded` answer, an expired item and an operator-held item each return a non-200 response and leave `answer`, `answered_at` and the attempt record unchanged (negative evidence).
- [ ] **AC2 (task SC5 — board section):** the rendered board shows the answered-but-undelivered card in "ANSWERS AWAITING DELIVERY" with the named reason, session id and Retry in the default view (no `hide` parameter), and the card is not duplicated in the normal queue; clicking Retry POSTs `POST /api/1.0/attention/<item-id>/retry-delivery` (200), the delivery arm writes the attempt record with outcome `delivered` after the watcher tick (carrier matching the stub wrapper), and the answer generation is unchanged with no second answer recorded. Evidence: `cd frontend && npx vitest run` exits 0 with a component test asserting the section renders the card, reason, session id and Retry in the default view; `cd frontend && npx playwright test` exits 0 with a browser test that opens the rendered board in the default view, confirms the card and reason are visible and not duplicated in the normal queue, clicks Retry, asserts the `POST /api/1.0/attention/<item-id>/retry-delivery` request returned 200, and asserts the attempt record outcome is `delivered` written by the delivery arm (carrier matching the stub wrapper) and `answer` / `answered_at` are unchanged.
- [ ] `make precommit` exits 0 and `make e2e` exits 0.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/handler/... -run TestSuite -args -ginkgo.focus='RetryDelivery' -ginkgo.v`
- `cd frontend && npx vitest run && npm run build && npx playwright test`
- `make e2e`

### Operator-executable (runs on the host after PR merge, spec verification ladder)

- None: the rendered board is exercised by the Playwright suite on the fixture board.

## Constraints

- **Reuse the existing board read.** `pkg/handler/attention-board-view.go:190` `DeliveryReason: row.DeliveryReason`; `frontend/src/DeliveryBadge.tsx:76` already renders per-item reasons; `frontend/src/deliveryOutbox.ts` derives delivery entries from the board read.
- **The rendered board is exercised in the default view (no `hide` parameter)** to prove filter-independence; `?hide=none` is only for scratch-board checks.
- **`make types` regenerates `frontend/src/types.ts` from handler structs — never hand-edit it.**
- **Handler layout.** One handler file per endpoint in `pkg/handler/`; factory wiring in `pkg/factory/`; no business logic in the factory.
- **The endpoint never calls the answer endpoint** and never writes `answer`, `answered_at` or `decision`.
- **Errors and tests.** `github.com/bborbe/errors` only; Ginkgo/Gomega; counterfeiter mocks in `mocks/`; store tests against a real in-memory libkv DB.
- **Board verification.** The rendered board is exercised on a scratch port with a temp datadir per `docs/attention-board.md`; never drive a verification browser against the live board.
- **Blocked on sibling spec `pending-answer-delivery` prompt 1** (the pending-delivery record); this spec's prompts run after it.
- **Docs updated in the same change:** `docs/attention-board.md` gains the "ANSWERS AWAITING DELIVERY" section and the `POST /api/1.0/attention/<item-id>/retry-delivery` route; `docs/attention-item-timeline.md` documents the retry semantics beside the attempt outcomes (`delivered`, `accepted`, `sent_unrecorded`).

## Failure Modes

| Trigger | Expected behaviour | Recovery | Detection | Reversibility | Concurrency |
|---|---|---|---|---|---|
| Retry on a superseded answer generation | Refused non-200; original answer and attempt history preserved | Operator reads the non-200 response body and `GET /api/1.0/attention/<item-id>/attempt`; no second answer recorded | Non-200 response | Reversible — re-read the item | A re-answer racing the retry wins; the retry is refused |
| Retry when a `delivered` or `accepted` record exists | Refused non-200; no reset | None needed | Non-200 response | None | — |
| Retry when `sent_unrecorded` is recorded | Refused non-200; reconciliation stays with the existing delivery path | The existing delivery path reconciles the submission; the retry returns non-200 and changes nothing | Non-200 response | Reversible after reconciliation | — |
| Retry on an expired time-sensitive answer | Refused non-200; decision preserved for audit | Answer the card again through the existing answer path (a new `answered_at`) starts a new pending-delivery entry | Non-200 response | Irreversible for that generation | — |
| Retry on an operator-held item | Refused non-200; no reset while the hold is active | Re-attempt when the hold is released | Non-200 response | Reversible — retry after release | A hold released between read and write is re-evaluated on the next request |
| Retry clicked repeatedly | Each reset re-arms at most one attempt; the attempt counter and park rules bound attempts | No action | Attempt counter and park record | Reversible | Two concurrent POSTs reset to the same `next_attempt_at`; one delivery attempt follows |
| Retry racing an in-flight delivery attempt | The in-flight attempt is not interrupted; a delivered record wins | None needed | Attempt record | Reversible | One attempt outcome settles the record |
| Board section cannot read the delivery entries | Section renders empty; no card is hidden from the normal queue | Reload the board | Empty section | Reversible | — |

## Security / Abuse Cases

| Case | Assessment |
|---|---|
| Retry endpoint used to alter the operator's decision | The endpoint cannot alter `answer`, `answered_at` or `decision` and never calls the answer endpoint. |
| Retry used to bypass operator holds | The endpoint re-evaluates the session and delivery targets and refuses while an operator hold is active; a held item is not sent. |
| Retry abuse loops attempts | Reset is allowed only when the previous attempt ended on a recoverable blocker and no receipt exists; the attempt counter and park rules bound repeated attempts. |
| Hidden answer surfaced as deliverable | The delivery section renders only pending-delivery entries for the current answer generation; an answer with nothing to deliver writes no entry. |

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | `POST /api/1.0/attention/<item-id>/retry-delivery` handler, factory wiring and handler specs | 2, 3 | AC1 | sibling spec `pending-answer-delivery` prompt 1 (pending-delivery record) |
| 2 | Board row exposure of the pending-delivery status and reason, the "ANSWERS AWAITING DELIVERY" section with reason, session id and Retry independent of the hide filter, and vitest and Playwright coverage | 1, 3 | AC2 | 1 |

DB3 is shared: prompt 1 owns the handler-triggered delivery attempt; prompt 2 owns the UI click that drives it.

## Alternatives

- **A per-card Retry inside the existing header `DeliveryBadge`** was rejected: the badge is a header summary, not a section the operator can scan; the section gives each undelivered answer its own row with reason, session id and Retry.
- **Automatic redelivery without an operator-triggered retry** was rejected: the delivery lifecycle already re-attempts on the blocker's own state change; the retry control covers the case where the operator wants an immediate attempt without waiting for a transition.

## Do-Nothing Option

Leave it. The operator's only view of an undelivered answer stays the header badge: no per-card reason, no session id and no way to retry from the board — 24 of 55 answered items carried `delivery_status: failed` at the 2026-12-21 21:30 reading.
