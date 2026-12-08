---
status: draft
branch: fix/vault-denied-recovery
---

## Summary

- `attention-controller` reads `~/Documents/Obsidian/private-personal` to resolve which tier owns a card. When the macOS Documents grant is not in force for the running process, every one of those reads returns `operation not permitted`, `GoalScope.TopicOf` answers `ok=false`, and `nextTarget` climbs `goal→fleet` as though the goal had no declaring topic.
- Measured 2026-12-08: **23,350 failure lines in three bursts** (09:39–09:50Z pid 53874, 16:31–16:41Z pid 26892, 20:17–20:21Z pid 96235). Two bursts ended only when the process was replaced; one cleared on its own after four minutes.
- The failure is invisible except in the log: the board shows a correctly-targeted `fleet` card, and nothing says the topic rung was skipped.
- The fix is two behaviours, both inside this repo: **a sustained denial exits the process** so launchd's `KeepAlive` starts a successor whose grant is evaluated afresh, and **a denial that survives restarts posts a card** naming the unreadable path instead of degrading silently.
- ⚠️ The exit must not be placed inside `goalScope`: its contract declares `ok=false` the fail-open answer and names "an unreadable vault" as one of its cases (`pkg/session-goal-scope.go:29-78`). A single denial is a legal answer every caller already handles.

## Problem

The Documents-folder grant is evaluated per process. A process that was denied keeps returning `EPERM` for the rest of its life, however long that is, and the controller has no way to tell "this vault has no topic for this goal" from "I cannot read the vault at all". Both collapse to `ok=false`.

The consequence is silent and systematic. `pkg/escalation-job.go` `nextTarget` documents the fallback as deliberate — *"A goal with no declaring topic climbs straight to the fleet"* — which is correct for a goal that genuinely has no topic and wrong for one whose topic page exists but cannot be read. During the 20:17–20:21Z burst the agent read `23 Topics` again by 20:22:51Z, so the same process alternated between correct and skipped routing with no change in its configuration.

Nothing surfaces it. The card is targeted `fleet`, which is a legal target; the board renders it; the fleet manager answers it. The only record is a `V(2)` line in a log file with no reader.

## Goal

A sustained inability to read the vault recovers without a human, and an inability that survives recovery becomes visible as a card.

- Three denials inside ten minutes exit the process with `vault read denied: exiting` at `Error`. launchd restarts it (`KeepAlive: true`, `ThrottleInterval: 30` — both verified on the installed plist) and the successor's grant is evaluated afresh.
- Three exits inside the same ten minutes stop the exit loop and post one card naming the unreadable path, so a genuinely absent grant degrades to a visible card rather than a restart storm.
- Per-call behaviour is unchanged: `GoalScope` still answers `ok=false` and every caller still walks its fallback chain.

## Non-goals

- Changing `GoalScope`'s interface or its fail-open contract. Every caller depends on `ok=false` meaning "cannot resolve here, keep walking".
- Changing `nextTarget`'s ladder, the tier model, or any routing decision.
- Granting Full Disk Access, editing the launchd plist, or touching the cask. The grant is an operator step recorded in `65 Runbooks/Attention Controller - Restart.md`.
- Detecting a *partial* unreadability (one file unreadable, the directory listable). This change keys on the directory and file reads `goalScope` already performs.
- Retrying the read, caching the vault, or adding a backoff. The process restart is the recovery; a cache would serve stale ownership exactly when a manager changes.

## Assumptions

- launchd restarts an exited job: the installed plist carries `KeepAlive: true` and `ThrottleInterval: 30` (read this session with `PlistBuddy -c 'Print :KeepAlive'` and `-c 'Print :ThrottleInterval'`).
- A successor process gets a fresh TCC evaluation. Evidence: two of the three measured bursts ended at a process replacement; the third ended four minutes into the same process, which is why the criterion below requires the recovery to be visible as a *different* pid rather than merely "no failures now".
- `os.ReadDir`/`os.ReadFile` on the vault return `EPERM` (TCC) or `EACCES` (mode) for the denial case, and other errors (e.g. `ENOENT`) for a genuinely missing path. Only the first two indicate a grant problem; a missing path must keep failing open without counting.
- The store is available at the point the card is posted: `main.go` constructs the store before the escalation jobs.

## Acceptance Criteria

- [ ] **A sustained denial exits the process, and the exit names the reason.** Evidence: a spec drives `VaultDeniedWatch.Denied` three times inside the window with an injected `now` and an injected `exit` that records the call; the third call invokes `exit` exactly once, and the first two do not. The production log line is the literal `vault read denied: exiting`.
- [ ] **The loop guard stops the exit after three exits and posts instead.** Evidence: a spec drives nine denials across four windows' worth of exits with the same injections; `exit` is invoked exactly three times, the injected `post` is invoked once, and a fourth exit never happens. With a nil `post` the guard logs and does not panic.
- [ ] **`GoalScope`'s fail-open behaviour is unchanged.** Evidence: every existing spec in `pkg/` that asserts `ok=false` for an unreadable vault still passes unmodified, and `NewGoalScope` with no options behaves exactly as before (a nil `onDenied` is legal and silent).
- [ ] **Only a denial counts.** Evidence: a spec feeds `os.ErrNotExist` and an arbitrary wrapped error through the callback path; neither increments the counter, and no exit follows any number of them.
- [ ] **The card names the unreadable path.** Evidence: the posted payload contains the vault path the read failed on (the `-vault-dir` value), and the card is pushed with a dedup key that is stable for the path so a repeated storm produces one open card rather than one per denial.
- [ ] `make precommit` exits 0.
- [ ] **The induced run proves the whole loop end to end** — evidence, on a scratch instance and not on production:
      `mkdir -p /tmp/ac-denied && chmod 000 /tmp/ac-denied`
      `attention-controller -listen=localhost:18099 -datadir=/tmp/ac-sc5 -vault-dir=/tmp/ac-denied -v=2 > /tmp/ac-sc5.log 2>&1`
      then `grep -c 'vault read denied: exiting' /tmp/ac-sc5.log` is **≥ 1**, and after the loop guard trips `curl -s http://localhost:18099/api/1.0/attention` lists a card whose payload names `/tmp/ac-denied`. ⚠️ The scratch instance must use its own `-listen` and `-datadir`; pointing it at the production store would put the induced card on the operator's board.

## Verification

```
make precommit
mkdir -p /tmp/ac-denied && chmod 000 /tmp/ac-denied
./attention-controller -listen=localhost:18099 -datadir=/tmp/ac-sc5 -vault-dir=/tmp/ac-denied -v=2 > /tmp/ac-sc5.log 2>&1 &
sleep 5
grep -c 'vault read denied: exiting' /tmp/ac-sc5.log     # expect >= 1
curl -s http://localhost:18099/api/1.0/attention | grep -c '/tmp/ac-denied'   # expect >= 1
```

Cleanup: kill the scratch pid, `chmod 755 /tmp/ac-denied`, remove `/tmp/ac-denied` and `/tmp/ac-sc5`.

## Out of Scope

- The production grant, the cask postflight, and the launchd plist — operator steps, recorded in the runbook.
- Making the topic rung's absence loud when the vault IS readable (a goal that genuinely declares no topic). That is correct behaviour today.
