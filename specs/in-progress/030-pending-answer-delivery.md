---
status: approved
approved: "2026-12-21T20:58:22Z"
branch: dark-factory/pending-answer-delivery
---

## Summary

- The attention store becomes the durable inbox for the operator's answer: answering a card writes the answer and a pending-delivery record keyed by the producer session in one store transaction, and the store can list pending answers by producer session.
- An accepted answer is never erased by a failed delivery attempt: for every recoverable blocker — session busy, detached, exited, operator-held, wrapper unreachable — the active answer stays on the item past the delivery bound instead of reopening the card and clearing `answer`.
- Delivery is re-attempted on the blocker's own state change (session idle, resume/register, dtach attach, hold release, retry, controller startup, wrapper recovery), with the periodic sweep as recovery; a waiting state does not spend the failure-attempt budget.
- Answer expiry and delivery expiry are separate deadlines, and the existing failed backlog is reconciled before any bulk redelivery so an answer a session already read by polling is not replayed.

## Problem

Measured 2026-12-20 22:25 via `GET http://localhost:18080/api/1.0/attention/board`: 44 of 67 answered items carried `board.delivery_status: failed`; the fleet had 70 live sessions and 29 WezTerm panes, and 30 of 44 idle sessions had no pane at all. Re-measured 2026-12-21 21:30: 24 of 55 answered items carry `board.delivery_status: failed` (23 delivered, 5 completed, 3 not_deliverable). Phase A (commit `7292eef2`) landed the first half of the recovery — a busy, detached, exited or resumable pane-less headless failure keeps the active answer past the delivery bound — but the store still has no producer-indexed pending-delivery record, delivery is ticker-only, the recoverable-blocker predicate still keys on four reason substrings so a `failed` report outside that list reopens and clears the answer, answer expiry is a single clock with no separate delivery deadline, and the existing failed backlog has no reconciliation before redelivery.

## Current State

Verified against the branch base on 2026-12-21 (line anchors drift as the tree moves; the symbol names are the stable references):

- `pkg/attention-watcher-job.go:384` guards the reopen with `if reopenableReport(report) && !recoverableBlocker(report) {`; `:629` `parkReleased` keys a no-pane park on `SessionPane(...).Found`; `:242` `ticker := time.NewTicker(j.interval)` is the only trigger; `:1208` `recoverableBlocker` accepts a `retrying` status plus four reason substrings (`no pane on `, `has no live process with a tty`, `ended its turn and its process exited`, `is pane-less and its process exited`).
- `pkg/attention-store-reopen.go:196` `item.AnsweredAt = nil` and `:200` `item.Answer = nil` clear the active answer on reopen.
- `pkg/attention-store-impl.go:1520` `a.putItem(ctx, tx, *item)` is the answer write inside the answer transaction.
- `pkg/attention-store-attempt.go:716` `ParkDelivery(ctx, DeliveryPark)`, `:81` `RecordAttemptForAnswer`, `pkg/attention-watcher-job.go:259` `DeliverOnce`, `pkg/headless-answer.go:366` `d.wrapper.DeliverMessage(...)`.
- `pkg/delivery-attempt.go` stores the attempt outcomes `delivered`, `failed`, `held`, `retried`, `expired`; `accepted` is a sub-record. `expired` means an arm found the park its answer belonged to already gone — it is not a delivery deadline and this spec does not reuse it.
- `pkg/attnlog/store.go:106` `answerMarker` / `.answer.json` serves close attribution only.
- `docs/attention-item-timeline.md` documents the attempt outcomes and the headless time cap; its headless time-cap paragraph is superseded by this change and is updated in the same change.

## Goal

An accepted answer remains recoverable until it is delivered (the attempt record reads `delivered`), it explicitly expires, or the operator closes the card. A failed transport attempt cannot erase the decision. A returning session finds its pending answers by producer session.

## Non-goals

