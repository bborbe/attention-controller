---
status: approved
created: "2026-12-11T15:10:00Z"
queued: "2026-12-11T14:17:42Z"
---

# Wake gate lines name the store item id; CLEARED lines keep the session prefix

<summary>
- A gate line typed into a manager's pane names an attention store item, so the manager's only follow-up — polling that id — resolves instead of 404ing.
- A tracked session that holds no open store item produces no `attention gate:` line at all (a `CLEARED` line is still typed).
- A dead session with no open store item is no longer announced; one that still holds an open card keeps its line.
- The line keeps the manager's-own-session drop and the `CLEARED` line unchanged.
- Every gate line that names an item also records that id in the wake emission log, so the emission names the card it was about.
- The gate-semantics and wake docs describe the new id space.
- A regression test drives the real transition path with two sessions — one holding an open item, one not — and fails if the guard is removed.
</summary>

<objective>
Make every `attention gate:` line the wake job types name an attention item id, so a manager that follows up with `GET /api/1.0/attention/<id>` gets a card instead of a 404. A session with no open store item has no id to name and is therefore not announced; the `attention cleared:` line keeps naming the session prefix.
</objective>

<context>
Read `CLAUDE.md` if present, then these in order:
- `docs/manager-gate-semantics.md` — the gate doctrine, the four `None` causes, and the rule that `unregistered` is announced.
- `docs/manager-wake.md` § "The line's fields" — the batched store-arm line format, and the paragraph that currently documents the transcript arm as `<sid8> (<label>): <detail>`.
- `pkg/manager-wake-job.go` — `wakePass.typeGateRecords`, `managerGateRecordLine`, `recordGateEmission`, `managerOpenSessionSet`, and `managerOpenItemBySession` (which you will add).
- `pkg/manager-gate.go` — `ManagerGateRecord`, `managerTransitions`, `managerGateStateRecord`.
- `pkg/manager-wake-job_test.go` — the existing doubles `wakeRecordingCarrier` and `recordingEmissionSink`.
- `pkg/manager-gate-record_internal_test.go` — the three cases that call `managerGateRecordLine` today.

Why the id must be an item id: `ManagerGateRecord.Session` is the gate's OWN session id (the worker's) by design — `wakePass.trackedFor` returns the manager plus its spawned workers. But the only follow-up a manager has is a poll of the id in the line, and the store resolves item ids only, so a session id there can only 404. Measured 2026-12-09: of 22 gate lines one manager received, 14 named ids the store never held.
</context>

<requirements>
1. In `pkg/manager-wake-job.go`, immediately above `managerOpenSessionSet`, add a small type and helper:
   - `type managerOpenItem struct { ID ItemID }`
   - `func managerOpenItemBySession(items Items) map[string]managerOpenItem`
   - Key by `sessionIDFromItem(item)` (the same helper `managerOpenSessionSet` uses). Skip an item whose session or `ItemID` is empty. When a session holds several open items, the LOWEST `string(item.ItemID)` wins, so the choice is stable across passes — a changing id would churn the `NEW GATE` content key and re-announce a gate whose content never changed. Document that rule in the helper's GoDoc, including why determinism matters.

2. In `typeGateRecords`, build `openItemBySession := managerOpenItemBySession(p.items)` once before the record loop. For each record, look up `item := openItemBySession[record.Session]` and pass it to both `managerGateRecordLine` and `recordGateEmission`.

3. Change `managerGateRecordLine` to `managerGateRecordLine(manager string, record ManagerGateRecord, item managerOpenItem) (string, bool)`. Keep the existing order of checks:
   - `record.Session == manager` → `("", false)` (a manager is never woken about its own gate — keep the existing comment).
   - `record.Kind == ManagerGateRecordCleared` → the existing `managerClearedLinePrefix + " " + sid8` line, unchanged.
   - every other kind: return `("", false)` when `item.ID == ""`.
   - otherwise render `managerWakeLinePrefix + " " + string(item.ID) + " (" + record.Label + "): " + record.Detail` — the FULL item id, never an 8-char prefix, because the manager polls it.
   - Extend the function's GoDoc with one sentence stating the new primary rule: a `NEW GATE`/`AGED` line is announced only when its session holds an open store item, because the line's id is what the manager polls and a session id can never resolve. A `CLEARED` line is exempt: it names no item and still carries the session prefix.

4. Change `recordGateEmission` to `recordGateEmission(state ManagerGateState, item managerOpenItem)` and set `ItemID: item.ID` on the `ManagerWakeEmission` it appends. Update the function's GoDoc: a transcript wake now names the item the gate line named, when it named one. Leave the `ItemIDs` and `ItemCreatedAt` FIELDS untouched (do not populate them), but correct the `ItemIDs` comment's now-false clause "which names no card" to say a transcript wake names at most one card, in `ItemID`.

5. Update `docs/manager-gate-semantics.md`:
   - The `unregistered` bullet under "The four None causes" must say it is announced **only when the session holds an open store item**, and dropped otherwise; the membership drop is unchanged.
   - Add a short subsection (3–6 sentences) stating that a gate line names an item id, why (the poll), and that a session holding no open item is not announced — its park card is the route that later gives it an item.
   - Keep `ManagerGateRows` untouched — the ten-row table must stay byte-identical, `TestDocTableMatchesCode` parses it.

