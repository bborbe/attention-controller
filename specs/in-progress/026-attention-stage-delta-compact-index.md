---
status: approved
approved: "2026-12-05T13:04:53Z"
branch: dark-factory/attention-stage-delta-compact-index
---

## Summary

- The stage-delta histogram keeps reporting the same four legs, with the same bucket edges and the same numbers, but the `/metrics` scrape no longer decodes every history row to produce them.
- Each leg is recorded once, at the transition that completes it, as a small durable record in a new delta index beside the item it describes.
- The record lives and dies with its item: pruning an expired card removes its records in the same transaction.
- A store that predates the records is filled once, resumably, so the first reading after the upgrade is complete rather than empty.
- Nothing about how a card is written, rendered or answered changes.

## Problem

The stage-delta collector recomputes its histogram on every scrape by walking the history index and JSON-decoding every row: 1.12 s of the 1.30 s recompute over ~40,000 rows, measured in a CPU profile. The `/metrics` endpoint therefore still stalls 3.4–4.0 s once every 300 s on the deployed build, which is above the 2 s bar the parent task set. The decode is not needed to produce the histogram — it is an artifact of deriving the deltas at read time.

The same writes are on the answer path: a card's transition is written when the operator answers, so the added write must stay well under the answer path's budget, not merely "small".

## Goal

On a store carrying ~40,000 history rows, a full 20-sample `/metrics` scrape window (`scripts/metrics-scrape-window.sh`) completes with a maximum sample under 2 s, while the four `attention_stage_delta_seconds` series report exactly what they reported before.

## Non-goals

- Any change to the attention API, the card schema, or the four-stage vocabulary.
- The history page's own unbounded read (`buildHistoryPage` / `HistoryJSON`).
- Changing `stageDeltaRefreshInterval` (stays 300 s).
- A write-time Prometheus histogram (the design keeps the scrape-time collector and changes only its source).

## Acceptance Criteria

- [ ] **AC1 — The scrape path decodes no history row.** A full collector scrape performs **zero** history-index row decodes on the second and every later scrape, and the source interface the collector holds exposes no history or attempt read at all. The only items decoded are the OPEN population, read once per scrape to reproduce the history read's expired-OPEN narrowing — a bounded set (the board's open cards), not the ~40,000-row history index. *Evidence: the decode counter shows no history-index decode; the source type compiles without `HistoryEach` / `DeliveryAttemptsEach`; the expired-OPEN spec shows the narrowing still applies.*
- [ ] **AC2 — The histogram is unchanged.** Running the pre-fix and post-fix builds against the same copy of a store produces an identical histogram: same label set, every bucket `_count` equal, same shares. *Evidence: the two captured `attention_stage_delta_seconds` families and a computed diff showing zero differences.*
- [ ] **AC3 — Each completed leg is recorded exactly once, and reconciled when a timestamp moves.** An item carrying all five stage timestamps produces exactly one record per completed pair; a duplicate-suppressed push rewrites the creation-dependent record; a reopen removes the answered legs; a redundant delivery carrier adds nothing. *Evidence: tests that drive the transitions and count the records, move `created_at` and assert the record follows, and reopen and assert the answered legs are gone.*
- [ ] **AC4 — Records are pruned with their item.** Pruning an expired item removes its records in the same transaction, so the record population and the history population cannot drift. *Evidence: a test that prunes an item and asserts its records are gone while its neighbours' remain.*
- [ ] **AC5 — A pre-existing store is filled once, atomically.** A store without records is filled on first use with exactly one record per completed pair; **subsequent reads perform zero history-index and zero attempt-bucket walks** — a record deleted after the marker is set is not restored. The fill is one transaction, so an interrupted fill rolls back whole (no records, no marker) and the next read redoes it. *Evidence: the deleted-record spec proves the fill does not re-run; the marker and the records are absent together after a rollback.*
- [ ] **AC6 — The write-path cost is bounded.** The added write is a single small put in a transaction the store already commits; its cost is measured against a `< 50 µs/put` bound. *Evidence: the benchmark's quoted `ns/op` converted to µs, against the bound.*

## Verification

```bash
make precommit
go test ./pkg/ ./pkg/boardmetrics/ -ginkgo.focus '(?i)stage.?delta'
go test -run='^$' -bench=BenchmarkStageDeltaRecordPut -benchtime=2000x ./pkg/
```

