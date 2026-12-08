---
status: draft
branch: fix/vault-denied-recovery
---

## Summary

- `attention-controller` reads `~/Documents/Obsidian/private-personal` to resolve which tier owns a card. When the macOS Documents grant is not in force for the running process, every one of those reads returns `operation not permitted`, `GoalScope.TopicOf` answers `ok=false`, and `nextTarget` climbs `goal→fleet` as though the goal had no declaring topic.
- Measured 2026-12-08: **23,350 failure lines in three bursts** (09:39–09:50Z pid 53874, 16:31–16:41Z pid 26892, 20:17–20:21Z pid 96235). Two bursts ended only when the process was replaced; one cleared on its own after four minutes.
- The failure is invisible except in the log: the board shows a correctly-targeted `fleet` card, and nothing says the topic rung was skipped.
- The fix is two behaviours inside this repo: **a sustained denial exits the process** so launchd's `KeepAlive` starts a successor whose grant is evaluated afresh, and **a denial that survives restarts posts a card** naming the unreadable path instead of degrading silently.
- ⚠️ The exit must not be placed inside `goalScope`: its contract declares `ok=false` the fail-open answer and names "an unreadable vault" as one of its cases (`pkg/session-goal-scope.go:29-78`).

## Problem

The Documents-folder grant is evaluated per process. A process that was denied keeps returning `EPERM` for the rest of its life, and the controller has no way to tell "this vault has no topic for this goal" from "I cannot read the vault at all". Both collapse to `ok=false`.

The consequence is silent and systematic. `pkg/escalation-job.go` `nextTarget` documents the fallback as deliberate — *"A goal with no declaring topic climbs straight to the fleet"* — which is correct for a goal that genuinely has no topic and wrong for one whose topic page exists but cannot be read. During the 20:17–20:21Z burst the agent read `23 Topics` again by 20:22:51Z, so the same process alternated between correct and skipped routing with no change in its configuration.

Nothing surfaces it. The card is targeted `fleet`, which is a legal target; the board renders it; the fleet manager answers it. The only record is a `V(2)` line in a log file with no reader.

## Goal

A sustained inability to read the vault recovers without a human, and an inability that survives recovery becomes visible as a card.

## Desired Behavior

1. **Three denials inside ten minutes exit the process** with the literal line `vault read denied: exiting` at `Error`. launchd restarts it (`KeepAlive: true`, `ThrottleInterval: 30`, both verified on the installed plist) and the successor's grant is evaluated afresh.
2. **Three exits inside the same ten minutes stop the exit loop and post exactly one card** naming the unreadable path, so a genuinely absent grant degrades to a visible card rather than a restart storm. The exit count survives the process that recorded it.
3. **Per-call behaviour is unchanged**: `GoalScope` still answers `ok=false` for an unreadable vault and every caller still walks its fallback chain.

## Non-goals

- Changing `GoalScope`'s interface or its fail-open contract. Every caller depends on `ok=false` meaning "cannot resolve here, keep walking".
- Changing `nextTarget`'s ladder, the tier model, or any routing decision.
- Granting Full Disk Access, editing the launchd plist, or touching the cask. The grant is an operator step recorded in `65 Runbooks/Attention Controller - Restart.md`.
- Detecting a *partial* unreadability (one file unreadable, the directory listable). This change keys on the directory and file reads `goalScope` already performs.
- Retrying the read, caching the vault, or adding a backoff. The process restart is the recovery; a cache would serve stale ownership exactly when a manager changes.
- Making the topic rung's absence loud when the vault **is** readable — a goal that genuinely declares no topic is correct behaviour today.

## Assumptions

- launchd restarts an exited job: the installed plist carries `KeepAlive: true` and `ThrottleInterval: 30` (read this session with `PlistBuddy -c 'Print :KeepAlive'` and `-c 'Print :ThrottleInterval'`).
- A successor process gets a fresh TCC evaluation. Evidence: two of the three measured bursts ended at a process replacement; the third ended four minutes into the same process, which is why the criterion below requires the recovery to be visible as a *different* pid rather than merely "no failures now".
- `os.ReadDir`/`os.ReadFile` on the vault return `EPERM` (TCC) or `EACCES` (mode) for the denial case, and other errors (e.g. `ENOENT`) for a genuinely missing path. Only the first two indicate a grant problem; a missing path must keep failing open without counting.
- `-datadir` is writable by the controller and survives a restart — it already holds the BoltDB store.

## Constraints

