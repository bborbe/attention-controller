---
status: completed
created: "2026-12-16T00:10:00Z"
queued: "2026-12-16T00:11:46Z"
completed: "2026-12-16T00:23:00Z"
---

# Wake answered read: one history walk per pass over the union of parked producers

<summary>
- The wake job reads the answered view at most once per wake pass, not once per distinct parked-producer set.
- A pass whose managers park different producer sets still sees exactly the answers for its own set: an answer for another manager's producer never suppresses its park.
- A manager's own 8-char session alias still resolves its answer, exactly as the per-set read did.
- The re-post suppression behaviour is unchanged: a park whose question was answered after the park began is still suppressed, including a fresh answer that arrives between passes.
- A pass with no parked manager performs no answered read at all, so an idle arm never depends on the store.
- A regression test drives a pass with two managers parking different producer sets and asserts a single answered-history read, each manager receiving only its own producers' answers.
- The change carries an `## Unreleased` CHANGELOG bullet and `make precommit` passes.
</summary>

<objective>
Cut the wake job's answered-history read cost by doing ONE `HistoryJSON` walk per wake pass over the union of every manager's parked producers and filtering the decoded view per manager's producer set, instead of one full-index walk per distinct producer set per pass.
</objective>

<context>
Read `docs/dod.md` for project conventions, then these in order:
- `pkg/manager-wake-transcript-arm.go` — `prepareTranscriptArm`, `trackedSessions`, `statesFor`, `wakeTranscript`, `managerStoreViews`, `managerProducerSetKey`, `managerOpenView`.
- `pkg/manager-answer-view.go` — `managerAnswerView`, `managerParkAnswerRow`, `keepNewest`.
- `pkg/manager-gate-repost.go` — `ManagerAnswerView`, `managerAnswerSuppresses` (looks up BOTH the 8-char session alias and the full producer id), `managerRepostPlan` (a nil `Answered` view suppresses the re-post — nil is never an empty view).
- `pkg/manager-wake-job.go` — the `wakePass` struct fields (`transcriptOpen`, `transcriptStates`, `transcriptAnsweredByKey`), `wake()` → `prepareTranscriptArm()` → `wakeTranscript(manager)`, and the `passStats` timings (`gateReadsS`, `storeViewsS`).
- `pkg/manager-wake-job_test.go` and the other `pkg/manager-wake-*_test.go` files — existing doubles and how a pass is constructed in tests.
- `docs/manager-gate-semantics.md` § "The park card" — the park re-post suppression contract (the answered read is not yet documented in `docs/manager-wake.md`).
- `docs/manager-wake.md` § "The output-equivalence probe" — how the transcript arm's pass-level reads are described and where the new subsection sits.
- `CHANGELOG.md` — the top of the file (at HEAD the newest heading is `## v0.163.1`; add a `## Unreleased` section above it if absent).
- Coding guides (in-container paths): `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`, `/home/node/.claude/plugins/marketplaces/coding/docs/go-test-types-guide.md`, `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`.

Why: `managerStoreViews` calls `HistoryJSON(ctx, 0, 0, HistoryFilter{Producers: fullIDs})` once per distinct producer set per pass. Each call is a full reverse walk of the ~9k-row history index (`walkHistoryPage`), measured at ~0.4–2.7 s per walk on 2026-12-16 (v0.163.0): a park-bearing pass with two managers parking different producer sets logs two `history page built` lines (two walks), and `storeviews_s` reached 2.7 s in one pass. The union read turns N walks per pass into 1.
</context>

