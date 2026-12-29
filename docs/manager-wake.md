# The manager wake rule

`ManagerWakeJob` replaces the per-manager `gate-owner-filter.py` poll. It computes each live
manager's own gate set in process — from the attention store, the spawn ledger and the session
registry this service already holds — and types only the entries that **enter** that set into the
manager's pane. This page is the contract: the ownership rule, the re-emit rule and the channel.

The wake channel is the pane. A wake is one plain line typed through the pane carrier, the same
path the delivery arm already uses — there is no feed, no stream and no second writer. The
carrier admits **one delivery at a time per session**: while another delivery is typing, a wake
types nothing and gets the verdict `busy`. The job
now carries a second, transcript-and-registry source for the gates the store cannot carry, and
the gated / `CLEARED` / `HELD` doctrine lives in
[`docs/manager-gate-semantics.md`](manager-gate-semantics.md).

## What a manager is

A manager is a **live** session the spawn ledger declares with `role: manager`. Liveness is the
store's own `IsSessionLive`, never a second liveness model. A manager started in a plain tab writes
no ledger row and so is not woken by this job — the population the old filter could only reach
through a fleet-wide feed.

For a session that is not being enumerated but is being judged as an *owner*, absence of a ledger
row counts as a manager (`/supervisor:open` starts managers without a row), while an explicit
`role: manager` row is the only positive assertion. A row with no role reads as a worker.

## The kept-set rule

For each live manager and each open item, the item's **session** is the item's `liveness_ref`
(`session:` / `owner:` / `heartbeat:`) or its `producer_id`. The item's **producer** is its
`producer_id` alone. The item's **spawner** is that session's `spawner_session_id` in the ledger.

**Drop the item first when its `producer_id` is the manager itself.** A card the manager raised is
not a gate it can act on: the answer routes back to the producer, and `closed` is terminal, so
typing it back replays a line the manager can neither answer (that would fabricate an operator
decision) nor dismiss (that would retire an unanswered operator card) until it expires. The test is
on `producer_id`, never on the resolved session: a card this manager merely **owns** — raised by
another producer — is still kept.

Keep the item when:

| Case | Why |
|---|---|
| the session is the manager itself, raised by another producer | its own gate is the one it exists to see |
| the session's spawner is the manager | its own worker's panes are the panes it exists to see |
| the spawner is not a manager | no manager owns the item (`worker-spawner`) |
| the spawner is a manager but not live | **dead-manager keep** — nobody can act on it, so every manager inherits it |
| there is no spawner and the session is not a live manager | unowned keep — an unknown destination is not a reason to drop |
| nothing resolved at all | unowned keep |

Otherwise drop the item when, and only when, its owner is a **live peer manager**:

- the spawner is a live manager other than this one (`peer-manager`);
- or the session has no spawner and is itself a live manager other than this one (`peer-manager-own`, hop 3b).

A liveness read that cannot answer is NOT a live peer, so it keeps. A peer drop requires a
*resolved* live peer.

The population is the store's `Read`, which already excludes expired items: the job adds no second
expiry check, so an expired card never reaches the wake computation.

## The re-emit rule

Each manager's set carries a **last emission** timestamp per entry, and the diff against the
previous set is what emits:

- an entry absent from the previous set **entered** it — emit;
- an entry still open whose last emission is older than `ManagerWakeReemitAfter` — emit once, and
  stamp the new emission so two consecutive passes past the window produce exactly one re-emit;
- anything else emits nothing. A re-poll over an unchanged store types nothing.

An entry that leaves the set is forgotten, so a re-entry is a fresh entry and emits again. On a
fresh process the previous set is empty, so the first pass re-types the current kept set once — a
burst bounded by the open set, once per restart.

## The batch window

An entering entry is **buffered**, not typed immediately. Each manager keeps a pending buffer per
producer session, stamped with the time its first item entered, and the buffer is typed as **one
batched wake line** once `ManagerWakeBatchWindow` (`ManagerWakeInterval / 2`, 5 s) has elapsed since
that first item. Every card the line carries is named in it, so a burst from one producer session
costs the manager one turn instead of one turn per card.

