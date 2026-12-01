---
status: approved
created: "2026-11-29T00:30:00Z"
queued: "2026-11-28T23:57:48Z"
---

# Record the delivery target session on the attempt trail

<summary>
- A delivery attempt currently records which arm tried and when, but not which session it tried to reach.
- That makes a wrong-pane delivery indistinguishable from a correct one: both read as delivered, with only a carrier named.
- A delivery attempt gains a note of which session it tried to reach, written by the arm that made the attempt.
- The query that reports an answer's fate returns the session that was actually targeted, not one guessed from the current item.
- The stored value survives a later change to the item's liveness reference, so it answers "who was this answer sent to" historically.
- The wake path is untouched: only an arm that records a delivery attempt writes a target.
- No new outcome, no new status, no change to the attempt-count record.
</summary>

<objective>
Record the session each delivery attempt resolved and typed into, so a wrong-pane answer becomes a store query instead of a daemon-log dig. The record must be stored at write time, because a value re-derived at read time can never disagree with the item and would therefore hide exactly the defect it exists to expose.
</objective>

<context>
Read CLAUDE.md for project conventions (schema discipline: implement the schema, do not redefine it).
Read `pkg/delivery-attempt.go` — `DeliveryAttempt`, `DeliverySettlement`, `DeliveryReport`, and the comment that fixes the attempt record at four fields.
Read `pkg/attention-store-attempt.go` — `RecordAttempt` and `deriveDeliveryReport`, which builds the reader-visible report.
Read `pkg/attention-store.go` — the `AttentionStore` interface (~line 351).
Read `pkg/attention-watcher-job.go` — `deliver` and its attempt-recording call, which already resolves the target with `itemSessionID(ctx, item)`.
Read `docs/attention-item-timeline.md` § Delivery attempts — the in-repo copy of the schema section requirement 7 amends.
Read `docs/manager-wake.md` § The kept-set rule for the producer / session distinction.
</context>

<requirements>
1. In `pkg/delivery-attempt.go`, add `TargetSession string \`json:"target_session,omitempty"\`` to `DeliveryAttempt` and `DeliveryReport`. Update the doc comment that fixes the record at four fields so it names five and says what the fifth carries (the session the arm resolved and typed into).
2. Extend the attempt write so the caller supplies the target: `RecordAttempt(ctx, itemID, carrier, outcome, targetSession)`. Update the `AttentionStore` interface (`pkg/attention-store.go`), every implementation (`pkg/attention-store-attempt.go`, `pkg/attention-store-notifying.go`), and regenerate the fake with `make generate` (part of `precommit` — do not hand-edit `mocks/attention-store.go`).
2a. Update every existing `RecordAttempt` call site so the tree compiles — the production arms below plus the test call sites and the `storeClient` / `recordingClient` fakes. The new parameter is required, not variadic; do not preserve the old four-argument shape with `...string`.
3. Pass the resolved target at every `RecordAttempt` call site, not just the watcher's:
   - `pkg/attention-watcher-job.go` (`recordAttemptAs`, ~line 910): resolve the target with `itemSessionID(ctx, item)` and pass it; the helper does not currently receive a session, though its parent `deliver` does.
   - `pkg/menu-answer.go` (`recordAttempt`, ~line 970), `pkg/headless-answer.go` (~lines 286 and 341), `pkg/compact-trio.go` (`record`, ~line 454), `pkg/routine-gate-settle-job.go` (`recordAttempt`, ~line 305): each parent (`settle`, `step`, `deliver`) resolves the session it types into — thread it into the helper. `pkg/headless-answer.go` `retry` (line 341) resolves none today: use `deliverySessionID(ctx, item)`.
   - `pkg/handler/attention-attempt.go` (record handler, ~line 104): pass the target read from the request's new `target_session` field.
   - `pkg/attention-store-notifying.go` (~line 209): forward the new parameter unchanged.
   - `cmd/permission-answer-hook/main.go` (`httpStoreClient.RecordAttempt`, ~line 206; call site ~line 917): send `target_session` in the POST body.
   `pkg/manager-wake-job.go` records no attempt (it has no `RecordAttempt` call) — leave the wake path untouched.
4. Extend the remote write path too: add `TargetSession string \`json:"target_session"\`` to the record handler's request struct (`pkg/handler/attention-attempt.go`, ~line 74) and to `httpStoreClient.RecordAttempt`'s POST body (`cmd/permission-answer-hook/main.go`, ~line 212).
5. In `deriveDeliveryReport`, copy the record's **own** `TargetSession` into the report, following the same effective rule as `Carrier` — `attempt.Settled.TargetSession` when the attempt is settled, else `attempt.TargetSession`. Add a `DeliveryAttempt.EffectiveTargetSession()` accessor beside `EffectiveCarrier` and use it here. Do not recompute it from `item.LivenessRef`; a derived value is the defect this field removes.
6. Add `TargetSession string` with the JSON tag `json:"target_session,omitempty"` to `DeliverySettlement`, and carry it forward like `Carrier` in both branches of `carrySettlement` (the carried-forward branch and the fresh-settlement branch), so a settled report names the target of the arm that actually delivered rather than the later arm's write.
7. Amend `docs/attention-item-timeline.md` § Delivery attempts (the in-repo copy of `[[Attention Item Schema]]`) to state the attempt record gains `target_session`; `never_attempted` still derives from the record's absence. The vault page is outside the container mount — do not attempt to edit it.
8. Tests, in Ginkgo/Gomega: (a) record an attempt with target `B`, mutate the item's `liveness_ref` to `C`, read the report — `target_session` is still `B`; (b) `RecordAttempt` writes the target it was given, read back through the store (not the in-memory return) so the bbolt round-trip is exercised; (c) extend `pkg/handler/attention-attempt_test.go`'s existing POST→GET round-trip (~line 131) to POST a `target_session` and assert the GET response returns it; (d) extend `cmd/permission-answer-hook/client_test.go`'s existing `records an attempt via POST with carrier and outcome` test (it asserts the exact body map and will otherwise fail) to pass a target and assert the POST body carries `target_session` — the client half of the HTTP boundary, which the handler test in (c) cannot prove; (e) a settled delivery followed by a redundant later carrier leaves `report.target_session` equal to the delivering arm's target, not the later write's; (f) the existing outcome/status behaviour is unchanged.
9. Before finishing, re-run `<verification>` and confirm it passes; walk each requirement above against the change.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- No new `DeliveryOutcome` and no new `DeliveryStatus`; the existing four outcomes and six statuses keep their meaning.
- The attempt record stays a sibling record keyed by `item_id`.
- The manager-wake job's wake target is unchanged; only the recorded field is added.
- Existing tests must still pass.
</constraints>

<verification>
ROOTDIR=/workspace make precommit
</verification>