- The dtach-aware session→pane resolver and the live delivery-target lookup — Phase A, completed.
- Immutable `answer_id`, claim/consume receipts, producer startup/resume drain hooks, the producer pending-answer poll/drain endpoint and wrapper-inbox idempotency — Phase C. This spec writes and reads the pending-delivery record; it adds no producer-facing poll or drain route.
- The board delivery section and the retry endpoint — sibling spec `board-answer-delivery-retry`.
- Redesigning the board UI beyond the sibling spec's delivery section.
- Mechanism-specific permission/command-approval execution rules.
- A separate authoritative per-session inbox file: the attention store is the durable inbox.
- A producer-settable delivery deadline: no push-request field is added; delivery deadlines follow the rule in Desired Behavior 5.
- Transferring a decision to a different session based on similar task names, working directories or session titles.

## Assumptions

- Phase A is landed on `origin/master` (`7292eef2`, `e192bcca`): the `recoverableBlocker` guard, blocker-keyed `parkReleased`, and the busy-composer active-answer test at `pkg/answer-undeliverable-hold_test.go:160`.
- Pending-delivery records and attempt records live in the same BoltDB store and survive a controller restart.
- The existing attempt outcomes `held` (a deliberate hold) and `retried` (an arm tried and could not deliver yet) map to operator hold and busy respectively.
- The session registry / heartbeat store is the liveness source for `session:<id>` and `owner:<id>` (already used by `IsSessionLive`).

## Desired Behavior

1. **The answer and its pending-delivery entry commit together.** When an answer is accepted on a card, the store writes the answer and a durable pending-delivery record keyed by the producer session in one store transaction. The record carries `item_id`, `target_session`, `status: waiting`, `reason_code`, `reason`, `next_attempt_at` and `expires_at`; it is tied to the current answer generation by the answer's `answered_at`. The store can list pending-delivery entries by producer session so a session-start or resume drain can find its pending answers without knowing item ids; the drain hook that calls it is Phase C. An answer that carries nothing to deliver — the existing `watcher:nothing-to-deliver` shapes (`answer.kind: hidden`, or no answer content at all) — writes no pending-delivery entry. If the pending-delivery write fails, the transaction aborts, the item carries no answer, and the caller receives an error — an operator receives a successful answer response only after that transaction commits.
2. **Every recoverable blocker keeps the active answer past the bound.** For each recoverable class — session busy (`retrying`), detached dtach session with no pane, exited process, operator-held, wrapper unreachable — a delivery failure past the delivery bound leaves the item's `state` unchanged and `answer` present: the item is not reopened and `answer` is not cleared. A `failed` report whose reason is outside the recoverable list still follows the existing reopen contract. Parking keys on the blocker, not on process liveness alone.
3. **The producer condition decides the controller action, the stored reason code and the board text.** The mapping is:

   | Producer condition | Controller action | Board presentation | `reason_code` |
   |---|---|---|---|
   | Interactive, idle, verified pane | Deliver immediately | Delivering | `delivering` |
   | Interactive, busy | Wait for turn completion | Waiting for session to become idle | `session_busy` |
   | Composer contains a draft | Preserve the draft and wait | Waiting for composer | `composer_busy` |
   | dtach attached | Resolve through the attached client's TTY | Delivering | `delivering` |
   | dtach detached, process alive | Keep pending and wait for reattachment | Waiting for terminal attachment | `detached` |
   | Interactive process exited | Keep pending for the same session's resume | Waiting for session to resume | `session_exited` |
   | Headless, idle | Enqueue through the wrapper | Accepted, awaiting consumption | `accepted` |
   | Headless, busy | Queue for the next turn boundary | Waiting for current turn | `headless_busy` |
   | Headless, exited and resumable | Resume the same session, then enqueue | Resuming session | `session_resuming` |
   | Operator-held | Suppress automatic delivery and resume | Operator hold | `operator_hold` |
   | Hold status unavailable | Fail closed and retry the check | Cannot verify operator hold | `hold_unverifiable` |
   | Ambiguous or reused TTY | Send nothing | Cannot verify session ownership | `tty_ambiguous` |
   | Wrapper unavailable | Back off and retry | Wrapper unavailable | `wrapper_unavailable` |
   | Submission uncertain | Reconcile before any resend | Delivery confirmation pending | `submission_uncertain` |
   | Answer expired | Stop dispatch, preserve the decision | Expired before delivery | `answer_expired` |

   The board row's `pending_delivery_reason` carries the board presentation string for the record's current `reason_code` (and `pending_delivery_reason_code` the code itself); `delivery_reason` keeps the delivery arm's own words for its last attempt.