- A later arrival joins the open buffer: the window runs from the **first** item, never from the
  latest one.
- A card that leaves the kept set before the window closes (answered, expired, dropped as
  self-produced, or dropped to a live peer manager) is removed from the buffer — no wake is needed
  for it.
- A card that is still in the kept set is **never dropped**, only delayed: the buffered line names
  every id it carries.
- The per-entry last-emission dedupe still applies. A stale entry re-enters the buffer and is
  re-batched, and an entry that left and re-entered the set starts a fresh buffer.

Every pane write appends one emission record to `ManagerWakeEmissionLogPath`. A batched wake records
**one** emission carrying every item id it named (`item_ids`), so a wake still has a producer a
`raised_at → woken_at` measurement can read. A transcript wake names no card and carries neither
field.

**Both carriers emit.** The typed line above, and the turn-boundary store drain — the path that
delivers a card whose composer stayed busy past the budget. Until 2026-12-08 the drain recorded only
`WakeReserved`/`WakeDelivered` in the store and no emission, so the log held only the typed half:
measured over 17.4 h, **208 of 252 queued cards (83%) never appeared in it at all**. A
`raised_at → woken_at` measurement read that log and so measured a selected population — the cards
whose composer happened to be free — while the deferred majority, delivered on the manager's own turn
cadence, counted as absent. `NewEmittingAttentionStore` decorates the store and appends the drain's
emission.

**Each emission names its carrier** (`carrier`: `typed_line` or `store_drain`), so a latency
measurement can split the population it is judging — the cards whose composer was free from the
cards deferred past the budget. Without it a reader can see that a card was woken but not which of
the two distributions it belongs to.

**Each emission carries the creation stamp it saw** (`item_created_at`, parallel to `item_ids`).
⚠️ The arrays are the same length only on records written after this field existed; every earlier
line carries `item_ids` with no `item_created_at`, so a reader must tolerate a missing or short
array rather than indexing it. ⚠️ An item id is **not unique across incarnations**: it is
`sha256(session:kind:detail)`, so a card that is closed and raised again reuses it, and a reopen or a
duplicate-suppressed push rewrites the item's `created_at` in place. A join keyed on the id alone
therefore pairs an old emission with a new creation — measured 2026-12-08, a join over 183 wakes
produced a delta of **−6178 s**, an emission 1.7 h before the card it named was created.
`(item_id, created_at)` names one incarnation.

**Change-triggered passes are floored at the tick interval.** The attention store is written many
times a second and every write signals the wake job. A signal arriving inside
`managerWakeMinPassInterval` (equal to `ManagerWakeInterval`, 10 s) schedules one deferred pass
at the floor's edge instead of running at once, so a burst of writes costs at most one pass per
tick rather than one per signal; the 10 s tick is unchanged.

## The line's fields

A batched line reads:

```
attention gate: <item_id> (<session>)? target="<target>" class="<class>": <payload>; …
```

The `(<session>)`, the `: <payload>` and any segment after the first are each optional; the two
quoted fields are not.

- **`<item_id>`** — the store item the card names. It is what a manager polls.
- **`(<session>)`** — the producer's session name, when one resolves. Absent otherwise.
- **`target="<target>"`** — the tier that must answer the card: `operator`, `fleet`, `goal:<slug>` or
  `topic:<slug>`. ⚠️ **Quoted, because a goal/topic target is a vault title** and carries spaces and
  colons (`target="goal:Trading: Deploy to Prod"`); unquoted, the first `: ` inside the slug would
  read as the payload boundary. ⚠️ An **empty** target renders as `operator`, which is the schema's
  fail-open default and the same reading `IsOperator()` gives it.
- **`class="<class>"`** — the producer's `interrupt_class` (`approve` / `pick` / `ack`, or `decision`
  where the mint path declares it). ⚠️ An empty class renders as `unknown` rather than being
  omitted: a missing token reads as "not applicable", which would let a card with no declared rung
  look like one that has none.
