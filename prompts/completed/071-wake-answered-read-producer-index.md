---
status: completed
created: "2026-12-16T13:45:00Z"
completed: "2026-12-16T14:06:00Z"
queued: "2026-12-16T13:52:05Z"
---

# Wake answered read: producer-keyed answered index instead of a full-history scan

<summary>
- The wake job's answered-history read visits only the parked producers' answered rows, not every row of the history index.
- A new derived index keyed by producer and time holds every answered item, so a producer-filtered answered read walks that producer's entries newest-first.
- The index is maintained on every answered write, rebuilt from the items bucket on first use, and cleaned up wherever the existing answered-ask record is removed.
- The wake job's answered view carries the same answered rows in the same JSON row shape it gets today (apart from an expired OPEN held card, which the old history walk skipped and the new index keeps), and the per-manager view fold is unchanged, so re-post suppression is unchanged (rows are grouped per producer rather than globally newest-first).
- A test proves the producer-indexed read returns the same rows as the old full-history filtered read, and a test asserts the wake job calls the new read once per pass.
- The change carries an `## Unreleased` CHANGELOG bullet and `make precommit` passes.
</summary>

<objective>
The wake job's answered read visits only the parked producers' answered entries through a producer-keyed derived index instead of scanning the full history index, while returning the same rows and per-manager view to re-post suppression.
</objective>