4. **Delivery is re-attempted on the blocker's own state change.** Event-driven wakeups fire on: answer committed, session registering or resuming, session becoming idle, dtach client attaching or changing, operator hold released, operator requesting a retry, controller startup, and wrapper recovery. The periodic sweep remains the durable recovery for missed events and restarts. A waiting state (busy, held, detached, exited, wrapper unavailable) does not spend the failure-attempt budget: the attempt counter is unchanged across sweeps while the blocker holds, and a delivery attempt fires on the state transition and on controller restart. Infrastructure failures (wrapper unreachable, an unreadable store) back off with bounded exponential backoff and jitter: base 2 s, doubled per consecutive failure up to a 5-minute cap, with jitter in `[0, base/2]`. Time-based automatic reopening for recoverable transport failures is replaced — an overdue answer keeps its active answer and appears in the board's "ANSWERS AWAITING DELIVERY" section (sibling spec `board-answer-delivery-retry`) while retaining its decision.
5. **Delivery expiry is separate from answer expiry, and zero-send conditions send nothing.** An answer is **time-sensitive** when the item's `answer_mechanism` is `permission` or its `interrupt_class` is `approve` (the `decision` alias included); every other item is an ordinary message (`answer_mechanism: message` with `interrupt_class` `pick` or `ack`). A time-sensitive answer's pending-delivery `expires_at` copies the item's `expires_at` (its strict validity deadline); when that deadline passes before delivery, the pending-delivery record moves to `status: expired_before_delivery` with `reason_code: answer_expired`, no delivery is attempted, the decision stays on the item for audit, and the board text reads "Expired before delivery". An ordinary message's pending-delivery `expires_at` is null and it remains pending past the item's original `expires_at` until delivered or until the operator closes the card (the existing board close path ends the pending-delivery record as `status: cancelled`); answering the card again through the existing answer path records a new answer generation (`answered_at`), which starts a new pending-delivery entry. An ambiguous or reused TTY (`tty_ambiguous`), an unreadable hold state (`hold_unverifiable`), or an expired time-sensitive approval (`answer_expired`) sends nothing and keeps the preserved decision with its named `reason_code`. `expired_before_delivery` is distinct from the attempt-record outcome `expired` (an arm found the park already gone).
6. **The existing failed backlog is reconciled before any bulk redelivery.** The reconciliation report names each backlog item's disposition. A backlog item is **consumed** when the store holds evidence the answer reached its producer — its attempt record's outcome is `delivered`, its `answer_delivery` is `delivered`, or the item was closed by its producer — and is **unconsumed** otherwise; an unconsumed item is redelivered and a consumed one is skipped and never replayed.

## Acceptance Criteria

