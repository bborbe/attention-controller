---
status: approved
approved: "2026-12-01T21:43:35Z"
branch: fix/manager-tier-answer-grace
---

## Summary

- A gate the routine policy holds for a manager (`rule=tier-manager`) is answered by an **automated arm** seconds later, before the manager's wake pass has had its second tick.
- Measured 2026-12-01 over a 24.7 h window: of **98** undelivered agent-session tier-manager gates, **80 were answered by an automated arm** — `attention-watch-auto` 54 (`Python-urllib`), `supervisor` 26 (`Go-http-client`) — against 14 by the operator's board and 4 by none. Median card lifetime **46 s**; a lone wake needs **two 10 s ticks** to be typed; the escalation rung is **120 s**.
- The answer path has no tier check for this class: `operatorTier()` returns false for every `permission` card by construction, so a permission card the routine policy declined for a manager is answerable by any caller that declares an arm.
- Add a **120 s grace window**: a `permission` card whose attempt record carries a `held` sub-record under `tier-manager` refuses an answer from an arm that is neither the operator's nor a manager's, for 120 s from `asked_at` (falling back to `created_at`). The sub-record is first-write-wins, so another arm's `failed`/`retried` write cannot erase it. After the window every arm answers exactly as today.
- 120 s clears the wake's two-tick minimum (~20 s) and the measured answer latency (median 46 s), and bounds the worst case to a **120 s delay** rather than the card's 24 h expiry.

## Problem

The delivery path has two halves. The manager half works when it is reached. The answer half races it and wins.

Measured on the live board, 2026-11-30T19:46:07Z → 2026-12-01T20:27:00Z:

- **Produced:** 220 distinct `rule=tier-manager` items (`routine-gate-settle-job.go:232 action=hold_routine_gate`), 218 of them from agent-role producers.
- **Delivered to a manager:** 120/218 = 55.0% by the emission join.
- **The 98 misses split:** 67 never queued, 23 queued but never drained, 8 queued-and-drained (an instrument gap).
- **Who answered the 98 misses** (`GET /api/1.0/attention/{id}`): `attention-watch-auto` 54, `supervisor` 26, `attention-board` 14, none 4.

The traced item `3646a0e401f31290910a8d39b7794e2e` shows the race end to end: held `rule=tier-manager` at 22:50:38.479Z, `pane-carrier` verdict `no-pane`, answered at 22:50:49.770Z by `answered_by: supervisor` with `user_agent: Go-http-client/1.1`, the headless arm then delivered that answer back to its own pane-less producer, settled 22:50:50.706Z. **12.2 s, zero wake lines.**

Why the wake cannot win it: `ManagerWakeInterval` is 10 s and `ManagerWakeBatchWindow` is 5 s with a quiet test that needs a pass *after* the last arrival, so a lone card needs two ticks (~20 s) to be typed; the escalation rung is `GoalTierWindow` 120 s. An automated arm answers in 12–46 s.

Why the wake path cannot be fixed instead: a busy composer is the `default` branch of `typeBatch` (`manager-wake-job.go:1195`) — `retry`, which keeps the batch and retries every pass. `parks` is set only on `DeliveryNoPane`/`DeliveryRefuse` (`:1189`, `:1192`). The batch already retries; the card is simply gone before the composer frees.

## Goal

A card the routine policy declined for a manager survives long enough for the manager's wake to be typed, without ever stranding a pane-less worker past a bounded delay.

## Non-goals

- **Changing the wake path.** It already retries every pass; reading the pending-wake store back would change nothing for the 23.
- **Changing the escalation windows.** `GoalTierWindow` stays 120 s; this change does not move the climb.
- **Gating the operator or a manager.** `operatorArm()`'s set and a manager arm answer inside the window exactly as they do outside it.
- **Gating any card not held under `tier-manager`.** A permission card with no attempt, or one held under `bash-denied-path` / `no-routine-rule` / `tier-operator`, is untouched.
- **A hard gate.** No card is refused after the window; the automated arms resume.
- **Changing `attention-watch.py`'s read-only allowlist** or any client's behaviour. The refusal is the store's, so every client is governed by one rule.

## Assumptions

- The settle arm writes the attempt with `carrier = <rule>` and `outcome = held` before any answer lands (`routine-gate-settle-job.go:306`, `pkg/attention-store-attempt.go:33`).
- `asked_at` is the gate's own ask time and is preferred over `created_at`; it is a pointer and may be absent.
- The operator's arms are exactly `OperatorTierArms` (`operator`, `attention-board`, `supervisor:attention-next`); the manager's arm contains `gate-answerer` or equals `manager`.
- `answered_by` is a caller declaration, as it already is for `ErrOperatorTierLowerArm` — the store can refuse the declared arm, never verify it.

## Acceptance Criteria

