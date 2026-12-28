# The attention card timeline

This page is the in-repo copy of the contract that governs the per-stage timeline rendered in a card's info panel. Its source is the vault page **`Attention Item Schema`** — § Fields (`asked_at`, `displayed_at`), § The card timeline and § Delivery attempts. **Implement this contract; do not redefine it.** If this page and the vault page disagree, the vault page wins and the disagreement is a finding to report, not a choice to make in code.

## Seven stages, and where each comes from

A card's timeline is not one record — five stages are stored fields, and the remaining two are derived from the attempt record. A renderer that invents a stage this page does not define is redefining the schema.

| Stage | Source |
|---|---|
| asked | `asked_at` (producer) |
| created | `created_at` (store) |
| displayed | `displayed_at` (store) |
| answered | `answered_at` (store) |
| delivered | derived from the attempt record — see § Delivery attempts |
| gate released | derived from the attempt record: an `outcome: delivered` attempt at `attempted_at`. There is no field, because the release **is** the delivery — the attempting arm is not the answering arm, and a third writer would record the same event twice. |
| closed | `closed_at` (store), with the reason derived from `answer_mechanism` and `answered_client` |

## The delta vocabulary

**Exactly four deltas, between consecutive stages that both carry a timestamp.** This list is the single source: the spec's acceptance criteria and prompt 055's requirement both restate it, and any document that names a different set is wrong.

| Delta | Why it is here |
|---|---|
| `asked→created` | **The forwarding lag** — the gap between the producer asking and the store receiving. The `asked_at` field exists for this one subtraction; a vocabulary without it deletes the field's purpose. |
| `created→displayed` | How long the card sat on the board before a browser first painted it. |
| `displayed→answered` | How long the operator had it before answering. |
| `answered→delivered` | Whether, and how long after, the answer reached the asking session. |

**Two stages carry no delta of their own.** `gate released` has no timestamp distinct from `delivered` — the release *is* the delivery, so a delta there would be zero by construction. `closed` is terminal and its time is the card's death, not a leg of the journey.

**Labels use these stage names verbatim** — `asked`, `created`, `displayed`, `answered`, `delivered`. There is no `shown` stage: the rendered label is `created→displayed`, not `created→shown`, so a reader can find every term in the table above.

**An absent stage renders `—` and suppresses exactly the deltas that touch it — no others.** A card with no `asked_at` shows `asked→created —`; `created→displayed` still renders normally, because it does not touch the missing stage and both its inputs are present. Suppressing a delta whose inputs both exist is the one thing a timeline must never do: it silently drops a measurement the reader could have had. Never a zero, and never a delta computed from a substitute field in place of the missing stage.

## The two fields this surface adds

### `asked_at`

When the gate was actually asked — the pane hook event's own timestamp, forwarded by the watcher.

- **Writer: producer.** Supplied, never derived.
- **Distinct from `created_at`**, which is when the *store* received the item. The gap between the two is the forwarding lag, and exposing that gap is the only reason the field exists.
- **Absent** on every item pushed before the field existed, and on any push whose producer carries no ask timestamp. A reader renders that absence as `—` and **must never fall back to `created_at`**: a fabricated zero delta hides exactly the lag the field exists to expose.

### `displayed_at`

When a board first rendered the card.

- **Writer: store.** Stamped from the store's own clock inside the compare-and-set that handles the board's "seen" call, never supplied by the caller, **first write wins** — the same caller-supplies-nothing discipline as `flagged_at` and `escalated_at`. ⚠️ Only the *writer* discipline is shared: `flagged_at` itself is **last**-writer-wins (re-flagging restamps it), so do not cite it as a first-write precedent. `displayed_at` is the only one of the three that keeps its first value.
- **One value per item, recorded by the store that owns it.** A card federated from an upstream store renders the stage as absent rather than writing a peer's field.
- **Absent** on every item not rendered since the field existed.

## Absence is not a zero

An absent timestamp renders as `—`, never as a zero delta. A delta computed from a missing stage asserts that the stage took no time, which is the opposite of what an absent stage means.

## Delivery attempts — the reader-visible outcomes

| Reader-visible outcome | Derivation |
|---|---|
| `delivered` | an attempt record exists with `outcome: delivered`, **or** with a `settled` sub-record |
| `failed` | an attempt record exists with `outcome: failed` |
| `retrying` | an attempt record exists with `outcome: retried` |
| `accepted` | an attempt record carries an `accepted` sub-record and no settlement — the session's own process took the answer, the release is not confirmed yet |
| `expired` | an attempt record exists with `outcome: expired` — the arm found the park already gone, so the answer can never land |
| `not_deliverable` | the card's producer is a **cron** producer and its delivery target is not a session id — the producer drains its own answers, so no arm was ever meant to deliver this one |
| `never_attempted` | **no** attempt record, and the item's `answered_at` is **after** the trail epoch |
| `pre_trail_unknown` | **no** attempt record, and the item's `answered_at` is **before** the trail epoch |