- [ ] **AC1 (task SC2 — pending-delivery entry commits with the answer):** answering a card writes a pending-delivery entry keyed by producer session in the same transaction as the answer. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='PendingDelivery' -ginkgo.v` exits 0; a store read after answering returns the entry with `item_id`, `target_session`, `status: waiting`; after an injected pending-delivery write failure the store read shows `answer` null and `answered_at` null and the answer call returns an error (negative evidence); an answer with nothing to deliver writes no entry; with the pending-delivery write removed the focused spec fails (falsifiability).
- [ ] **AC2 (task SC1 — recoverable failures keep the active answer):** for each recoverable class — busy, detached, exited, operator-held, wrapper unreachable — a failure driven past the delivery bound leaves the item's `state` unchanged, `answer` present and `failed_answer` nil, and the board row's `delivery_reason` carries the class's board presentation string from Desired Behavior 3. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='Recoverable' -ginkgo.v` exits 0; one spec per class reads the item after the drive and asserts those three fields and the board row reason (the busy class is already asserted at `pkg/answer-undeliverable-hold_test.go:160`); the positive control in the same suite asserts a non-recoverable `failed` report reopens the card (`state: open`, `answer` nil); with the `recoverableBlocker` guard removed the focused spec fails (falsifiability).
- [ ] **AC3 (task SC3 — event-driven re-attempt and no budget spend while waiting):** a waiting state does not spend the failure-attempt budget, and a delivery attempt fires on the blocker's own state change. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='Wakeup' -ginkgo.v` exits 0; a spec asserts the attempt counter read after N sweeps while the blocker holds equals its pre-sweep value (negative evidence); one spec per transition (session idle, resume/register, dtach attach, hold release, retry, controller startup, wrapper recovery) asserts a delivery attempt record is written on the transition with outcome `delivered` where the session is reachable (`retried` where the transition is to another waiting state); a restart spec constructs a fresh watcher over the same store and asserts the pending answer is delivered.
- [ ] **AC4 (task SC4 — end-to-end across a controller restart):** answer a card while its producer session is unreachable, restart the controller, make the session reachable — the original answer is delivered and the attempt record reads `delivered`. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='RestartDelivery' -ginkgo.v` exits 0; the attempt record read after the sequence contains `outcome: delivered`; the delivered answer content equals the original answer and the item's `answered_at` is unchanged.
- [ ] **AC5 (task SC6 — zero-send cases and expiry separation):** an ambiguous or reused TTY, an unreadable hold state and an expired time-sensitive approval each send nothing, keep the preserved decision with the named `reason_code` (`tty_ambiguous`, `hold_unverifiable`, `answer_expired`), and a positive control in the same suite delivers. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='ZeroSend|DeliveryExpiry' -ginkgo.v` exits 0; for each zero-send case the attempt record count is 0 and no send call is recorded (negative evidence) while the item's `answer` is preserved and the pending-delivery record carries the named `reason_code`; the positive control asserts a non-ambiguous live case delivers (attempt record `outcome: delivered`); a spec asserts a `sent_unrecorded` item is not resent (negative evidence: no delivery call) and its attempt record stays `sent_unrecorded`; a spec asserts an ordinary message's pending-delivery entry remains `waiting` after the item's `expires_at` passes, and a time-sensitive approval's entry becomes `expired_before_delivery` with `reason_code: answer_expired` at its `expires_at` with no attempt recorded.
- [ ] **AC6 (task SC7 — backlog reconciliation before bulk redelivery):** the reconciliation report names each backlog item's disposition, and an unconsumed backlog item is redelivered while a consumed one is skipped. Evidence: `go test ./pkg/... -run TestSuite -args -ginkgo.focus='BacklogReconcile' -ginkgo.v` exits 0; the report is written to stdout as one line per item (`item=<id> disposition=<redeliver|skip>`) and lists every fixture item; the unconsumed fixture item is redelivered (an attempt record is written) and the consumed fixture item is skipped (negative evidence: no new attempt record and no delivery call).
- [ ] **Post-Deploy (Rung-2):** the live board and session show the original answer surviving a controller restart and reaching the detached producer's session — evidence: the task's `# Progress` quotes the board record reading `delivered` and the session's received answer from the SC4 sequence; the board footer reports the merged commit.
  - `deploy_check:` `curl -s http://127.0.0.1:18080/ | grep -o 'commit <span class="bi-value">[^<]*' | sed 's/.*>//' | head -1`
  - `deploy_target:` `$(git rev-parse --short=12 HEAD)`