- [ ] `make precommit` exits 0.
- [ ] **A held tier-manager permission card refuses an automated arm inside the window** — a spec creates a permission item, records a `held` attempt with carrier `tier-manager`, and answers it 30 s after `asked_at` with `attention-watch-auto`; the store returns `ErrManagerTierAnswerGrace` and the item is still `open`.
- [ ] **The operator's board and a manager arm answer the same card inside the window** — the same fixture answered by `attention-board` and by `supervisor:gate-answerer` both succeed.
- [ ] **After the window the automated arm answers** — the same fixture with a clock 121 s past `asked_at` succeeds and the item is `answered`.
- [ ] **The delivery arm's own release write lands inside the window** — the same fixture: a manager answers at 30 s, then the delivery arm posts the `resolved_by` write at 40 s; the second write succeeds and the item settles as delivered. ⚠️ Without this AC a guard placed at the top of `answerTransitionAllowed` passes every other criterion while refusing the release and leaving every held card unsettled.
- [ ] **A non-empty `resolved_by` on a FIRST write is NOT exempt** — the same fixture: `attention-watch-auto` answers at 30 s **with** `resolved_by` set; the store returns `ErrManagerTierAnswerGrace` and the item is still `open`. ⚠️ Added 2026-12-02 after the deployed build was bypassed: `attention-answer.py` stamps `resolved_by` from `CLAUDE_CODE_SESSION_ID` on every answer, so the automated watcher sends one too (measured on item `49f33144…`: refused at 6.4 s without it, answered at 30.9 s when the watcher's request carried it). The release-write exemption is scoped to a second write — `item.AnsweredAt != nil` — which is the only record that distinguishes the delivery arm's release from an automated arm's first attempt.
- [ ] **Cards not held under `tier-manager` are untouched** — a permission card with no attempt, and one whose latest attempt is `held` under `bash-denied-path`, both answer as today inside the window.
- [ ] **A non-permission card is untouched** — a `message` card with a `tier-manager` attempt answers as today (the rule governs the permission class only).
- [ ] **The refusal is distinguishable on the wire** — the handler maps `ErrManagerTierAnswerGrace` to the new code `MANAGER_TIER_ANSWER_GRACE` and HTTP 409, not to the generic validation conflict; evidence: `go test ./pkg/handler/...` asserts the code and status on a refused answer.
- [ ] **`CHANGELOG.md` carries an `## Unreleased` bullet** — `grep -c '^## Unreleased$' CHANGELOG.md` prints `1` **and** `grep -A3 '^## Unreleased$' CHANGELOG.md | grep -c 'grace'` is at least `1` (the heading alone is satisfiable by an empty section).
- [ ] **The contradicting prose is corrected** — `docs/operator-tier.md` says the `permission` class is "not governed here … a manager-tier permission answer must keep landing", and the comment at `pkg/operator-tier.go:102-106` says the same. This rule governs exactly that class with a 120 s delay, so both are updated to name the grace. Evidence, per file and per phrase: `git grep -c 'not governed here' docs/operator-tier.md` prints `0`, `git grep -c 'must keep landing' pkg/operator-tier.go` prints `0`, and `git grep -n 'ManagerTierAnswerGrace' docs/operator-tier.md pkg/operator-tier.go` is non-zero on both. ⚠️ The Go comment never used the phrase "not governed here" — an AC that grepped it would pass today and prove nothing.

## Verification

```bash
make precommit
go test ./pkg/... -count=1            # the store specs live in pkg/answer_test.go / pkg/answer-hold_test.go
go test ./pkg/handler/... -count=1    # AC6: the answer handler's error-code mapping
git grep -n 'ErrManagerTierAnswerGrace' pkg/   # store error, handler mapping, specs
```

The behavioural probe is the four-fixture comparison in the Acceptance Criteria: the same item, the same arm, four clocks/arms (30 s automated, 30 s operator, 40 s release write, 121 s automated). A change that refuses everywhere fails the operator and release fixtures; one that refuses nowhere fails the first.

## Desired Behavior

For a `permission` item whose attempt record carries a `held` sub-record with `carrier: tier-manager` (or, on a record written before that sub-record shipped, a top-level `outcome: held` with `carrier: tier-manager`), and whose age from `asked_at` (or `created_at`) is under `ManagerTierAnswerGrace`:

| arm | verdict |
|---|---|
| `operator`, `attention-board`, `supervisor:attention-next` | allowed |
| `manager`, `supervisor:gate-answerer` | allowed |
| **any arm on a RELEASE write (a SECOND write: `resolved_by != ""` and `answered_at != nil`)** | **allowed** |
| `attention-watch-auto`, `supervisor`, any other arm | refused with `ErrManagerTierAnswerGrace` |

At 120 s or older, every arm is allowed. Every other item is unaffected.

⚠️ **The release write is exempt, and that exemption is load-bearing.** A held permission card is settled by a second `Answer` carrying `resolved_by` — the delivery arm's own write, which `heldAnswerRefused` (`pkg/attention-store-hold.go:66`) deliberately exempts for the `permission` class so the release path can attach the resolver. That write carries the delivery arm (`watcher:attention-watcher`), which is neither operator nor manager; without this exemption the guard would refuse it for up to 120 s and **every held card inside the window would stay open and never settle**. The exemption mirrors `heldAnswerRefused` exactly.

⚠️ **The exemption is scoped to a SECOND write (`answered_at != nil`), not to `resolved_by != ""` alone — corrected 2026-12-02 after the first build was bypassed.** `attention-answer.py` stamps `resolved_by` from `CLAUDE_CODE_SESSION_ID` on every answer it posts, so the automated watcher (launched from a manager's session) sends a non-empty value too. The first build exempted any non-empty `resolved_by` and the watcher answered a held gate at 30.9 s; the same request without `resolved_by` had been refused at 6.4 s. The delivery arm's release write always follows the manager's first answer, so `answered_at != nil` is the discriminator the store can actually see.

## Constraints

- The check lives inside the answer transaction (`answerTransitionAllowed`, `pkg/attention-store-hold.go`), reading the attempt inside the same transaction — never a separate `View` then `Update`.
- **A release write is exempt (`resolvedBy != ""` AND `item.AnsweredAt != nil`)**, mirroring `heldAnswerRefused` but scoped to a second write; see § Desired Behavior.
- The grace is **independent of the escalation clock**. `GoalTierWindow` is also 120 s, so the two fire at roughly the same moment; they are not coupled. The rule keys on the attempt carrier, not on `target`, so a card that escalated to `topic:`/`fleet:` while still carrying a `tier-manager` hold inside its window is still governed — which is correct, because the manager's chance does not end when the card climbs.
- The clock is the store's (`a.currentDateTimeGetter.Now()`), never a caller's.
- The refusal is a distinct sentinel in `pkg/errors.go`, wrapped with `github.com/bborbe/errors`, never `fmt.Errorf`.
- No item schema change: the hold is read from the existing attempt record, never added to the item. The attempt record gains a `held` sub-record so the hold survives a later arm's last-write-wins overwrite — 2026-12-03, item `4864d5f1`: `claude-wrapper`'s `failed` write erased `tier-manager`/`held` and a `supervisor` answer landed 30 s into the window with no refusal line.

## Failure Modes

| Trigger | Expected | Recovery |
|---|---|---|
| No attempt record (`attempt == nil`) | Not refused — a gate that never reached the settle arm is not this rule's population | None needed; re-read the attempt |
| A settled delivery overwriting the hold | `carryHold` clears the `held` sub-record on a `delivered` write, so a delivered card is never refused | None needed; the guard reads `attempt.Held` |
| Another arm's `failed`/`retried` write overwriting the hold | `carryHold` carries the `held` sub-record forward first-write-wins, so the guard still refuses | None needed — the escape measured 2026-12-03 on item `4864d5f1` |
| The delivery arm's release write refused (`resolved_by != ""` on a second write) | Exempt, so the card settles | Covered by the release-write AC; a guard without the exemption leaves every held card open |
| An automated arm sends `resolved_by` on its FIRST write | Refused — a first write is not a release write | Covered by the first-write AC; exempting any non-empty `resolved_by` lets `attention-watch-auto` answer inside the window (measured 2026-12-02) |
| A manager that never answers | After 120 s the automated arms resume | Delay bounded at 120 s, never the 24 h expiry |
| Clock skew: a future-dated `asked_at` | Window extends, bounded by the `created_at` fallback and the card's own expiry | Verify with a future-dated `asked_at` fixture |
| The escalation rung fires at the same 120 s | The rule keys on the attempt carrier, not `target`, so the card stays governed inside its window | Intended: the manager's chance does not end when the card climbs |

## Security / Abuse Cases

`answered_by` is a declaration; a caller that names itself `attention-board` bypasses the window. So is `resolved_by` — on a second write it is the release-write exemption, and a caller that sends it on a first write is refused (it is not a release write). Both are the trust model `ErrOperatorTierLowerArm` already carries: the store can refuse the declared arm, never verify it. The arms that would need to lie are the ones this change is aimed at, on a local, single-operator boundary. No credential, token or payload content is read or written by the rule.

## Suggested Decomposition

One prompt: add the sentinel + code, the guard in `answerTransitionAllowed` with its two new parameters, the `Answer` wiring, the handler mapping, the specs, and the CHANGELOG bullet.

## Do-Nothing Option

Keep today's behaviour: 80 of 98 manager-tier gates are answered by an automated arm, the goal's clause ("every prompt it covers is answered by the manager or the policy") stays unmet, and the row's SC2 stays at 55.0%. The cost of doing nothing is measured, not hypothetical.

## Related

- [[The Wake Job Types Only 12 of 181 Tier-Manager Gates Into a Manager Pane]] — the task this spec serves, with the full measurement.
- `pkg/operator-tier.go` — the `ErrOperatorTierLowerArm` precedent this rule mirrors.
- `pkg/attention-store-pending-wake.go` — the durable wake record, unchanged here.