- **`<payload>`** — the operator-facing text, flattened and bounded to `managerWakeLabelMax` runes.
  Omitted, with the trailing `: `, when the card carries no payload.

⚠️ **The fields are on every SEGMENT, never on the line's header.** A batch can carry a card at
another tier — a goal manager's own card that escalated, or an operator-tier card whose liveness
subject is the manager itself — so one header for the batch would state a tier the batch does not
have. Measured 2026-12-03: a manager woken under a header that said *handle them now, before the
operator answers* answered six cards inside their escalation window, two of them task approvals
whose own text said the approval was the operator's alone.

⚠️ **This covers the store arm's batched line only.** The transcript arm shares the
`attention gate:` prefix but types `<item_id> (<label>): <detail>` — the store item the gated
session holds, which is what a manager polls. It names no target. A gate whose session holds no
open store item is not typed at all: there is no item id to name, and the park card is what reaches
the pane.

The busy-composer **drain hook** (`scripts/pending-wake-drain.py` in `bborbe/claude-supervisor`)
renders the same fields from the same item and adds a per-card instruction: its header states only
that the composer was busy, and each card's line carries `RELAY` for an operator-targeted card — or
for a tier other than the receiver's when `ATTENTION_MANAGER_TARGET` names the receiver's own
subject — and the unchanged *handle it now* otherwise. That half ships with
`bborbe/claude-supervisor#1181`; until it is released, the installed hook still prints one
unconditional *handle them now* header.


## The output-equivalence probe