- [ ] `make precommit` exits 0 and `make e2e` exits 0.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit`
- `go test ./pkg/... -run TestSuite -args -ginkgo.focus='PendingDelivery|Recoverable|Wakeup|RestartDelivery|ZeroSend|DeliveryExpiry|BacklogReconcile' -ginkgo.v`
- `make e2e`

No new scenario: the restart path is exercised in Go tests (AC4) and the live sequence by the Post-Deploy AC.

### Operator-executable (runs on the host after PR merge, spec verification ladder)

- Live end-to-end sequence on the Mac board: answer a card while its producer session is detached, restart the controller, reattach the session, and read `GET /api/1.0/attention/<item-id>/attempt` — `status: delivered`, and the session's received answer matches the original answer.

## Constraints

- **Schema discipline.** Implement the schema; do not redefine it. The pending-delivery record, its statuses (`waiting`, `delivered`, `cancelled`, `expired_before_delivery`), its `reason_code` vocabulary (Desired Behavior 3) and its fields are a schema amendment recorded on the `Attention Item Schema` page; the in-repo `docs/attention-item-timeline.md` and `docs/attention-board.md` are updated in the same change and carry the amendment text — the vault-page edit is operator-side after merge.
- **The store exposes a by-session pending read named `ListPendingBySession(target_session)`** — Phase C's drain hook depends on this name.
- **Reuse, do not rebuild.** `pkg/attention-store-attempt.go:716` `ParkDelivery(ctx, DeliveryPark)`, `pkg/attention-store-attempt.go:81` `RecordAttemptForAnswer`, `pkg/attention-watcher-job.go:259` `DeliverOnce`, `pkg/headless-answer.go:366` `d.wrapper.DeliverMessage(...)`, `pkg/attention-store-impl.go:1520` `a.putItem(ctx, tx, *item)` (the answer write transaction).
- **Do not re-implement Phase A.** The `recoverableBlocker` guard at `pkg/attention-watcher-job.go:384` and the blocker-keyed `parkReleased` at `:629` already exist; extend them rather than replacing them.
- **Never clear the active answer for a recoverable blocker**, and never reopen while a pending-delivery record is waiting.
- **The existing attempt-outcome vocabulary** (`delivered`, `failed`, `held`, `retried`, `expired`), `expired`'s park-gone meaning, and the board read shape are unchanged.
- **A superseded answer-bound write is refused** with `ErrAnswerSuperseded` and leaves the refusal trail; it never settles the card.
- **The store is the durable inbox.** No separate authoritative per-session inbox file.
- **Errors and tests.** `github.com/bborbe/errors` only (no `fmt.Errorf`, no bare `return err`); Ginkgo/Gomega; counterfeiter mocks in `mocks/`; store tests against a real in-memory libkv DB, never a mocked `libkv.DB`.
- **`make apply` / deploy are out of scope for prompts**; the release and deploy happen through the repo's normal merge → auto-release → cask/launchd path.

## Failure Modes

| Trigger | Expected behaviour | Recovery | Detection | Reversibility |
|---|---|---|---|---|
| Producer session busy | Answer stays active, board reads "Waiting for session to become idle"; no attempt-budget spend | Re-attempt on the idle transition or the next sweep | Board row delivery reason; attempt record outcome `retried` | Reversible — re-attempt on idle |
| dtach session detached, process alive | Answer stays active, board reads "Waiting for terminal attachment" | Re-attempt on dtach attach | Board row delivery reason | Reversible — re-attempt on attach |
| Producer process exited | Answer stays active, board reads "Waiting for session to resume" | Re-attempt on session resume/register | Board row delivery reason | Reversible — re-attempt on resume |
| Operator hold active | Automatic delivery and resume suppressed, board reads "Operator hold" | Re-attempt when the hold is released | Board row delivery reason | Reversible — re-attempt on release |
| Hold status unreadable | Fail closed, send nothing, board reads "Cannot verify operator hold" | Retry the hold check; never deliver while unreadable | Board row delivery reason | Reversible — retry the check |
| Ambiguous or reused TTY | Send nothing, keep the preserved decision, board reads "Cannot verify session ownership" | Operator resolves the TTY; no automatic send | Board row delivery reason; zero attempt records | Reversible by operator only |
| Wrapper unavailable | Back off with bounded exponential backoff and jitter, board reads "Wrapper unavailable" | Re-attempt on wrapper recovery | Board row delivery reason; backoff log line | Reversible — re-attempt on recovery |
| Submission uncertain (typed, may have submitted) | Mark `sent_unrecorded`, board reads "Delivery confirmation pending"; reconcile before any resend | Reconcile the submission; never auto-resend | `answer_delivery: sent_unrecorded` | Partial — resend only after reconciliation |
| Answer expired (time-sensitive approval or permission gate) | Stop dispatch, preserve the decision, board reads "Expired before delivery" | Re-answer through the existing answer path creates a new generation | Pending-delivery `status: expired_before_delivery`, `reason_code: answer_expired` | Irreversible for that generation; decision kept for audit |
| Pending-delivery write fails in the answer transaction | Transaction aborts, item keeps no answer, caller receives an error | Caller retries the answer | Answer call returns an error; store read shows no answer | Reversible — retry the answer |
| Controller crashes mid-delivery | Pending-delivery record and attempt record survive in BoltDB; restart sweep resumes delivery | Startup sweep delivers or re-parks | Pending-delivery `status: waiting` after restart | Reversible |
| Two concurrent delivery attempts or concurrent poll and push | One consumption wins; a superseded answer-bound attempt write is refused with `ErrAnswerSuperseded` and leaves the refusal trail | The surviving attempt continues; the refused one is recorded, not applied | Refusal trail under `GET /api/1.0/attention/<item-id>/attempt` | Irreversible for the refused write; original answer preserved |
| Clock skew at an expiry deadline | Deadline compares against the store's own clock from the stored instant, never a caller-supplied time | Expired entry preserved for audit; a new answer starts a new generation | Pending-delivery `status: expired_before_delivery` | Irreversible for that generation |
| Pre-existing record missing an optional field | Read tolerates the absent field and treats the record as `waiting` | None needed | Warning log line on read | Reversible |
| Pending-delivery entries accumulate | An entry leaves the pending set when delivered, cancelled or expired | Operator closes a stale card | Store record count by status | Reversible |

## Security / Abuse Cases

| Case | Assessment |
|---|---|
| A crafted target session id redirects an answer | `target_session` is derived from the item's own producer identity and validated as a session id (`SessionID.Validate`); no caller-supplied target is accepted and no decision is transferred to a different session. |
| A hidden answer (`answer.kind: hidden`) is surfaced as deliverable | An answer with nothing to deliver writes no pending-delivery entry; the pending set carries only answers that have content to deliver. |
| A stale pending-delivery entry delivers a superseded answer | The entry is tied to the answer generation by `answered_at`; a delivery attempt for a superseded generation is refused (`ErrAnswerSuperseded`) and leaves the refusal trail. |
| Store growth from accumulated pending-delivery entries | Entries leave the pending set when delivered, cancelled or expired; the read is bounded to the waiting set. |

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Pending-delivery store record and producer-session index written in the answer transaction, the `ListPendingBySession` read, and the atomicity specs | 1 | AC1 | — |
| 2 | Blocker-keyed lifecycle: every recoverable class keeps the active answer past the bound, parking keys on the blocker, the board text per class, no reopen while a pending-delivery entry is waiting | 2, 3 | AC2 | 1 |
| 3 | Event-driven wakeups (answer committed, idle, resume/register, dtach attach, hold release, retry, startup, wrapper recovery) with the periodic sweep as recovery; waiting spends no attempt budget; bounded backoff | 4 | AC3, AC4 | 1, 2 |
| 4 | Delivery expiry separated from answer expiry, zero-send cases with their positive control, and the `docs/attention-item-timeline.md` and `docs/attention-board.md` update | 5 | AC5 | 1, 2 |
| 5 | Failed-backlog reconciliation before bulk redelivery and the regression suite | 6 | AC6 | 1–4 |

## Alternatives

- **A shorter ticker or poll-only delivery** was rejected: a busy, held, detached or exited session waits for its relevant state transition, and a ticker cannot react to the transition without either burning the failure-attempt budget or adding a delay. Event wakeups accelerate delivery while the periodic sweep remains the recovery.
- **A separate per-session inbox file** was rejected: it adds a second authoritative store and crash-recovery problem; the attention store is already the durable record.

## Do-Nothing Option

Leave it. An accepted answer whose delivery attempt fails stays lost: the operator's decision is cleared at the delivery bound for any blocker outside the four `recoverableBlocker` substrings, the returning session has nothing to consume, and the existing failed backlog has no reconciliation before redelivery. The 24 of 55 answered items measured on 2026-12-21 21:30 carry `delivery_status: failed` — each one is an answer the operator gave that may never reach the session that asked.
