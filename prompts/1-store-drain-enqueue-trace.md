---
spec: []
status: draft
created: "2026-12-13T08:00:00Z"
---

# Trace why a deferred wake takes longer than one manager turn to be queued

<summary>
- A deferred wake's batch carries a probe count, so a long age can be read as "one pass" or "many passes".
- A card's entry into a batch logs its own `created_at` beside the batch's `first_seen`, so the attribution wait is separable from the in-batch wait.
- The deferral logs the batch age and probe count at the same verbosity the production daemon already runs.
- The two ambiguous delivery verdicts (`resolved`, `retry`) log at V(2), so the route a deferral took is visible without raising the daemon's verbosity.
- `make precommit` passes.
</summary>

<objective>
Add the log lines that separate the two halves of the store drain's enqueue lag — the wait for a card to be attributed to a live manager, and the wait inside that manager's wake batch — plus a per-batch probe counter and a verbosity fix that makes the deferral route observable in production.
</objective>

<context>
Measured on 2026-12-12 against the live emission log: the store drain's p50 delivery latency is 231 s, of which the enqueue leg (`created_at -> first wake_queued`) is 135 s and the post-enqueue wait is 35 s. The enqueue leg is 90% of the excess over the manager's 81 s turn gap.

The enqueue leg is not explained by any single route today. Of 21 drained items, 14 were never typed at all and only one carried wake-budget refusals, so "waiting for the typed arm to give up" is ruled out. `persistDeferredWakes` is reached from exactly four places, and they are not distinguishable from the current log:

- budget refused — already logs `wake_budget_spent` at V(2);
- `DeliveryNoPane` — already logs `no-pane` at V(2), and **parks** the pass;
- `DeliveryRefuse` — already logs `refuse` at V(2), and **parks** the pass;
- `DeliveryResolved` and `retry` — both log `action=deferred` at **V(3)**, which production does not run.

So two of the five routes are invisible, and no log line says how long a batch waited or how many passes it survived before deferring.

Read before changing anything:

- `pkg/manager-wake-job.go` — `managerWakeBatch` (the struct around :348), `enqueue` (around :893), `processBatch` (around :993), `typeBatch` (around :1529), and the two `glog.V(3).Infof("job=manager-wake action=deferred …")` calls in `typeBatch`.
- `pkg/manager-wake-job_internal_test.go` and `pkg/manager-wake-job_test.go` — the existing specs for these paths.
- `CHANGELOG.md` — the existing `## Unreleased` section; keep its current bullets.
</context>

<requirements>
### A. The batch carries a probe count

1. Add a field to `managerWakeBatch`, after `queued`:

   ```go
   // passes counts the probes this batch has survived. It separates "the batch
   // is young and the pane is busy" from "the batch has been re-probed dozens of
   // times without delivery" when an enqueue lag is investigated: a large age
   // with one pass is a scheduling gap, a large age with many passes is a pane
   // that never opened.
   passes int
   ```

2. In `processBatch`, increment it once per real probe — after the two early returns and before `p.dropDelivered`, so a batch that was skipped by the deferral window or the batch window is not counted as a probe.

### B. The entry lag is logged

3. At the end of `enqueue`, after `p.stats.enqueued++`, log the card's own creation time beside the batch's start:

   ```go
   if !item.CreatedAt.IsZero() {
       glog.V(2).Infof(
           "job=manager-wake action=wake_enqueue_lag manager=%s item=%s created_at=%s first_seen=%s lag_s=%.1f",
           manager,
           item.ItemID,
           item.CreatedAt.String(),
           batch.firstSeen.String(),
           p.now.Time().Sub(item.CreatedAt.Time()).Seconds(),
       )
   }
   ```

   `lag_s` is the attribution wait: how long the card existed before it reached this manager's batch. It is the quantity nothing records today.

### C. The deferral logs its age and probe count

4. In `processBatch`, inside the `len(typed) == 0` branch and immediately before `p.deferBatch`, log:

   ```go
   glog.V(2).Infof(
       "job=manager-wake action=wake_defer manager=%s producer=%s items=%v age_s=%.1f passes=%d",
       manager,
       producer,
       batchItemIDs(batch),
       p.now.Time().Sub(batch.firstSeen.Time()).Seconds(),
       batch.passes,
   )
   ```

   `age_s` is the in-batch wait and `passes` the number of probes that produced it. Together with `lag_s` this decomposes the enqueue leg without any new store field.

### D. The two ambiguous routes become visible

5. Change the two `glog.V(3).Infof(` calls in `typeBatch` that log `action=deferred` — the `DeliveryResolved` case and the `default` (retry) case — to `glog.V(2).Infof(`. Change nothing else about them.

   Leave the `glog.V(3).Infof("job=manager-wake action=parked …")` call alone; it is a different route and is already covered by `no-pane`/`refuse` at V(2).

### E. Changelog

6. `CHANGELOG.md` currently has **no** `## Unreleased` section — it opens with `## v0.148.6`. Create the section immediately above `## v0.148.6` (below the SemVer preamble) and add exactly one bullet under it describing the added trace, in the file's existing style. Do not touch any released section, and do not create a second `## Unreleased` heading.
</requirements>

<constraints>
- Every added log line is `V(2)`-gated. `glog.Infof` without a `V(n)` gate is not acceptable.
- Read the clock from `p.now` (the injected `libtime.DateTime`). Never `time.Now()`, and never construct a clock.
- Duration arithmetic goes through `p.now.Time().Sub(...)` — `libtime.DateTime` exposes `Time()`; do not add arithmetic to the type itself.
- No new store field, no new persisted record, no change to `PutPendingWake`, `DrainPendingWakes`, `reserveDrainedWake` or the wake-event kinds. This prompt adds observation only; it does not change delivery behaviour.
- Do not change `ManagerWakeInterval`, `ManagerWakeBatchWindow`, `WakeBudgetCap` or `WakeBudgetWindow`.
- Do not change the `typeBatch` signature or any other function signature.
- Existing tests must still pass. If a spec asserts an exact log line count or an exact `V(3)` call, update that assertion to match the new verbosity rather than reverting the change.
- Do NOT commit — dark-factory handles git.
- `make precommit` must pass.
</constraints>

<verification>
- `make test` — passes, including the manager-wake specs.
- `make precommit` — exits 0.
- `grep -c 'passes int' pkg/manager-wake-job.go` — prints `1`.
- `grep -c 'action=wake_enqueue_lag' pkg/manager-wake-job.go` — prints `1`.
- `grep -c 'action=wake_defer' pkg/manager-wake-job.go` — prints `1`.
- `grep -c 'batch.passes++' pkg/manager-wake-job.go` — prints `1`.
- `grep -c 'glog.V(3).Infof' pkg/manager-wake-job.go` — prints `1` (only the `parked` line remains).
- `grep -c 'action=deferred' pkg/manager-wake-job.go` — prints `2`, and `grep -n 'action=deferred' pkg/manager-wake-job.go` shows both under `V(2)`.
- `grep -c 'time.Now()' pkg/manager-wake-job.go` — prints `0`.
- `grep -c '^## Unreleased$' CHANGELOG.md` — prints `1`.
- `git diff --stat` shows `pkg/manager-wake-job.go` and `CHANGELOG.md` only.
</verification>