- ⚠️ **The denial seam must not drop the `TierManager` implementation.** `pkg/owner-tier.go:115` does `manager, ok := o.scope.(TierManager)`. A decorator that implements only `GoalScope` makes that assertion fail silently and `NextTier` stops lifting, re-opening the 2026-12-06T23:29:12Z incident documented at `pkg/owner-tier.go:100-103` (a goal manager's own card left on a tier nobody answers). The seam is therefore an optional callback on the existing concrete type, not a wrapper.
- ⚠️ **The exit count must be durable.** It is a cross-process fact: the process that exits cannot count its successors' exits from memory. Persist it in `-datadir` (a small file of exit timestamps, pruned to the window) and read it on start.
- The exit threshold, the exit-count threshold and the window are fixed policy, not configuration: three, three and ten minutes. The shortest tier window is 120 s, so a restart cycle stays well inside one escalation deadline.
- Only `EPERM` and `EACCES` count. Any other error must keep the fail-open path and increment nothing.

## Failure Modes

| Trigger | Expected behaviour | Recovery |
|---|---|---|
| Denial outlives the loop guard (grant genuinely absent) | Three exits, then one card naming the path; no fourth exit | Operator grants Documents access per the runbook; the next start reads again |
| Denial while a card is mid-escalation | The in-flight pass keeps its fail-open answer; the exit happens after the pass returns | launchd restarts; the escalation job re-reads on the next tick |
| Process exits mid-escalation pass | The item keeps its current target; no partial write (the store is transactional) | The successor's next pass re-evaluates it |
| `-datadir` unwritable so the exit count cannot persist | Treat an unpersisted count as zero (never as "guard tripped") and log at `Warning` | Operator fixes permissions; behaviour degrades to repeated exits, never to silence |

## Do-Nothing Option

Leave it. Cost: 23,350 log lines a day during a burst, and every `goal→fleet` hop in that window skips the topic tier — the exact over-routing the parent goal's SC2 measures. The failure is silent, so it is discovered by a post-deploy reading, not by an alert. Against that, the fix costs up to three process restarts per burst (~90 s of API downtime at `ThrottleInterval: 30`), which is the trade this spec accepts because a card on the wrong tier is worse than a board that is briefly unavailable.

## Security / Abuse Cases

| Case | Assessment |
|---|---|
| A readable-but-hostile vault path makes the controller exit repeatedly | The loop guard caps exits at three per ten minutes and then posts a card; the exit is never unbounded. |

## Acceptance Criteria

- [ ] **A sustained denial exits the process, and the exit names the reason.** Evidence: a spec drives the denial callback three times inside the window with an injected clock and an injected `exit` that records the call; the third call invokes `exit` exactly once and the first two do not. The production log line is the literal `vault read denied: exiting`.
- [ ] **The exit count is durable, and the guard trips across real restarts.** Evidence: after an exit, the count file in `-datadir` holds the exit timestamp; a fresh watcher constructed from that directory reads it and, on the third exit inside the window, does not exit again but posts. A spec asserts the count survives a simulated restart (construct watcher A, record an exit, construct watcher B from the same directory, assert it sees one).
- [ ] **The loop guard stops the exit after three exits and posts exactly one card.** Evidence: a spec drives nine denials across four windows' worth of exits; `exit` is invoked exactly three times, the injected `post` exactly once, and a fourth exit never happens. With a nil `post` the guard logs and does not panic.
- [ ] **`GoalScope`'s fail-open behaviour is unchanged, and `TierManager` still asserts.** Evidence: every existing spec in `pkg/` that asserts `ok=false` for an unreadable vault passes unmodified; a spec asserts `NextTier` still lifts through the seam (the `TierManager` assertion succeeds), and that a `NewGoalScope` built without the hook behaves exactly as before.
- [ ] **Only a denial counts.** Evidence: a spec feeds `os.ErrNotExist` and an arbitrary wrapped error through the callback path; neither increments the counter, and no exit follows any number of them.
- [ ] **The card names the unreadable path and lands on a stated tier.** Evidence: the posted payload contains the `-vault-dir` value, the card's target is `fleet` (the tier that answers a card whose goal cannot be resolved), and the dedup key is **independent of process identity** so a restart storm produces one open card rather than one per denial — a spec asserts two watchers built from different process identities produce the same key for the same path.
- [ ] `make precommit` exits 0.
- [ ] **The induced run proves the whole loop end to end, on a scratch instance, in the `EACCES` branch.** Evidence:
      ```
      mkdir -p /tmp/ac-denied && chmod 000 /tmp/ac-denied
      # 1. start, then seed one card so the escalation job has something to escalate
      ./attention-controller -listen=localhost:18099 -datadir=/tmp/ac-sc5 -vault-dir=/tmp/ac-denied -v=2 >> /tmp/ac-sc5.log 2>&1 &
      curl -s -X POST http://localhost:18099/api/1.0/attention -H 'Content-Type: application/json' \
        -d '{"producer_id":"spec-027","producer_kind":"cron","liveness_ref":"owner:spec-027","dedup_key":"spec-027-seed","interrupt_class":"pick","payload":"seed","answer_mechanism":"message"}'
      # 2. wait past the goal-tier window so EscalateOnce reaches nextTarget -> TopicOf
      sleep 150
      # 3. supervised restarts, so the loop guard can trip
      for i in 1 2 3 4; do ./attention-controller -listen=localhost:18099 -datadir=/tmp/ac-sc5 -vault-dir=/tmp/ac-denied -v=2 >> /tmp/ac-sc5.log 2>&1; sleep 150; done
      grep -c 'vault read denied: exiting' /tmp/ac-sc5.log     # expect >= 1
      curl -s http://localhost:18099/api/1.0/attention | grep -c '/tmp/ac-denied'   # expect >= 1
      ```
      ⚠️ **Why each part is load-bearing:** with a fresh `-datadir` the store is empty, `EscalateOnce` reads nothing, and no vault read happens at all — the seed is what gives the job something to escalate (`pkg/escalation-job.go:92` skips an item whose `escalate_at` has not passed). And `… &` is not launchd, so without the supervised loop nothing restarts the process and the guard can never trip. `chmod 000` exercises `EACCES`; the TCC `EPERM` branch is covered by AC1's injected callback, not by this run. Cleanup: kill the scratch pids, `chmod 755 /tmp/ac-denied`, remove `/tmp/ac-denied` and `/tmp/ac-sc5`.

## Verification

```
make precommit
# then the AC8 block above, in full
```

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | `goalScope` denial callback + `TierManager`-preserving seam + unit specs | 1, 3 | AC1, AC4, AC5 | — |
| 2 | Durable exit counter in `-datadir`, loop guard, card push + dedup | 1, 2, 3 | AC2, AC3, AC6 | 1 |
| 3 | `main.go` wiring of exit and post, plus the induced end-to-end run | 3, 4 | AC7, AC8 | 1, 2 |