<requirements>
1. In `pkg/manager-wake-transcript-arm.go`, add a pass-level union read to `prepareTranscriptArm`. After `p.transcriptStates = bySession` is set, iterate `p.managers` skipping any manager in `p.job.parks` (the same skip `trackedSessions` uses), call `p.statesFor(manager)`, and when `managerParkedSessions(states)` is non-empty add `managerParkedProducers(states, managerParkedSessions(states))` ids to a set. Sort the union ids into `[]ProducerID`.
   - When the union is empty, perform NO store read (the existing "idle arm must not depend on the store" contract holds).
   - Otherwise call `p.job.store.HistoryJSON(p.ctx, 0, 0, HistoryFilter{Producers: unionIDs})` ONCE, decode once with `managerAnswerView(p.ctx, body)`, and store the result on the pass as a new `wakePass` field (e.g. `transcriptAnsweredUnion *ManagerAnswerView`). Fail-open as today: on a read or decode error log the existing `action=answered_read_error` / `action=answered_decode_error` warning and leave the union view nil — nil is never an empty view, and a nil view suppresses the re-post (it never fires one), so an unreachable store cannot cause a re-post burst.
   - Add the new `wakePass` field to `pkg/manager-wake-job.go`'s `wakePass` struct, documented beside `transcriptAnsweredByKey`.
   - Time the union `HistoryJSON` + decode into the existing `p.stats.storeViewsS` (the same `storeviews_s` metric that exposed the cost), so the pass log keeps measuring the answered read after it moves out of `managerStoreViews`.
2. Change `managerStoreViews` so it no longer calls `HistoryJSON`. It still computes `fullIDs := managerParkedProducers(states, managerParkedSessions(states))` and returns `open, nil` when there are none. Otherwise it derives the manager's view from the pass's union view filtered to `fullIDs`, via a new method on `ManagerAnswerView` (e.g. `managerAnswerViewFor(fullIDs []ProducerID) *ManagerAnswerView` in `pkg/manager-answer-view.go`): keep an entry when its map key equals a fullID OR is a prefix of a fullID (the 8-char session alias from a `park:` dedup key), and return `nil` when the receiver is nil.
   - Keep the per-producer-set memo (`transcriptAnsweredByKey`, keyed by `managerProducerSetKey(fullIDs)`) so two managers with the same sorted producer set share one filtered view and different sets never share an answer. Keep the `#555` warning comment, updated to state the union read is safe ONLY because it is filtered per manager's own producer set before use.
3. Add a subsection to `docs/manager-wake.md` (beside the transcript-arm discussion or under `## The output-equivalence probe`) stating: the answered read is one `HistoryJSON` walk per pass over the union of all parked producers, filtered per manager's producer set before the tracker observes it.
4. Tests (Ginkgo/Gomega; follow `go-test-types-guide.md` — real in-memory store or the existing counterfeiter store mock, never a mocked `libkv.DB`):
   - Add a test that drives a wake pass with two managers parking DIFFERENT producer sets and asserts the store's `HistoryJSON` is called exactly once for the pass (`mocks.AttentionStore`'s `HistoryJSONCallCount()` / `HistoryJSONArgsForCall`), that `HistoryJSONArgsForCall(0)`'s `HistoryFilter.Producers` equals the sorted union of both managers' parked producers, and that each manager's `ManagerAnswerView` contains its own producers' answers and does NOT contain the other manager's producer (capture `ManagerGateObserveInput.Answered` in a recording tracker double beside `stubGateTracker`).
   - In the two-manager test also assert that an answer keyed by the 8-char `park:<sid8>` alias (not only the full producer id) is retained in the owning manager's view and suppresses its re-post via `managerRepostPlan`.
   - Add a test asserting that when no manager has a parked session, `HistoryJSONCallCount()` stays 0 for the pass.
   - Add a case where `HistoryJSON` returns an error: the pass still succeeds, each manager's answered view is nil, and no re-post fires.
   - Keep the existing per-producer-set tests passing; adapt any test that asserted one `HistoryJSON` call per producer set to the single union call.
5. Add one `## Unreleased` bullet to `CHANGELOG.md` with a `perf:` prefix describing the wake job reading the answered view once per pass over the union of parked producers. If `## Unreleased` exists at your head, append to it; never create a second `## Unreleased`.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` must be green.
- Do not change store semantics, `HistoryFilter`, `managerAnswerView`'s row decode, or `managerAnswerSuppresses`.
- Do not cache the answered view across passes; the union read is per pass, so a fresh answer is seen on the next pass.
- A pass-wide cache keyed on the first manager's set was the #555 regression — never reintroduce it; each manager must only ever receive a view filtered to its own producer set.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` -- must pass.
</verification>