The behavioural acceptance (max sample under 2 s) is closed by the parent task's deployed-build run of `scripts/metrics-scrape-window.sh`; this spec's ACs close the mechanism that makes it reachable. The parity evidence for AC2 is the two captured families produced by the same-store run described in AC2.

## Desired Behavior

1. The collector's only source of stage-delta data is the record set; it no longer walks the history index or the attempt bucket at scrape time.
2. A record is written in the same transaction that completes the leg, keyed so the item's records can be deleted from the item id alone.
3. A leg is reconciled on every write: a timestamp that moves rewrites its record, a timestamp that is cleared removes it (a reopen drops the answered legs; a duplicate-suppressed push rewrites the creation-dependent legs), and a redundant delivery carrier adds nothing.
4. Deleting an item deletes its records in the same transaction, so the two populations stay identical.
5. A store that has no records is filled once from the existing items and attempts, in one transaction that also writes the durable marker; an interrupted fill rolls back whole, so the marker and the records are absent together and the next read redoes it. The history index is built first if it is absent or unbuilt, exactly as the history read does.
6. The exposed metric family, its label set, its bucket edges, its `+Inf` handling and its recompute counter are unchanged.

## Constraints

- The four pairs and their order are fixed by `docs/attention-item-timeline.md` § The delta vocabulary; a fifth pair cannot be added by this change.
- The bucket edges and the `+Inf` rule are unchanged; the metric family, label set and recompute counter are unchanged.
- Every item mutation continues to go through the store's single write and remove primitives; no new call site may write the items bucket directly.
- The record lifecycle is a second instance of the existing per-item pattern in `removeItem` / `removeAttemptEntry`: a record is dropped in the same transaction as its item, and the write side never creates an orphan. Extend that pattern; do not invent a second one.
- New persistent state gets a doc home: a short `docs/stage-delta-records.md` (record shape, key, marker semantics, prune coupling), referenced from this spec. It ships as a **follow-up PR** — moved out of #420 to keep that diff under the reviewer's 1200-line limit — so the tree carries it once that PR merges.
- Tests use a real in-memory libkv DB, never a mock of the DB.
- `pkg.AttentionStore` must continue to satisfy the collector's source interface.

## Assumptions

- The record set is fully derivable from the items and attempts buckets — no information exists only in a record.
- Exactly one process owns the store's write path; the fill's single-writer guarantee rests on bbolt's one-writer rule, not on a distributed lock.
- The four-pair vocabulary is complete; no card carries a stage the four pairs do not cover.

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| A store predates the records | One-time fill from the history index and attempts, marker written last | A failed fill leaves the marker unset; the next read resumes |
| Fill interrupted mid-way | The transaction rolls back: no records, no marker | Next read redoes the whole fill |
| The history index is absent or unbuilt | It is built once before the walk, as the history read does | Automatic |
| Two readers start the fill together | bbolt admits one writer; the second re-checks the marker inside the transaction and does nothing | None needed |
| A record put fails inside the item transaction | The transition fails with it — no half-written item | Retry the transition; the record is written with it or not at all |
| Item pruned | Its records removed in the same transaction | None needed |
| A redundant carrier lands after delivery | No second answered→delivered record | None needed |
| The records bucket is lost | Marker is gone with it, so the next read re-fills | Automatic |

Detection note: an unset marker is indistinguishable from an empty store in the logs today; the only signal is the stall continuing. The fill logs its start and completion with the record count.

## Security / Abuse Cases

No HTTP surface, file format or user input changes. The records are derived data rebuilt from the items bucket.

## Suggested Decomposition

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Record type, bucket, key, write-on-transition, prune-on-remove, `docs/stage-delta-records.md` | 1, 2, 3, 4 | 3, 4 | — |
| 2 | One-time resumable fill on first read, with the fill-call counter | 5 | 5 | prompt 1 |
| 3 | Collector swaps to the record source; tests, decode counter and the write-cost benchmark | 1, 6 | 1, 2, 6 | prompts 1, 2 |

Rationale: prompt 1 establishes the records and their lifecycle; prompt 2 needs them to exist; prompt 3 is the read-side swap and the tests that prove AC1–AC2 and AC6.

## Do-Nothing Option

The `/metrics` endpoint keeps stalling 3.4–4.0 s every 300 s on a 40,000-row store. Every scrape pays a full JSON decode of the history index, so the cost grows with the store, not with the change rate. The parent task's SC3/SC5 stay open because the 2 s bar is never met.