6. Update `docs/manager-wake.md` § "The line's fields", the paragraph beginning "This covers the store arm's batched line only." It currently says the transcript arm carries no item id. Rewrite it to state the transcript arm names the session's open item id and types `<item_id> (<label>): <detail>`, and that a gate whose session holds no open item is not typed at all.

7. Update `pkg/manager-gate-record_internal_test.go` for the new signature:
   - `TestSelfRecordNeverTyped` — pass a zero `managerOpenItem`; the self-drop still wins.
   - `TestOtherSessionRecordTyped` — pass a non-empty `managerOpenItem{ID: "0123456789abcdef0123456789abcdef"}` and expect the full id in the line, not `a1b2c3d4`.
   - `TestClearedRecordTyped` — pass a zero `managerOpenItem` (a cleared session holds no open item) and keep expecting `managerClearedLinePrefix + " a1b2c3d4"`.
   - Add `TestItemlessRecordNeverTyped` — a `ManagerGateRecordHeld` for another session with a zero `managerOpenItem` yields `("", false)`.

8. Add the regression test in a new `pkg/manager-gate-typing_internal_test.go` (`package pkg`, so it can reach `managerTransitions` and `typeGateRecords`). `wakeRecordingCarrier` and `recordingEmissionSink` live in `package pkg_test` and are unreachable here — define two small local doubles in this file: a `PaneCarrier` whose `TypeIntoPane` appends the text to a slice and returns `DeliveryOK`, and a `ManagerWakeEmissionSink` whose `Append` appends to a slice.
   - Build `states := ManagerGateStates{{SessionID: "A", Label: "A", Decision: ManagerGateGated, Reason: "store:open-item", Detail: "5 minutes"}, {SessionID: "B", Label: "B", Decision: ManagerGateGated, Reason: "registry:waiting", Detail: "5 minutes"}}` and `records, _ := managerTransitions(map[string]string{}, states, map[string]struct{}{"A": {}, "B": {}})`. Both sessions must be in the stable set — `managerTransitions` emits nothing for an unstable session.
   - Construct the pass as the in-package tests do (see `pkg/park-retract-stale-snapshot_internal_test.go`): `p := &wakePass{ctx: context.Background(), job: &managerWakeJob{carrier: carrier, sink: sink}, items: Items{{ItemID: "0123456789abcdef0123456789abcdef", ProducerID: "A", LivenessRef: "session:A"}}}` — one item for `A`, none for `B` — then call `p.typeGateRecords("mgr", states, records)`. `p.job` must be non-nil or `typeGateRecords` panics on `p.job.carrier`.
   - Assert exactly one line is typed and it equals `attention gate: 0123456789abcdef0123456789abcdef (A): 5 minutes`; assert exactly one emission is recorded and its `ItemID` equals A's id.
   - Assert `B` produces no line and no emission.
   - Name the test `TestItemlessGateNeverTyped` and comment that the guard it pins is the empty-`ItemID` drop in `managerGateRecordLine` — deleting that guard types a second `attention gate:` line for `B` and turns the test red.
   - Add a Ginkgo `DescribeTable` for `managerOpenItemBySession`: a session with two open items keeps the lower id; an item with no session or an empty `ItemID` is skipped; an item whose `LivenessRef` is `owner:<manager>` resolves to the owner, not the worker — pin that shape too, so the join's behaviour is recorded rather than assumed.

9. Add one `## Unreleased` bullet to `CHANGELOG.md` describing the reader-visible change: an `attention gate:` line now carries the store item id, and a session holding no open item is no longer announced. If `## Unreleased` already exists at your head, append to it; create the heading only when absent, immediately above the newest released heading. Never create a second `## Unreleased`.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass; `make precommit` must be green.
- Do not hardcode a session id or an item id as the guard. The guard is membership in the session→item map; a fixture id must be droppable without being named in advance.
- Do not change `ManagerGateRecord`, `ManagerGateState`, `managerGateVerdict`, `ManagerGateRows`, or `managerTransitions` — this change is confined to the typing layer plus docs.
- Do not touch the store arm's batched line (`managerWakeSegment`) or the drain hook.
- This supersedes `specs/in-progress/023-manager-transcript-wake.md` AC3/AC7(b) and `prompts/in-progress/065-spec-023-wiring-doc-and-harness.md` (which state `unregistered` is announced unconditionally and a transcript wake carries a zero `ItemID`). Do not edit `specs/` or other prompts here — the spec-023 AC amendment is a separate change; say so in the CHANGELOG bullet.
- Repo-relative paths only; no absolute or home-relative paths — the one exception is the container mount `/workspace` in `<verification>`.
- `make e2e` is out of scope for this prompt: it needs Playwright, npm and a chromium download, none of which the container has. It belongs to the release gate.
- Before finishing, re-run the `<verification>` command and confirm it passes; walk each requirement above against the change.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` — must pass.
</verification>