- **Only `delivered`, `failed`, `held`, `retried` and `expired` are stored**; `never_attempted` and `pre_trail_unknown` are derived by the reader against a trail epoch, `accepted` is derived from the `accepted` sub-record overriding a non-delivered outcome, and `not_deliverable` is derived from the producer kind plus the delivery target (the attempt's recorded target, or the liveness ref when no arm ran).
- **`retrying` is not `failed`.** It means an arm RAN and could not reach the session *yet* — a busy or unreadable composer, a menu that had not drawn, a wrapper mid-turn — and is still trying. `failed` is the operator's cue that the answer did not arrive; a busy composer is a transient the arm itself retries. Rendering a retry as `failed` would also light the undeliverable marker on a card that delivers a moment later, which is why the marker's predicate stays `failed || never_attempted` and a `retrying` row carries no marker. ⚠️ **The headless time cap is the exception:** once a headless card's answer is older than `AttentionDeliveryBound` and still not carried, the headless arm writes `failed` under the undeliverable carrier (with its reason), so a `retrying` card that outlived the bound DOES carry the marker — that is the operator being told the answer was lost. The cap is a TIME floor, not a cycle count, so a wrapper that is briefly down or mid-turn inside the bound is not marked lost. The arm STOPS only when the session is PROVEN GONE (a resume 404/410); otherwise it keeps retrying, so a live session still receives the answer.
- **A retry is written once per answer, not once per cycle.** The retry loops run every two seconds for as long as a card lives, so one durable write per cycle would be the hot loop `AttentionDeliveryRetryBackoff` exists to stop. The undeliverable marker takes the record over at `AttentionDeliveryBound` — on the watcher arm and on the headless arm alike. A headless card's terminal state and attempt count are keyed to its ANSWER: a new answer (`answered_at` changes) resets them, so a re-answered card is delivered rather than blocked by the old cap.
- **An acceptance is first-write-wins and is not a delivery.** A permission answer the wrapper ACCEPTED is inside the wrapper; only the release confirmation is outstanding. The `accepted` sub-record (the gate's `request_id` and the accepting carrier) is written BEFORE the confirmation, so a later cycle — or a restart — resumes confirming instead of posting the answer again. A re-post comes back `request already answered` (409), which reads as a permanent refusal and would settle a verdict that did land as `failed`. A `delivered` write wins over it; the acceptance stays as evidence.
- **A settled delivery is first-write-wins.** A `delivered` write records a `settled` sub-record (the delivering carrier and its `attempted_at`). A later write still updates the top-level `outcome` / `carrier` / `attempted_at`, but carries the settlement forward untouched, so a redundant carrier arriving after the gate was settled cannot erase a real delivery. Both writes stay visible: the top-level fields are the last write, the settlement is the delivery. Readers use the effective outcome, never the raw `outcome`. A later `delivered` still upgrades an earlier `failed`/`held`/`retried`.
- **A hold is first-write-wins too.** A `held` write records a `held` sub-record (the holding carrier and its `attempted_at`). A later non-hold write still updates the top-level fields, but carries the hold forward untouched, so another arm's `failed`/`retried` write cannot erase the evidence that the gate was declined for a manager. A later `held` replaces an earlier one — a policy that starts declining for a different rule must be able to say so — and a `delivered` write clears it. The manager-tier answer grace reads this sub-record, never the last write: the top-level fields are last-write-wins, so a foreign attempt write would otherwise erase the hold and let an automated arm answer inside the window (measured 2026-12-03 on item `4864d5f1`). A record written before the sub-record shipped is upgraded from its top-level `outcome: held` on the next write.
- **An attempt names the session it typed into.** The record carries `target_session` — the session the attempting arm resolved and typed into, written by that arm at attempt time. A `settled` sub-record carries its own, so a settled delivery names the target of the arm that actually delivered rather than a later carrier's. It is **never re-derived** from the item's `liveness_ref`: the item is read *after* the attempt, so a derived value would agree with it by construction and could never expose the wrong-pane delivery the field exists to show. `never_attempted` still derives from the record's **absence**.
- **An arm that ACTS on the answer without typing names the asker as the target, and itself as `executed_by`.** `approve-run` consumes an approved card and runs its command in whichever session invoked it; that session is not necessarily the one that asked. Naming it in `target_session` made the record answer a different question than it exists for — the asking session never appeared in its own card's trail — and measured 2026-12-08 over 7 days it was the whole misroute population: 8 of 4,127 answered cards, every one carrier `approve-run:client`. `target_session` is therefore the ASKER (`item.ProducerID`, which `buildPushRequest` sets to the same session as its `owner:` liveness ref) and the executing session goes in `executed_by`, carried beside it on the top level and on the `settled`/`held` sub-records. `executed_by` is empty for every pane-typing arm, which delivers INTO the asking session — so empty means *nobody acted beyond the asker*, never *unknown*.
- **The epoch gates on `answered_at`, not `created_at`**, and it is an **instant, not a date**. An unanswered item falls back to `created_at` — the only timestamp it has.
- **A close is not a delivery.** The discriminator is `answered_at`, never `state`. An item closed with no `answered_at` was *cleared*: its answer's fate is `never_attempted` or `pre_trail_unknown`, never `delivered`.
- **The attempting arm is not the answering arm**, and the set of attempting arms is open.

### ⚠️ `held`, `retried` and `expired` are code-vs-schema gaps

`pkg/delivery-attempt.go` stores three outcomes the schema page does not list: `held` — a deliberate hold, not a failure — `retried` — an arm that looked and could not deliver yet — and `expired` — an arm that found the park its answer belonged to already gone. All three are recorded here as gaps rather than resolved: the schema page owns the outcome vocabulary, and amending it is that page's job, not this document's.

The renderer must not invent a meaning for any of them. An answer that is `held` was **not** an undelivered answer, and flagging it as one would light up 245 of the 736 answered cards measured on 2026-11-11; a `retried` answer is still being retried, and flagging it would mark a card that delivers a moment later; an `expired` answer arrived after its gate was already settled or abandoned, which is the ordinary end of a slow answer and not a fault. Until the gap is resolved on the schema page, any surface that flags undelivered answers flags exactly `failed` and `never_attempted`.

**Interim rendering of `held`:** a card whose attempt record is `held` shows **no delivery-outcome line and no marker**. Rendering `—` would be false — an attempt and its timestamp exist — and rendering the literal `held` would name a fifth outcome this page does not list. Silence is the only honest option until the gap is resolved.

**The seen write is local.** `displayed_at` is written by the store that owns the item, and the seen call is **not** forwarded upstream — unlike Flag, Rate, Answer, Close and Escalate, which the federating store does forward. A peer board renders a federated card's stage as absent rather than writing the owning store's field.

## The undeliverable marker, and its widening

The board already ships a row-level marker, `delivery-undeliverable`, rendered from `boardRow.Undeliverable()` (carried in the board JSON as `board.undeliverable`). Its predicate was `DeliveryStatus == FailedStatus` only, on the recorded rationale that *"only a recorded failure is something the operator can act on, and the other three would put a marker on every card"*.

**That rationale is superseded for `never_attempted`, and only for it.** The measurement above shows `never_attempted` is the larger half of undelivered answers (166 of 736) and the silent one, while `held` (245) is a deliberate state that must not be marked and `pre_trail_unknown` predates the trail. The predicate therefore widens to `failed || never_attempted`.

Two consequences an implementer must not miss:

- **The marker keeps its class and its row-level position.** This widens one predicate; it does not add a second element and does not move the marker into the info panel.
- **A shipped test asserts the old behaviour and changes with this.** `pkg/handler/attention-undeliverable-page_test.go` has a case asserting a `never_attempted` row carries no marker. That assertion is the one this change inverts; the `delivered` and `held` cases stay as they are.

### A held card whose question provably ended closes as `failed_closed`

A HELD card (open + `answered_at`) whose question provably ended — the session record no longer holds it open, or the hook's close event cleared its gate — is closed with `answer_delivery: failed_closed`. The close preserves the answer fields on the closed card and writes a `failed` attempt under carrier `watcher:question-ended`. It is terminal: a closed card is never reopened, and re-answering is impossible because no menu remains.

**The held-answer path: the wait, the delivery, and the undelivered outcome.** While the question is open, a held answer whose delivery is refused by the safety gate (a busy turn, an open menu, or a composer holding text the delivery did not type — on the dtach socket route and the pane route alike) stays the active answer on the card: the retry loop re-attempts it on the waiting backoff, the card stays open with the pending-delivery record `waiting`, and once the session is safe the answer is delivered exactly once and the card settles `answered` / `delivered`. When the question ends first, the terminal `failed` attempt reason keeps the last safety-gate refusal (`question ended before the answer was delivered (<close reason>); last refusal: <the arm's reason>`), so the operator sees why the answer was still held when the question ended.

**One grouped operator notice for every undelivered answer.** When a held card closes `failed_closed` for an operator answer that did not reach its session, the same transaction puts it on the ONE open undelivered-answer notice (`answer_mechanism: ack`, `dedup_key: answer-undelivered:grouped`), or creates that notice when none is open. See § The grouped undelivered-answer notice below for its members and text. The notice never carries the answer text, never reopens a question, and is produced by the controller's own non-session producer id (`attention-controller-undelivered`, `owner:` liveness ref) so the open-card census does not count it as a question of an asking session. A card joins no notice when the answer reached the session by another route (a delivered/accepted attempt, `sent_unrecorded`, or the rendered answer line already in the transcript — `WithTranscriptLineReader`), when it carries no operator answer, when it was dismissed (a hidden answer or `hidden_at`), or when it stands for a permission prompt (§ A permission prompt never raises a notice).

**One operator notice for an answer whose delivery could not be confirmed (`sent_unrecorded`).** When `MarkSentUnrecorded` marks a held card — the answer was typed into the session but whether it was submitted could not be confirmed — the same transaction raises ONE operator-only ack notice for that card (`dedup_key: answer-unrecorded:<item id>`, producer `attention-controller-undelivered`, `owner:` liveness ref) saying the answer may not have arrived and to check the session before answering again. It is raised once per card: a repeated mark is a no-op and an existing notice with the card's dedup key is never created twice. It never carries the answer text.

`failed_closed` is distinct from `failed_returned`: `failed_returned` reopens the card because the question might still be open, while `failed_closed` records that the question is gone. Both make `boardRow.Undeliverable()` and the frontend delivery-outbox badge (`frontend/src/deliveryOutbox.ts`) treat the card as failed. The transition no-ops on closed, delivered, accepted, `sent_unrecorded`, stale-`answered_at`, and unanswered cards.

**A gate-already-resolved permission answer is `held`, not `delivered`.** When the wrapper reports the gate already resolved (`DeliveryResolved`), the permission arm records `held` (`pkg/headless-answer.go`): the verdict only proves the wrapper holds no pending question — the gate can vanish via timeout auto-deny or another decision without this card's answer reaching the worker (measured 2026-12-17 on item `46a10ea7…`: the auto-mode classifier accepted the tool at 17:38:13.405Z, 29 s before the store answer landed at 17:38:42.263Z). Recording `delivered` there would suppress the question-ended close's `failed` record for a lost answer; the held card still closes `failed_closed` with a `failed` attempt. `delivered` is reserved for provable delivery (a `supervisor:permission-answer-poll` / board-delivery delivered attempt).

### A held card whose SESSION ended stays open until the session comes back

A session ending is not the question being answered. A held card whose close record carries `closed_by: SessionEnd` (or whose session the question reconciler finds positively gone while the answer is still held) stays OPEN with its answer, so the resumed session's `SessionStart` drain (`bborbe/claude-supervisor` `pkg/answerdrain`) claims and consumes the answer once and the card settles `answered` / `delivered`. Every other close source — menu gone (`PostToolUse`), answered in the session, `Stop`, `UserPromptSubmit`, a transcript `tool_result` — still closes the held card `failed_closed` exactly as before, and an unanswered card of an ended session is unchanged. The session-ended wait runs for EVERY held card whose session is positively gone, independent of the ask tool (closer and approval cards are not AskUserQuestion cards and have no transcript evidence; a park card carries the ask tool only when the parked tool is AskUserQuestion), and whether or not a SessionEnd record exists: a hard kill writes no record, so the reconciler starts the wait itself. Permission prompts and the upgrade backlog are the two exceptions; both close without a notice (below).

The wait is anchored on `session_ended_at`, stored on the item when the session is first seen gone. Its value is the real session end when a SessionEnd record arrived — the record's own `ts` (a zero, negative, sub-second, overflowing or far-future value falls back to the ingest clock) — and otherwise the reconciler's clock at the first sighting. The spawn ledger's `ended_at` is never used here: it is the last recorded TURN end, and a session can idle for days after its last turn, so it would cut the wait short. It is first-write-wins for one end, and an end whose own time is NOT LATER than the last known return is ignored, so a replayed or late SessionEnd record cannot re-arm the wait from an old instant (the return time `session_returned_at` is kept as that comparison for as long as the card is held). It is CLEARED only when the session is PROVEN alive again (the fresh registry listing, readable and holding the session id; liveness is fail-open, so an unreadable registry is unknown and leaves the wait exactly as it is), so a later end starts a new wait; a failed clear skips the rest of that pass rather than closing the card. Storing it on the item keeps the wait start across a controller restart.

- **30 minutes after the end (`HeldAnswerNoticeDelay`)**: the card joins the grouped notice as `kept`: the answer is kept and will be delivered when the session starts again. The card stays open and deliverable. The raise is recorded on the item as `kept_answer_notice_at`, cleared with `session_ended_at`, so an acknowledged notice (it is an ack card, and an acknowledged card is no longer open) does not bring the same kept stage back on every pass; one kept stage per wait, and a second end after a return may raise a new one.
- **Final bound (`sessionEndedFinalBound`)**: the LATER of the card's own `effectiveExpiresAt` and `session_ended_at` + 24 h (`HeldAnswerSessionReturnBound`) — so a card already near its expiry when the session ended still gets the full wait from the end, and the kept stage always comes first. At the bound the card closes `failed_closed` and its entry on the open notice moves to `lost`; after an acknowledged notice the loss is new information and appears once, on a new notice. Held cards are never pruned at expiry (`classifyForRead` keeps open cards with `answered_at`), so this reconciler close is what ends them.
- **Session comes back between**: the drain delivers once, the card settles delivered and leaves the notice; when it was the last entry the notice closes with close reason `answer_delivered`.
- **Transcript already holds the rendered answer line**: the card is settled `delivered` and not counted as lost — the answer reached its session by another route. The check runs before the wait is started, so the first sighting settles the card too. It resolves the transcript path from the reader's cached `Paths()` snapshot and scans that path directly (`HoldsLineAt`), so a held card costs no per-card directory glob on the 15 s pass.
- **Every close or settle path takes the card off the notice, in ONE place.** `putItem` — the single writer every transition to a closed or settled state passes through (the board's corner-X close, the duplicate close, the expiry/sweep closes, the question-ended and final-bound closes, every settle and consume) — calls `closeKeptNoticeOnTerminalState`, which removes the card's entry in the same transaction. A question-ended close (`answer_delivery: failed_closed`) is the one exception: its own transaction moves the entry to `lost` (a hidden/dismissed card closing at the bound included). A new close path cannot forget the notice, and a table spec over every exported close/settle method fails if one does. A second wait re-points the card's entry at the new close bound.
- **The notice names the real close bound**: a kept entry carries `sessionEndedFinalBound` as an RFC 3339 instant, not a flat "24 hours", so a card whose own expiry is later is told the true close time.
- **A held card whose session CAME BACK is left to the drain for a short grace.** When the ended session is PROVEN alive again the reconciler clears `session_ended_at` (and `kept_answer_notice_at`) and stores `session_returned_at`; for `HeldAnswerReturnGrace` (5 minutes) it does not close that held card on transcript evidence — a resumed session can carry a synthetic interrupted `tool_result` for the menu that was open when it was killed — nor on a session record that reads its question closed after the restart, because the `SessionStart` drain still has its chance to take the answer. After the grace the normal question-ended rule applies (`failed_closed`, one notice). ⚠️ The protection is only for a session that came back: a held card of a session that never ended — the ordinary #769 case, its question answered in the session or moved on — has no `session_returned_at` and closes `failed_closed` with its one notice as before. The event-ingest close events (`closed_by` other than SessionEnd) still close a held card too, except one the Stop-hook pointer route owns — a live answer claim, or a pointer-ready card with a live session record (see below).

### A held answer whose turn ended stays open for the Stop-hook pointer

A board click made while the asking session is busy is carried by the Stop hook (`bborbe/claude-supervisor` `claude-wrapper answer-pointer`), which runs at the turn boundary, claims the answer generation (`POST /api/1.0/attention/{item}/claim-answer`) and prints one pointer line naming the card; the session then reads the answer through `attention-ask poll`, whose ANSWERED result is the delivery proof. The controller's half of that route:

- **Capability flag.** The arms' read (`GET /api/1.0/attention`) sets `pointer_ready: true` on a held answer (open, answered, with an `answer_id`) of a tab session that is not a permission card, a command-approval card, an approved compact card (the compact trio owns it), a hidden answer, or a `sent_unrecorded` answer. An old controller leaves the field absent, so the hook stays inert until this half is live.
- **At most once across routes.** The pane/dtach delivery arm skips an item whose current answer has a live claim (`AnswerClaimFor`) or a consumption receipt (`AnswerConsumptionFor`), so it never types an answer the pointer route is delivering or has delivered.
- **Turn ended the question (`closed.by: replaced`, `pane`, an action id, `Stop`, …).** The question reconciler keeps the pointer-ready held card OPEN instead of closing it `failed_closed`: the turn that ended the question is exactly when the Stop hook runs. It closes `failed_closed` after the 2 h pointer fallback (`PointerDeliveryFallback`) when no hook ever claimed or consumed the answer.
- **The event-ingest close event keeps it open too.** A hook close record for the question (`StoreEventSink.closeMatchedItem`) leaves a held card open when a live answer claim exists (`AnswerClaimFor`) or when the card is pointer-ready and a live session record exists — the hook claims before it prints the pointer, and the reconciler owns the card from there (moved-on close with its reason, transcript settle of a read answer, 2 h fallback). Without a live record the close applies as before, because neither the hook nor the reconciler can act on the card. ⚠️ Measured 2026-12-25 on item `0373809b`: the hook pointed and claimed at 09:36:26, this close landed at 09:36:34 and the session's poll at 09:36:34.87 still read the answer — the card was recorded `failed_closed` and a false undelivered notice raised.
- **The poll result settles the answer.** The delivery arm settles a held card as delivered (attempt carrier `watcher:pointer-poll`, no typed copy) when the session's transcript holds a tool_result whose tool_use ran `attention-ask poll <item id>` and whose text starts with `ANSWERED:`, recorded at or after the card's `answered_at` — the answer generation is the timestamp check, so a poll for an earlier answer cannot settle a reopened card. The pointer text itself carries the item id, so an item id seen in the transcript is not proof; only the poll result is. Once settled, the typed arm stops: without this a held answer the session already read was retyped after the 2-minute claim lease lapsed (observed live: the hook pointed and claimed, the session polled ANSWERED, and the typed arm retried after the claim lease lapsed).
- **Operator's own newer prompt (`closed.by: moved-on`).** The click had no effect on purpose: the card closes `failed_closed` with close reason `moved_on` in the same reconciler pass (15 s), so the reason lands inside one minute instead of the operator waiting on an answer that will never come.
- **Enter never sent.** A pending line this process typed, for which no submit call ever sent an Enter (`PendingEnterSent` stays false), and which the first Enter guard then saw missing — not even a prefix — from a live, readable composer is a provable non-delivery: the pending marker and submit intent are cleared and the next attempt types it again, instead of the answer ending `sent_unrecorded`. An unreadable or stale composer, a short draft (the line still drawing), a draw timeout, any refusal after an Enter was sent (by any submit call), or a marker restored from the durable store (another process typed it) stays uncertain and never retypes; a late-drawing prefix keeps the marker; the next attempt searches the whole transcript before retyping.
- **Composer recognition.** `composerRows` trims non-breaking-space padding (U+00A0) and stops at the TUI's own `⏵⏵ ` mode hint row (any mode: auto, accept edits, plan, bypass), so a one-row answer line the TUI padded or followed with its mode hint still matches `composerHoldsLine`.

#### A permission prompt never raises a notice

A card with `answer_mechanism: permission` that is not an AskUserQuestion park stands for a permission prompt. The prompt dies with the process that asked, so nothing can be waited for and nothing can be given again: when its session is positively gone the reconciler closes it `failed_closed` (`question_session_ended`) in the same pass, with no 30-minute or 24-hour wait and no notice, and an ordinary question-ended close of it raises none either. The transcript check still runs first and settles an answer that did arrive; an unknown liveness answer changes nothing. An AskUserQuestion park is published through the permission mechanism too and stays a question — its `ask_tool` or its `AskUserQuestion: ` publish prefix says so. The prompt's own text is never matched.

#### The backlog from before an upgrade closes quietly

The first start of this version on a store decides ONCE which held cards are backlog, and stores the instant and their ids (bucket `attention-store-marker`, key `undelivered-notice-cutoff`). Nothing decides it again: later passes and later starts never consult the ledger, and a card the record does not list is ordinary for good. Before the record exists nothing is backlog.

A card is listed when its session was POSITIVELY gone at that instant, by the reconciler's own liveness rule (unknown liveness lists nothing), and there is proof that its wait was already over. The proof is the start of the wait plus 24 hours, or the card's own expiry when that is later (`sessionEndedFinalBound`), with the start taken from the spawn ledger (`WithLastTurnEndLookup`):

| Ledger answer for the session | Start of the wait |
|---|---|
| last recorded turn end after the answer and the last return | that turn end |
| no row, or a turn end not later than those | the later of `answered_at` and `session_returned_at` |
| lookup failed, a turn was running (row without an end), or an end in the future | unknown — never backlog |

The ledger's `ended_at` is the last recorded TURN end, not the session's end; for a session known to be gone it is the best lower bound. The same transaction corrects the wait starts: a gone card whose usable turn end is earlier than its stored `session_ended_at` — an earlier version's first sighting — or that has none, starts at the turn end; a listed card with neither starts at the instant of the decision, so a later return is visible. Every other card keeps what it has: a card the ledger cannot date stays in the wait it is already in, which an upgrade neither shortens nor starts over, and its loss is reported.

A listed card closes `failed_closed` with no notice and one log line (`action=close_held_without_notice item=… reason=upgrade_backlog`), after the transcript check, and only while it still holds the same answer and its session has not returned since. Every other card, whatever its age, takes the normal 30-minute / 24-hour path.

#### The grouped undelivered-answer notice

At most one undelivered-answer notice is open. Its members are stored in `undelivered_members` — card, stage (`kept` or `lost`), asking session, question in short, close reason, last refusal, close time — and change in the same transaction as the member's card.

- With one member the payload and context read as a notice about that one answer. With more, the payload states the count and the kept/lost split, and the context lists up to ten members (session, question, stage, close time) and then `and N more`.
- The last member leaving closes the notice. Acknowledging it closes it with its members: a kept answer is not raised again for the same wait, and its later loss appears once on a new notice.
- A flagged or hidden notice is off the operator's board, so it takes no news: when a card it does not hold becomes undelivered, or a kept answer on it is lost, it closes (`close_reason: notice_grouped`, its flag or hide record stays) and a new notice opens with only that news. A delivery still just removes the entry.
- A card reopened after a failed delivery (`failed_returned`, answer cleared) leaves the notice, and its next answer gets its own kept stage.
- Its text repeats whenever the counts do, so the notice is exempt from the answered-ask record that withholds a repeated ask (`answeredAskWorthy`).
- Per-item notices (`answer-undelivered:<item id>`) of an earlier version are retired once per controller start, before the first pass: each closes with `close_reason: notice_grouped`, and the answers still worth reporting — eligible, not settled, not backlog — join the grouped notice. An answer that was already lost before the upgrade joins as `lost`. A per-item notice the operator had flagged or hidden is retired with that record and its card does not join; if the kept answer is lost later, that is news and joins then.

### Question cards close on transcript evidence when no hook event fires

A refused AskUserQuestion menu (a PreToolUse hook denies it), an Esc/Ctrl+C
cancel and a timed-out wrapper gate fire no PostToolUse and no
PostToolUseFailure: measured on Claude Code 2.1.357, a refusal emits
`PreToolUse` then `Stop`, and a cancel emits nothing after `PermissionRequest`.
The harness always writes the `tool_result` for the AskUserQuestion `tool_use`
into the session transcript — refusal, cancel, timeout, normal answer — and a
still-open menu has none.

The question reconciler (15 s pass) and the answer path both consult the
transcript for the card's `tool_use_id` (or, for a card whose id is the hook
open-line id, the AskUserQuestion call matching its question text and
`asked_at`). The existence of the `tool_result` is the close decision; its text
only picks the reason: `question_refused`, `question_cancelled`,
`question_timed_out`, `question_answered_elsewhere` (manager/operator answer via
supervisor), `question_closed` (normal answer), `question_ended` (unknown
wording). A session positively gone (SessionEnd, or a hard kill with none)
closes as `question_session_ended`. A still-open menu has no result and stays
open however long it waits; an unreadable transcript or registry keeps the card
open and logs it — time alone never closes a card.

The same transcript evidence is read at card CREATION, so a menu refused by a
PreToolUse hook never produces an answerable card: the hook writes its `open`
question line in a sibling PreToolUse process beside the guard and never sees
the guard's verdict (measured 2026-12-28: the open line was written before the
guard's deny in one case and after it in another), and a refused call emits no
PostToolUse. `StoreEventSink.Open` (`gateSettledByTranscript`) consumes a
`question` record with no card (`ingest_skip_settled`) when every transcript
AskUserQuestion block matching the question text at the ask already carries
its `tool_result`; a still-open menu has none, so its card is created as
before. A question record does not read the session-record open-question guard
(a tab record derives its question from the hook event log, which never sees a
refused call's ending), and a wrapper question park the probe saw keeps the
card. While the matching block is unresolved and the ask is fresh the read
repeats for up to `questionRefusalSettleWindow` (1 s), so a refusal
`tool_result` that lands after the open line (measured up to 306 ms after) is
still seen before the card is created; a menu that stays open keeps its card
once the window passes.

An answer arriving after the question already ended is not delivered: the card
closes `failed_closed` with the reason, the attempt record carries the refusal
under carrier `answer:question-ended`, and the answer route returns
`QUESTION_ENDED` with the reason so the board tells the operator the click was
not delivered. A card that already has an operator answer is never overwritten
by this path; a delivered answer keeps its delivery outcome.

### One question keeps one answerable card

One `AskUserQuestion` can produce two answerable cards for the same question — a
park card (`park:<sid8>`) and the hook card — and both carry the question's
stable `question_id` (the park card reads it from the session record at
creation, only when the record's open question is the pending AskUserQuestion —
same session and exact question text; when the record lagged and the card was
created without one, the question reconciler binds it once the record names the
card's question — only when the record is the card's own session, names one open
question, and the card is not older than that question, and a cut prompt binds
only while the session has had no earlier question).
Answering either card closes every other open card carrying the same
`question_id` with `close_reason: duplicate_of_delivered` and records no delivery
attempt for it: the answer belongs to the answered card only, so a question
keeps exactly one answerable card and the twin never reads `pane N shows no open
menu` after the answer already landed. An answer attempted on the closed twin is
refused, so it can never type a second time into the session.

A recorded answer is never dropped and a question never gets two deliveries:
when a twin already holds an answer (held or answered), that twin keeps the
question's answer and the newly answered card closes as `duplicate_of_delivered`
instead, with its own answer preserved on the closed card and no delivery
started. The answer route returns `409 QUESTION_ANSWERED_ELSEWHERE` naming the
reason and the answer that is used, and the board tells the operator their
answer was not used. A card whose `question_id` is empty never joins another
card's question.

Only an answer that carries a delivery (`answerCarriesDelivery` — including a
multi-pick `values` answer and a multi-question `answers` list) closes a twin or
counts as the question's answer; a `skip` counts — it is a decline the session
should get. A dismissal — a `hidden` answer or a `hidden_at` hide stamp
— carries no answer: it closes nothing, counts for nothing, and is ignored on a
twin in both directions, staying as it is. Dismissing one of two cards
therefore leaves the other answerable, and a dismissed twin never refuses a
real answer on the other card.

## Pending delivery (Phase B)

An accepted answer is also written as a durable **pending-delivery record** in the same transaction as the answer (`pkg/pending-delivery.go`, `pkg/attention-store-pending.go`), keyed by `item_id` and carrying `target_session` (`ListPendingBySession` returns the waiting entries for one session). The record carries `item_id`, `target_session`, `status` (`waiting`, `delivered`, `cancelled`, `expired_before_delivery`), `reason_code`, `reason`, `next_attempt_at`, `expires_at` and the answer generation's `answered_at`.

- A **recoverable blocker** — session busy, detached dtach pane, exited process, operator-held (`held` attempt outcome), wrapper unreachable — keeps the active answer on the item past `AttentionDeliveryBound` instead of reopening the card and clearing `answer`. The attempt counter is not incremented while the blocker holds, and delivery is re-attempted on the blocker's own state change (the store notifier wakes the watcher; the periodic sweep recovers missed events).
- **Delivery expiry is separate from answer expiry**: a time-sensitive answer (`answer_mechanism: permission`, or `interrupt_class: approve`/`decision`) carries the item's `expires_at` as its delivery deadline and moves to `status: expired_before_delivery` with `reason_code: answer_expired` when it passes; an ordinary message's pending-delivery `expires_at` is null and stays `waiting` past the item's own `expires_at`.
- **Zero-send conditions** — an ambiguous or reused TTY (`tty_ambiguous`) and an unreadable hold state (`hold_unverifiable`) — send nothing and keep the decision with the named reason code. `expired_before_delivery` is distinct from the attempt-record outcome `expired` (an arm found the park already gone).
- The board row exposes `pending_delivery_status`, `pending_delivery_reason` (the board presentation text for the reason code) and `pending_delivery_reason_code`; `POST /api/1.0/attention/<item-id>/retry-delivery` resets `next_attempt_at` to now when the previous attempt ended on a recoverable blocker and no receipt exists, without re-posting the answer.
- `ReconcileBacklog` walks the failed-delivery backlog and writes `item=<id> disposition=<redeliver|skip>` per item: an unconsumed item is re-armed, a consumed one (attempt outcome `delivered`, `answer_delivery: delivered`, or a closed item) is skipped.
- `ReportBacklog` (startup flag `-report-backlog` / `REPORT_BACKLOG`) is the READ-ONLY form: the same disposition lines over the existing failed backlog, re-arming nothing and writing nothing to the store — the report the operator reads before any bulk redelivery.

## Menu answers for a session with no WezTerm pane

An `AskUserQuestion` card for a live tab session whose dtach socket has no WezTerm pane used to fail with `no pane on /dev/ttys0XX` and leave the operator to answer the menu again in the terminal. Two routes now carry the pick, chosen by whether a terminal client is attached to the dtach socket (`claude-wrapper dtach-sessions`, `client_tty_for_socket`):

- **Detached — `PermissionRequest` hook (`attention-controller-menu-answer-hook`).** The hook fires for `tool_name == AskUserQuestion` before the menu draws and waits for the session's question card to be answered on the board, then returns `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow","updatedInput":{"questions":…,"answers":{…}}}}}` — a real `Your questions have been answered: "Q"="label"` tool result (single-select: one label; multi-select: labels joined by `, `). It only acts while the session is dtach-held and no client is attached: a waiting hook hides the menu (the harness draws the menu only after the hook exits and SIGTERMs the hook at its timeout), so a client attaching while the hook waits ends it at once, as do the card closing or being hidden, the session exiting, the wait bound (measured from the invocation start) and SIGTERM. The hook resolves the card from the open list, then reads that card by id (`GET /api/1.0/attention/<item-id>`) on every poll — the open list omits closed and answered cards, so a closed or hidden card ends the wait at once instead of hiding the menu for the hook deadline. It matches the card by producer, message mechanism, hook provenance, `ask_tool == AskUserQuestion`, not-before, and the same question text, option labels (ignoring the board's `(Recommended)` marker) and cardinality; a mismatch, a wizard (more than one question), a `skip` (a deny decision) or a non-option answer are refusal states; a closed card, a hidden answer or a vanished card abandon the wait so the menu renders. It records one `delivered` attempt under carrier `supervisor:menu-answer-hook` with `target_session` = the asking session before writing the answer; a refusal records a `failed` attempt with the reason and exits 0 so the menu renders. A `delivered` attempt from carrier `supervisor:menu-answer-hook` that names the current answer generation (`expected_answered_at`) also settles the open answered card in the same transaction (`settleAnswerItem`: state `answered`, `answer_delivery: delivered`, pending delivery marked delivered, consumption receipt written; command-approval cards and cards with no deliverable session keep their exception); a delivered attempt naming a superseded answer is refused with `ErrAnswerSuperseded` and settles nothing, a failed attempt settles nothing, and another carrier's delivered attempt leaves the card on its own path.
- **Attached — dtach socket keys after a winch verified view (`pkg/menu-socket.go`).** The hook exits 0 at once so the menu renders and stays answerable in the terminal. When pane resolution refuses with a tty present but no pane, the menu arm asks the carrier's dtach fallback (`DtachFallbackSocket`, the same refusal test the prose socket route uses): a found socket routes to the socket arm, a session not under dtach keeps the refusal, and a failed lookup retries. The menu arm then attaches a second dtach client with `-r winch` at one column less than the session's width, reads the full repaint, restores the width and detaches (`dtach -a <socket> -r winch` at the same size gives no repaint; ctrl_l gives none while a menu is open). A capture that returns no repaint data or does not settle inside its window is an error and is retried, never read as a closed menu. Footer matching ignores case (the harness has drawn `Esc to cancel` and `esc to cancel`, and the casing outage of 2026-12-10 is why `hasMenuMark` is case-insensitive too). The captured screen must match the card: same question, same option set, the cursor on the first option row, no ticked box, no Other text, no Submit cursor; otherwise zero keys are sent and the card records the refusal with what was seen. A retry reconciles with the menu an earlier attempt already changed: wanted boxes already ticked are not toggled again (a second toggle would untick them), the cursor is moved to `Submit` from wherever the earlier attempt left it, a menu closed after the confirming key was already sent is reported as delivered rather than refused, and Enter already sent for the card is never sent a second time — a still-open menu waits for it to close instead. A single-select pick sends its digit and confirms the menu closed; a multi-select pick sends its toggles, captures again and requires exactly the wanted boxes ticked, then moves to `Submit`, requires the cursor on it and the `enter to confirm` footer, and only then sends Enter. A carriage return is never sent except to submit a just-verified menu; if the menu closed between the capture and the key, the stray text in the prompt is recorded and never submitted. Attempts for one session are paused apart and run one at a time; the original width is restored on every path (including error and timeout), and a `.size` marker under `~/.local/state/attention-controller/menu-socket/` lets the next capture heal a width left shrunk by a killed helper — the marker's original width is restored by the next capture even when the heal attach itself fails. Delivered and refused outcomes are recorded through the menu arm's ordinary attempt trail (`watcher:attention-watcher`), and a card with a delivered attempt is skipped by every other route.

## The terminal lookup and the held permission card

**A failed terminal lookup is not a tty-less session.** `pkg/pane-text-writer.go` `SessionTTYLookup` returns three states: `found` (the session's live process reports a tty), `no-terminal` (no registry record, a dead pid, or a live process whose tty is empty/`??`), and `lookup-failed` (an unreadable registry or unreadable/half-written registry entry, or `ps` errored or timed out). `pkg/pane-carrier.go` `resolveDeliveryPane` retries `lookup-failed` up to 3 attempts within 6 s (each attempt bounded by the 2 s `paneTextTimeout`), with the first attempt awaited at most `defaultTTYLookupSyncWait` (250 ms) so a slow lookup never holds up other cards; a still-failing lookup returns `retry`, never the `no-terminal` refusal. A `no-terminal` session keeps the no-pane verdict unchanged.

**A permission card whose park has not registered is held.** A hook `PermissionRequest` event raised while an earlier prompt of the same session is still parked queues in the wrapper's MCP helper; its own park does not register until the earlier park ends. The card is created with `gate_held: true` (an unbound headless permission card with no `request_id`; `Item.GateWaiting()` also covers pre-existing unbound headless cards). It is not answerable: `Item.AnswerDeliverableByBoard` is false, the board renders no Allow/Deny control and shows `gate_hold_reason` ("waiting behind another permission prompt of this session", or "waiting for its permission prompt to be matched — not answerable yet" when the exact id could not be resolved), and the answer endpoint refuses any answer — board-shaped, arm or manager — with `409 GATE_HELD`.

**The card's `question_id` is resolved from the transcript.** The hook event carries no `tool_use_id` in the common case. At creation `pkg/gate-tool-use-id.go` reads the session transcript (the main file, or `subagents/agent-<agent_id>.jsonl` when the event names an agent) and accepts the unique pending assistant `tool_use` block whose name and input content equal the event's detail; zero matches or more than one leaves the card with no id. The subject of the tool input mirrors the hook's `toolDetail` key order (`command`, `file_path`, `path`, `url`, `pattern`, `query`, `description`, `prompt`, else compact JSON). The lookup runs only for a wrapper-managed headless permission card; a tab/interactive card keeps the session-record question-id join. The lookup is retried a few times within a short bound before the card is held.

**A later bind is exact.** `pkg/gate-bind-job.go` probes the wrapper for each held card's session and binds only when the park's `tool_use_id` equals the card's `question_id` and `gateFullInputMatches` proves the park's tool name and full input equal the card's stored detail (no truncation, no scrubbing), or, for a detail that was cut, `gateHeldCardMatches` proves the same call by the event id's hash (below). It then stamps `request_id` (`AttentionStore.BindGate`, first-write-wins) and clears `gate_held`, making the card answerable. No time window or command similarity decides a later bind.

**A command longer than the hook's cut is proven by the event id, never by a prefix.** The hook stores at most 4000 characters of the detail (`attnlog.DetailLimit`), but the event id (the card's `dedup_key`) is a hash over the whole masked detail. `attnlog.FullDetailForItem` recomputes it from the uncut input of the wrapper's park or of the transcript's `tool_use` block, with the masking of either hook writer (Go and Python). The creation-time bind, the transcript lookup and the later bind all accept that exact match, and a detail that was cut is never accepted on text equality. The proven full command is also what the permission-tier classifier rates; without a proof a cut command keeps the operator.

**A held card never disappears silently.** A held card whose prompt ends (the hook close event) closes with `close_reason: gate_ended`; one whose park never registers within its bound (the item's `expires_at`, the wrapper's park timeout) closes with `close_reason: gate_never_registered`. Held cards are kept past expiry for that close rather than pruned, and the question reconciler skips them while they are held.

## The dtach socket delivery route

A dtach-wrapped session has no WezTerm pane to type into: the claude process runs on the dtach pty, and when the session is attached from a terminal that is not WezTerm (Ghostty) even the wrapper's session→pane resolver returns no pane. When pane resolution fails with `no pane on <tty> for session <sid>` and a dtach socket resolves (session registry pid → parent `dtach` server argv), the pane carrier delivers through the socket instead of refusing.

- **Safety gate — before any socket write.** The session's own Claude Code registry status (`~/.claude/sessions/<pid>.json` `status`) must be `idle`. `busy`/`shell` is a running turn, `waiting` is an open menu or permission prompt, and an absent or unknown status is treated as not idle; each refusal returns `retry` with `no socket write sent` and maps to pending `session_busy`. The composer is read from a captured screen: a short-lived second dtach client attaches with `-r ctrl_l` on a pty sized to the session's own pty (TIOCGWINSZ on the claude tty) and the full repaint is classified by the same `observeComposerText` parser as a WezTerm pane. An empty live composer is the only state that allows typing; a composer holding text this delivery did not type (`composer_busy`), an open dialog, an unreadable capture, or a composer not drawn at the bottom all return `retry` and send nothing. No repaint is emitted while a menu is open (registry status is `waiting` then), so the status gate runs first.
- **Re-checked immediately before each write.** The registry status and the composer are re-read right before the text and again before the carriage return. If the composer does not hold exactly this delivery's rendered line, no Enter is sent and nothing is deleted; the attempt returns `retry` with `changed before Enter ... no Enter sent, delivery uncertain` and keeps the pending marker.
- **Write and proof.** The rendered line is written with `dtach -p <socket>` (text, then `\r` separately), the same line format as the pane route (operator envelope or manager voice plus `[item @ answered_at]`). The transcript `HoldsLine` check is the submit proof, and `PendingLine` / the durable submit intent stop a retry from typing a second copy.
- **At most once across routes.** Both routes check the transcript for the rendered line before typing and clear the pending marker on proof, so an answer delivered through the socket is not typed again if the session regains a pane, and a session that reattaches mid-retry delivers once.
- **The lookup is one single-pid `ps` row per process on the parent chain, not a full snapshot.** `DtachSocketLookup` reads the session registry pid, then walks the parent chain with `ps -ww -o pid=,ppid=,tty=,lstart=,args= -p <pid>` (TZ=UTC, LC_ALL=C; about 14 ms per call — two calls for the usual claude → dtach server chain — against a full `ps -axww` snapshot that reached 244–532 ms and was killed at the 3 s bound under load 40–98 on 2026-12-24). The socket is parsed in memory from the dtach server's argv and is never logged or echoed in an error. The whole lookup — the session-registry read and every single-pid `ps` read together — is bounded to 750 ms (`dtachLookupTimeout`): the context is created at `DtachSocketLookup` entry and passed to both, and the registry read runs on a background runner so a stalled read returns `lookup-failed` at the deadline. A lookup for a known session reads only that session's registry file: `sessionRegistryCache` indexes sessionID → registry file on the scan that finds the session, so ~33 continuously rewritten registry files cost nothing per lookup. Each lookup logs one line at V(2): `dtach socket lookup session=<sid> path=<fast|snapshot> state=<found|not-wrapped|lookup-failed> duration_ms=<n>` — `path=fast` is the evidence that no full process snapshot ran, and `duration_ms` is the reading the lookup percentile is taken from. The full `ps -axww` snapshot is a fallback only for structural cases (a live process whose `ps` row failed, or the ancestor hop bound reached) — never the first attempt, and a timeout returns a retry at once instead of starting the snapshot. The snapshot uses the same hop bound, so a chain deeper than the bound is `not-wrapped` after the fallback; the snapshot reads `lstart` under the same `TZ=UTC`/`LC_ALL=C` environment and yields the same identity (session pid and start time, dtach server pid and start time, socket), so a fallback-resolved socket is verified before the write exactly like a fast-path one. The session process's start time is compared with the registry `procStart` (UTC); a reused pid with a different start time is `not-wrapped`.
- **A failed lookup retries.** The socket lookup reports `found` / `not-wrapped` / `lookup-failed`. A failed or timed-out lookup is `lookup-failed`, not "not under dtach": the delivery returns `retry` (`dtach socket lookup failed for session <sid> — retrying`) and retries within the answer's wait instead of refusing with `no pane on <tty> for session <sid>`. A retry is a waiting verdict, so it spends no delivery attempt. A session genuinely not under dtach still refuses unchanged.
- **Identity re-proved immediately before each write.** Directly before every `dtach -p` write (the text, the Enter, and a stranded-line completion) the lookup re-runs and must still resolve the same socket with the same session pid, session start time, dtach server pid and server start time as the resolve. A mismatch (a reused pid, a replaced server, a re-created socket) returns `retry` with `socket identity changed before the write — no socket write sent`; zero bytes are written. On the text write the pending marker and the submit intent are cleared (nothing was typed); on the Enter and stranded-line paths they are kept, because the text was already sent and the retry must submit or recover it, not type it again.
- **Mechanism rules unchanged.** Permission cards are released only by the asking session's own hook (or the headless deliverer), and hook menu cards belong to the menu arm; neither ever reaches the typed socket route.
- **Delivery log.** Every attempt logs `dtach=<bool> terminal=<wezterm|ghostty|...|none|skipped>` beside the verdict and reason (a delivered attempt now carries the dtach flag too), so a no-pane refusal states whether the session runs under dtach and which terminal holds its attach client. The terminal needs a full `ps` snapshot, so it is resolved only on a refused attempt (`refuse` / `no-pane`); a waiting `retry`, a delivered attempt and every other verdict log `skipped` and skip the snapshot, which otherwise sat inside the delivery loop and delayed the next attempt.

## Headless resume after a restart

The headless answer arm decides whether a reaped session can be resumed from the **spawn ledger**, never from the wrapper roster (`pkg/headless-answer.go` `CanResume`):

- **The ledger owns the mode.** A session is resumable only when its ledger row says `mode: headless`. The wrapper removes a dead session's record at adoption (`claude-supervisor` `Adopt()`), so the wrapper roster (`GET /api/1.0/sessions`) cannot answer for a reaped session and is not read. An absent row, `interactive` or `cluster` refuses, naming the record. A ledger read error is unknown, not missing: `CanResume` reports a retry and the refusal is not final.
- **The transcript's last entrypoint is not a resume veto.** A session spawned headless and later opened as a tab keeps its ledger row at `headless` while the transcript's last record carries `entrypoint: cli`; after the tab ends the headless path resumes it like any other ledger-headless worker, and the answer is delivered exactly once. The transcript is not read for the resume decision. A dead tab session whose ledger row says `interactive` keeps its refusal through the ledger mode check above.
- **The resume cwd is resolved only when the wrapper must actually resume.** The message route is tried first: a live session delivers as before and never consults the ledger, so a missing row, a missing cwd, a removed spawn directory or a ledger read error cannot block a live delivery. Only when the message route answers 404/410 does the resolver read the ledger row's `cwd`: an absent row or empty cwd refuses naming the record, a directory that no longer exists refuses with "the spawn directory no longer exists" (no local path on the card or in the log), and a ledger read error is a retry within the item's bound. The resume request is `POST /api/1.0/sessions` with `{"resume": <id>, "cwd": <ledger cwd>}` — identical whether or not the wrapper roster holds a row.
- **Safety stays in the wrapper.** `reserve()` on the resume refuses `409` when the session is held, live on the heartbeat/registry union, held by a live process, or already being resumed; the client retries only the transient 409 pair and refuses the rest with the wrapper's reason. At-most-one delivery stays the arm's own reservation and outcome state.
- **The refusal names the missing record on the first attempt.** When a session cannot be resumed, the recorded refusal reason appends the ledger reason after "cannot be resumed through the headless path: …" so the card shows why without waiting for the park bound.