The per-pass `GateStates` fix (PR #560) moved the transcript arm's cost without changing its
output: `prepareTranscriptArm` takes one shared `GateStates` call per pass and `statesFor(manager)`
projects that reading onto the manager's tracked set, where the pre-fix code called
`GateStates(trackedFor(manager))` once per manager. Grading "the output was preserved" on the raw
`kept` / `flushed` means does **not** work: both track the board's open-item population, which
fell from `items` p50 ~126 to ~15–18 between the windows, so one ±10 % band flipped sign between
two consecutive post-fix windows (`kept` +12.4 % then −10.9 %). Those means measure the population,
not the fix.

**The statistic.** `states_per_manager_pass` — the gate states the transcript arm projects and
hands to `tracker.Observe`, divided by the work the arm actually does:

```
states_per_manager_pass = Σ_passes Σ_managers |statesFor(manager)| / (managers × passes)
```

- **Numerator** — `|statesFor(manager)|`, the states projected for one manager (`statesFor` is the
  transcript arm's projection of the shared `GateStates` reading onto `trackedFor(manager)`).
- **Denominator** — `managers × passes`: one `tracker.Observe` call per manager per pass. That is
  the arm's work, so the statistic is comparable across board shapes.
- **Why it does not track the population** — `GateStates` returns one `ManagerGateState` per
  requested tracked session whatever that session's decision is, so the projected state count is
  the tracked-set size (the manager plus its non-manager spawned sessions) and does not move when
  the store's open-item population does. The raw `kept` mean does move with it.
- **What changes it** — a broken projection. `statesFor` returning the shared reading unfiltered
  makes every manager project the union (managers × the union, so the statistic jumps by roughly
  the manager count); dropping one manager's states drops that manager's whole tracked set.

**The live counter.** `pass_elapsed` carries `gate_states=%d` — the pass's
`Σ_managers |statesFor(manager)|`. Over a window, `states_per_manager_pass` is
`Σ gate_states / Σ managers`; per pass it is `gate_states / managers`. (The archived windows
predate this field, which is why the probe below replays them by shape.)

**The probe and its verdict.** `pkg/manager-wake-output-probe_test.go` replays a window's board
shape (`managers` p50, `items` p50) through the real wake job with the real `ManagerGateTracker`
and a recording tracker that captures the states `Observe` received. For each manager it computes
the per-manager reference reading — `GateStates(trackedFor(manager))`, the pre-fix call shape —
and grades **exact equivalence** of the projected state set (session id, label, decision, reason,
detail). `mismatched == 0` is the verdict; the equivalence rate is `matched / max(observed,
expected)`.

Run it:

```bash
go test ./pkg -run TestSuite -count=1 -v \
  -ginkgo.focus="manager wake output-equivalence probe" -ginkgo.v
```

**Windows validated on** (the four archived `stderr.log` windows the parent row graded DoD3 on;
the `kept` means are those windows' own `pass_elapsed` readings, quoted from
`[[The Manager Wake Latency Tail Is Bounded]]`):

| window | passes | `managers` p50 | `items` p50 | raw `kept` mean | `states_per_manager_pass` | equivalence |
|---|---|---|---|---|---|---|
| pre-fix A, 2026-12-13 10:30–10:41Z | 142 | 18 | 15 | 8.542 | 3.000 | 1.000 |
| pre-fix B, 2026-12-12 21:26 → 12-13 10:41Z | 19 799 | 18 | 126 | 8.685 | 3.000 | 1.000 |
| post-fix A, 2026-12-13 22:42 → 12-14 00:42Z | 2 596 | 19 | 18 | 9.601 | 3.000 | 1.000 |
| post-fix B, 2026-12-14 12:23–14:02Z | 1 414 | 15 | 17 | 7.612 | 3.000 | 1.000 |

Across these four windows the probe statistic varies by **0 %** (well inside the ±10 % band),
while the raw `kept` mean varies by **26 %** (`9.601 / 7.612`). Pre-fix A/B differ 8.4× in
`items` p50. The probe fixture fixes two workers per manager, so the expected
`states_per_manager_pass` is `1 + 2 = 3.000`; the fixture varies only the window's manager count
and open-item count.

**Broken-projection demonstration** (the same pre-fix A window, same fixture):

| build | `states_per_manager_pass` | equivalence | mismatched |
|---|---|---|---|
| fixed | 3.000 | 1.000 | 0 |
| `statesFor` unfiltered (shared reading) | 54.000 | 0.056 | 918 |
| `statesFor` dropping one manager's states | 2.833 | 0.944 | 3 |

Both broken builds fail the probe: the unfiltered projection hands every manager all 54 states
(18 managers × 3 tracked sessions) instead of its own 3; the dropped projection loses 3 states
from one manager.

⚠️ **What the probe does not measure.** It grades the projection's output (the states the arm
hands `tracker.Observe`), not the downstream typed lines or `tracker.Observe` transitions, which
depend on the gate decisions and therefore on the open-item population. It is the statistic for
output-preservation criteria on this arm; a criterion phrased on the raw `kept` / `flushed` means
should be re-based on `states_per_manager_pass`.

### The answered-history read

The wake job reads the answered park-answer view with ONE `AnsweredByProducersJSON` walk per pass
over the **union** of every unparked manager's parked producer set (`prepareAnsweredUnion`), then
filters that decoded view per manager to its own producer set (`managerAnswerViewFor`) before the
tracker observes it. The read walks the producer-keyed answered index
(`attention-answered-by-producer`, keyed by `producer_id` + the time-ordered item key) — one
reverse cursor per producer over its own prefix — not the whole history index, which used to cost a
`bytes.Contains` scan over every row's value for one or two producers. Previously the read was
taken once per distinct producer set per pass, so a pass with N managers parking different workers
walked the whole history index N times. The per-manager filtering is what keeps the `#555`
invariant: a manager only ever sees the answers for its own
producers (and their 8-char `park:` session aliases), never another manager's. A failed read
leaves the union view nil, which suppresses the re-post rather than firing it. The read is per
pass — no cache is carried across passes, so a fresh answer is seen on the next pass. Its duration
is added to `storeviews_s` in `pass_elapsed`. Each row is the stored index value appended
verbatim: `kv.StoreTx.Add` wrote it with `json.Marshal(Item)` and `HistoryJSON` re-encodes the
same struct, so the read decodes and re-encodes nothing.

### The pass's other per-pass costs

Eleven reads the pass pays once per pass (or once per pass per manager) are bounded to what the
pass actually needs:

- **Heartbeat snapshot** — `GateStates` reads the heartbeat store's in-memory snapshot once
  (`List`) and looks up each tracked session from it, instead of `Get` per session (one
  `os.ReadFile` per tracked session per pass).
- **Ledger maps** — `ledgerMaps` builds the by-session owners map and the by-spawner children
  map in one pass and caches the pair for 120 s (`managerWakeLedgerTTL`).
- **Transcript stat** — the wake job's transcript source is built with
  `NewTranscriptReaderWithStatCache`, which reuses an `os.Stat` result for 120 s
  (`transcriptStatTTL`); `GateEvidence` no longer stats every tracked transcript on every pass.
- **Session-registry statuses** — cached for 120 s (`managerSessionStatusesTTL`) instead of
  re-reading the registry directory on every pass.
- **Tracked set and gate-state projection** — `trackedFor(manager)` and `statesFor(manager)` are
  memoised on the pass (`trackedCache` / `statesCache`), and the ledger is indexed by spawner
  once per pass (`spawnerChildren`, `ledgerMaps`) so `trackedFor` is a lookup instead of a scan
  of every ledger row per manager.
- **Fleet-manager registrations** — `fleetManagerRegistry` caches its directory read for 120 s
  (`fleetManagerRegistryTTL`), twelve wake ticks; the pass resolves the Fleet
  Manager on every pass.
- **Provenance** — resolved lazily in `provenanceFor`, only for the items a wake line is built
  for (`managerWakeBatchLine` reads `SessionName`); a pass that types nothing resolves none.
- **Wake-event prune** — `PruneWakeEvents` runs at most once per 30 s (`wakePruneInterval`, far
  inside the 48 h `WakeEventRetention`) — the key walk alone measured 0.10 s per 30 s — and its
  read-only check opens the write transaction only when something is actually expired (a bbolt
  `Update` commits, fsync included, even when it deletes nothing).
- **Transcript paths** — `Paths` reuses its cached path set for 2 s (`transcriptPathsTTL`) when
  the reader has the injected stat clock; the project-directory stamp key (one `os.ReadDir` plus
  an `Info` per project directory) otherwise ran on every pass.
- **Session liveness** — the liveness checker's listing and fresh-listing windows are 2 s
  (`sessionRegistryCacheWindow`, `freshListingWindow`), so `liveManagers` and
  `resolveFleetManager` do not re-list the registry every second.

A held park card (open with an answer recorded) cannot be retired by the arm-less `CloseIfOpen`
(`ErrHeldCardCloseNeedsArm`); `closeParkCard` closes it with arm `manager-wake` once a delivery
arm has attempted the answer, and the store still refuses while no attempt exists
(`ErrHeldCardNeverAttempted`). `reapExpiredHeldParkCards` retires a held park card whose delivery
attempt is `ExpiredOutcome` — the arm found the park gone and the answer can never be delivered.


## The wake budget

One named constant, `WakeBudgetCap` (3), bounds the wakes one **open** card sends to one **target**
inside a rolling `WakeBudgetWindow` (24 h), across both carriers and across restarts. It bounds the
hourly re-emit and the repeated store drain, not the first wake.

- **Per card and target, not per card.** A card that climbs goal → topic → fleet is owed a first wake
  at each tier. An escalation opens a fresh budget for the new target, and the old target's spent
  budget stays spent, so the per-item total a day is at most the constant times the targets on the
  card's path.
- **Reserved before the send, not counted after it.** Both carriers take an allowance from the
  append-only wake record in one atomic store write before they emit. Of a typed send and a store
  drain racing at the last allowance, exactly one wins and the other emits nothing.
- **A reservation with no recorded outcome stays spent.** After a crash, or after a typed line the
  carrier cannot prove was submitted, the allowance is not refunded. The bound is "at most the cap",
  never "at least". An allowance is returned only when the carrier proves nothing was typed
  (`no-pane`, `refuse`, `resolved`, `busy`). A `busy` release keeps the line an earlier attempt could
  not prove, so that line is still checked before anything is typed again.
- **Raw events first, aggregates second.** Every reservation, release, delivery and uncertain send is
  one timestamped event — card, target, carrier, time, outcome, and the card's state at emission — in
  an append-only record that survives a restart. Every count is derived from it, and no aggregation
  discards the events it summarises.
- **A held or closed card never emits.** A held card is open with `answered_at` set: the answer is
  recorded and only its delivery is outstanding. A closed card is terminal. Neither is kept, and the
  store drain returns neither.
- **The reopen rule.** A card reopened after a failed answer delivery is a fresh open card, so it is
  kept and woken again — subject to the same per-(card,target) budget as any other card. A reopen
  records no separate exempt allowance: the cap is one rule, counted from the wake record alone, and
  a card whose budget is spent stays silent until the window rolls rather than gaining a fifth wake
  by being reopened.
- **The ambiguous-send rule.** An uncertain send through the pane carrier keeps its reservation: it
  counts as one wake, is not refunded, and is not retyped as if it had never been sent. The exact
  line goes on the wake record before the text enters the pane, so the next attempt — on this process
  or after a restart — proves whether that line already landed instead of typing it a second time.
  The per-pane record of that line is durable, so a restart restores it; a composer whose rows are a
  strict **prefix** of the recorded line is completed by typing only the missing remainder before the
  Enter, never submitted truncated and never retyped whole. A draft that is not a prefix of the
  recorded line belongs to a human and is never touched, and a `[Pasted text #N]` placeholder is
  opaque — the delivery reports it uncertain rather than clearing text it cannot prove it wrote.

## Failure directions

Every read failure emits nothing and logs — the next pass wakes normally. A manager with no pane, or
one whose pane the carrier refuses, is logged once and **parked**; the park clears on liveness, not
on the next pass. A session another delivery is typing into is **not** parked: the batch keeps its
place. A gate transition that was not typed, for any reason, is held in memory and typed on a later
pass, also after a park clears, unless the session has reported a newer one or its card was closed.
The pause between two tries grows up to five minutes; a transition whose record the store refuses ten
times is dropped with one warning (`action=gate_dropped`). A line that belongs to no single card is
recorded per pane before it is typed, because it has no card to store a submit intent under.
Two overlapping passes cannot double-type an entry: the second is skipped, and the next pass diffs
against the set the first committed.

## The predicates this port reproduces

From `gate-owner-filter.py` (`spawner_verdict` and `verdict`), reduced to the branches this job owns:

```python
def is_manager(session_id, ledger):
    record = ledger.get(session_id)
    if record is None:
        return True                      # absence is a manager, not a worker
    return record.get("role") == "manager"

def spawner_verdict(spawner, ledger, live):
    if not spawner:                      # no spawn edge to read
        return EMIT, UNOWNED
    if not is_manager(spawner, ledger):
        return EMIT, "worker-spawner"
    if live is None:                     # unknown is not empty
        return EMIT, "liveness-unknown"
    if spawner not in live:
        return EMIT, DEAD_MANAGER        # dead-manager keep
    return DROP, "peer-manager"          # the only drop

# hop 3b, inside verdict(): a manager's own gate has no spawn edge
if not spawner and is_manager(session_id, ledger):
    if live is not None and session_id in live:
        return DROP, "peer-manager-own"
```

The branches deliberately NOT ported — ownership claims and the `role: human` exclusion — remain
out of scope: the kept set is wide by design, apart from the self-produced drop above.

⚠️ The **self-produced drop** is NOT in the Python port. It was added 2026-11-24 after a manager was
typed its own `decision` card six times: it sits above every branch in the pseudo-code and is keyed
on `producer_id`, so an implementer following that block reproduces neither the branch nor the rule.

**Fleet routing for the unowned class was added 2026-11-21.** A card whose producer anchors no task
(`GoalScope.Foreign` answers `ok=false`) while the manager's OWN goal resolves is typed to the live
Fleet Manager alone — or nowhere when none is registered. Measured 2026-11-21: the exit observer's
cron card (`f5a4475f`) reached two goal managers that could not act on it. Every other unresolved
case still keeps: a manager with no goal page, a vault that cannot be read, and an item that names
no session at all.