<context>
Read `docs/dod.md` for project conventions, then these in order:
- `pkg/attention-store-index.go` — the derived-index layout: `timeOrderedIndexKey`, `historyIndexKeyLayout`, `historyIndexSeparator`, `reconcileIndexes`, `reconcileIndex`, `markIndexesBuilt`, `indexKeyFunc`, `removeIndexEntry`.
- `pkg/attention-store-answered-twins.go` — the existing answered-ask index (`attentionAnsweredIndexBucketName`, `askIdentity`, `answeredIndexWorthy`, `reconcileAnsweredIndex`, `ensureAnsweredIndex`), the pattern to copy for a new derived index.
- `pkg/attention-store-impl.go` — the `attentionStore` struct and its index fields, `ensureHistoryIndex`, `walkHistoryPage` callers, `NewAttentionStore` (1981 lines, against revive's 2000-line `file-length-limit` — add only the struct field + constructor init here). The `AttentionStore` interface lives in `pkg/attention-store.go`, next to `HistoryJSON`.
- `pkg/attention-store-history-page.go` — `HistoryJSON`, `buildHistoryPage`, `collectHistoryPageJSON`, `walkHistoryPage`.
- `pkg/attention-store-notifying.go` — the `notifyingAttentionStore` wrapper that mirrors every `AttentionStore` method.
- `pkg/manager-wake-transcript-arm.go` — `prepareAnsweredUnion` (the caller to switch).
- `pkg/manager-answer-view.go` — `managerParkAnswerRow` (the fields the view reads: `dedup_key`, `producer_id`, `item_id`, `created_at`, `answered_at`, `answer`).
- The three places the existing `answeredIndex` entry is removed: `pkg/attention-store-index.go` `removeIndexEntry` (`if item.AnsweredAt != nil { removeIndexKey(..., a.answeredIndex, askIdentity(*item), "answered") }`, ~line 415), `pkg/attention-store-evidence.go` `applyEvidenceVerdict` (`removeIndexKey(..., a.answeredIndex, askIdentity(*item), "answered")`, ~line 210), and `pkg/attention-store-reopen.go` `clearOwnAnsweredRecord` — the new index must be removed at all three.
- `mocks/attention-store.go` — regenerate with `make generate` after changing the interface.
- `docs/manager-wake.md` § "The answered-history read" — update the sentence describing the read.
- `CHANGELOG.md` — the top of the file (at HEAD `## Unreleased` already exists above `## v0.163.5`; append the new bullet under it, never create a second `## Unreleased`).
- Coding guides (in-container paths): `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`, `/home/node/.claude/plugins/marketplaces/coding/docs/go-test-types-guide.md`, `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`.

Why: the after3 profile (2026-12-16 13:23 UTC, v0.163.5) puts `prepareAnsweredUnion` at 1.34 s of 8.71 s samples (15.38 %), of which `HistoryJSON` is 1.13 s and `walkHistoryPage` → `historyMatcher.decode` → `mayMatch` → `bytes.Contains` over every history row's value is 0.94 s. The scan visits ~10k rows to match one or two producers; a producer-keyed index turns that into a walk over one producer's entries.
</context>

<requirements>
1. In a new file `pkg/attention-store-answered-by-producer.go`, add a derived index:
   - bucket `attentionAnsweredByProducerIndexBucketName = libkv.NewBucketName("attention-answered-by-producer")`, marker key `"!"` (same spelling/reasoning as the sibling markers).
   - key: `item.ProducerID.String() + "\x00" + timeOrderedIndexKey("", item)` — producer id, a NUL, then the existing fixed-width `created_at|item_id` key. Document why the NUL join is safe here (producer ids are session ids, no NUL; the time prefix is fixed width and the item id makes it total) and why the marker cannot collide (every real key starts with a producer id, and `!` sorts below a digit).
   - worthy: `item.AnsweredAt != nil` (same predicate as `answeredIndexWorthy` — reuse it rather than declaring a second spelling).
   - a `reconcileAnsweredByProducerIndex(ctx, tx, item)` called from `reconcileIndexes` next to `reconcileAnsweredIndex`: when worthy, `Add` the item under its key; when not worthy, `Remove` the key derived from the item (an item whose `AnsweredAt` is cleared leaves the index). Reuse the existing `indexKeyFunc` adapter so `rebuildIndex` stays one function.
   - `ensureAnsweredByProducerIndex(ctx)` / `ensureAnsweredByProducerIndexTx` mirroring `ensureAnsweredIndex`: build the bucket from the items bucket when the marker is missing, write the marker. Call it at the top of the new read (requirement 2) the same way `HistoryJSON` calls `ensureHistoryIndex`.
   - Remove the entry wherever the existing answered-ask record is removed — ALL THREE sites: `pkg/attention-store-index.go` `removeIndexEntry` (the `if item.AnsweredAt != nil` block, ~line 415, reached from `pruneExpired` → `removeItem` when an item is answered between the read snapshot and the `stillRemovable` re-check (and directly callable via `removeItem` in an internal test)), `pkg/attention-store-evidence.go` `applyEvidenceVerdict` (the `removeIndexKey(ctx, tx, a.answeredIndex, ...)` call, ~line 210), and `pkg/attention-store-reopen.go` `clearOwnAnsweredRecord`. The `removeIndexEntry` site is the one no later `putItem` reconcile can repair: the item is gone, so a missing removal strands a key `AnsweredByProducersJSON` keeps returning until a rebuild, which never runs while the marker is set.
   - Add `{a.answeredByProducerIndex, answeredByProducerIndexMarkerKey, "answered-by-producer"}` to the `markIndexesBuilt` loop in `pkg/attention-store-index.go` (~line 228), so a fresh store's first push marks the index built like its four siblings.
2. Add a store read `AnsweredByProducersJSON(ctx context.Context, producers []ProducerID) ([]byte, error)`:
   - declared on the `AttentionStore` interface (`pkg/attention-store.go`, next to `HistoryJSON`), implemented on `attentionStore` in `pkg/attention-store-answered-by-producer.go` (`pkg/attention-store-impl.go` is at 1981 lines against revive's 2000-line `file-length-limit`, so only the struct field and `NewAttentionStore` init go there), and mirrored on `notifyingAttentionStore` (`pkg/attention-store-notifying.go`) exactly like `HistoryJSON`; regenerate `mocks/attention-store.go` with `make generate`.
   - it returns the same JSON array shape `HistoryJSON` returns: `[` + each matching `Item` encoded with `json.Marshal` + `]`, no trailing newline; newest-first within each producer (reverse cursor over that producer's key prefix, each producer's rows appended in turn — sort the producer ids first so the order is deterministic).
   - it walks ONLY the `attention-answered-by-producer` entries for the requested producer ids, never the whole history index. ⚠️ libkv's reverse `Seek(k)` positions at the greatest key <= k (`kv_iterator-test-suite.go`), so `IteratorReverse().Seek(producer + "\x00")` lands BELOW the producer's range and returns zero rows — seek to an upper bound above the prefix (`producer + "\x00\xff"` or `producer + "\x01"`) and iterate backwards while the key still has prefix `producer + "\x00"`, or forward-`Seek` the prefix and reverse the collected rows.
   - it walks inside a read-only `db.View` (no writer lock, like `HistoryJSON`) and checks `ctx.Done()` per row like `walkHistoryPage` (`pkg/attention-store-history-page.go:288-292`), so a large producer's walk stays cancellable.
   - empty `producers` → `[]`; a failed ensure/read returns the wrapped error.
3. Switch `prepareAnsweredUnion` in `pkg/manager-wake-transcript-arm.go` to call `p.job.store.AnsweredByProducersJSON(p.ctx, unionIDs)` instead of `p.job.store.HistoryJSON(p.ctx, 0, 0, HistoryFilter{Producers: unionIDs})`. Update the `reconcileIndexes` and `markIndexesBuilt` doc comments ("ALL FIVE derived indexes" / "every derived index") to include the new sixth index. Keep the `storeViewsS` timing, the fail-open nil view, and the per-manager `managerAnswerViewFor` filtering unchanged. Update the stale `HistoryJSON` comments in `pkg/manager-wake-transcript-arm.go` (~lines 67-70, 97-102, 292-294) and `pkg/manager-wake-job.go` (~line 576) to name `AnsweredByProducersJSON` / the producer-keyed answered index.
4. Update `docs/manager-wake.md` § "The answered-history read" to say the read walks a producer-keyed answered index rather than the full history index.
5. Tests (Ginkgo/Gomega; real in-memory libkv DB per `go-test-types-guide.md`):
   - In `pkg/attention-store-answered-by-producer_internal_test.go`: push two producers' items, answer some, leave some unanswered, and assert `AnsweredByProducersJSON` for one producer returns exactly the answered rows of that producer and none of the other's; assert it equals the old path's output — `HistoryJSON(ctx, 0, 0, HistoryFilter{Producers: []ProducerID{p}})` filtered to answered rows — for the same store state; assert an item whose answer is cleared (reopen path) leaves the read; assert an answered item removed through a direct `a.removeItem(ctx, tx, key)` call leaves the read (the `_internal_test.go` package can call it directly; a held card is not pruned by `Read`, since `classifyForRead` keeps it), pinning the `removeIndexEntry` removal; assert the ensure rebuilds: push/answer items, delete the `attention-answered-by-producer` marker key, call `AnsweredByProducersJSON`, and assert the same rows come back.
   - Update `pkg/manager-wake-answered-union_test.go`: replace the `HistoryJSONReturns` stubbing with the new method where the wake job now calls it, and assert the wake job calls `AnsweredByProducersJSON` exactly once per pass with the sorted union producers; keep the no-park → zero calls, the error → nil view, and the shared-prefix alias tests.
   - Keep the existing `HistoryJSON` cache/history-page tests passing.
6. Add one `## Unreleased` bullet to `CHANGELOG.md` with a `perf:` prefix describing the producer-keyed answered read. Never create a second `## Unreleased`.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` must be green.
- Do not change the item schema, `HistoryJSON`'s own behaviour, `HistoryFilter`, `managerAnswerView`'s row decode, or `managerAnswerSuppresses`.
- The new index is derived data, rebuildable from the items bucket — no migration that rewrites items.
- The read must stay per pass (no cross-pass cache); a failed read still leaves a nil answered view that suppresses the re-post.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` -- must pass.
</verification>
