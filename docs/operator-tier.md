# The operator tier for message cards

The attention store refuses to let a lower arm settle an **operator-tier** item. This page is
the doctrine for which message cards are operator-tier and which arms may settle them. Both
tables below are mirrored from `pkg/operator-tier.go` — `TestOperatorTierDocMatchesCode` parses
them and compares row for row, so a missing, extra or reordered row fails the build.

A `permission` card is tiered by the classifier verdict stored on the item at push time
(`permissionCardTarget` → `permissionTierManagerVerdict`): an `operator` verdict — or no
classifier attached, a failed call, or a payload truncated at the store cap — keeps `Target` on
the operator, and an operator-target permission card refuses a lower arm's answer (the operator-tier
gate reads the stored `Target`). A manager-tier permission card still answers as before, and the
time-bounded rule — `ManagerTierAnswerGrace` (120 s) — still governs a permission card the
routine policy held for a manager (`rule=tier-manager`). The **release write** on an
already-answered permission card (the delivery arm attaching `resolved_by`) is exempt from the
refusal only when it adds nothing but the resolver — no answer content, and a decision that is
empty or equal to the stored one — and it does not relabel the arm: `answered_by` is stamped on
the first write and on a fresh answer to a parked `awaiting_evidence` card, never by the release
write. The `ack` class is not governed by the store — it is a separate operator-tier class with
its own producer path.

## Which cards are operator-tier

An item is operator-tier when its `answer_mechanism` is **not** `permission` and one of these
holds:

- its `interrupt_class` is `approve` and the command its payload fences names one of
  the operator words below, or the payload fences no command at all, or
- its `interrupt_class` is `decision`, or
- its `interrupt_class` is `pick` and its producer kind is `manager`, or
- its `interrupt_class` is `pick`, its producer kind is `session`, and its payload matches one of
  the operator words below.

A `permission` card is operator-tier when its stored `Target` is the operator — the
classifier verdict recorded at push time (`permissionCardTarget`: an `operator` verdict, no
classifier attached, a failed call, or a payload truncated at the store cap). A
manager-targeted permission card is manager-tier and keeps `ManagerTierAnswerGrace`.

A `pick` from a session whose payload matches none of the words is manager-tier and unchanged.
Any other producer kind is unrated.

### The operator words

| # | Word |
|---|---|
| 1 | prod |
| 2 | production |
| 3 | deploy |
| 4 | make apply |
| 5 | make buca |
| 6 | merge |
| 7 | release |
| 8 | delete |
| 9 | force |
| 10 | secret |
| 11 | credential |
| 12 | token |
| 13 | live trade |
| 14 | TDR |
| 15 | approve: |

Matching is case-insensitive and word-bounded, exactly as the probe's `re.I` + `\b`.

## How an `approve` card is tiered

An `approve` card carries the command the approve-run helper will execute, fenced in its
payload. `resolveTarget` tiers it in this order, and the first step that decides wins:

1. **The operator-word rule** (`approveCommandIsOperatorOnly`, `pkg/approve-command.go`) on the
   **fenced command** — never the reason prose above it. A command naming an operator word is
   the operator's, whatever the classifier says. An operator word anywhere in the command counts,
   including inside a quoted argument: the rule can only move a card toward the operator, so the
   coarser match is the safe direction.
2. **The script-file rule** (`approveCommandRunsScriptFile`,
   `pkg/approve-command-script-file.go`) on the same command. A command that runs a script file
   — an interpreter handed a file, a path script, an inline program, or a launcher naming one —
   is the operator's, because the script's body is code no answer-side check has read.
   `claude-supervisor`'s `gate-answer-check.py` refuses exactly these cards in its clause 3
   ("Bash runs a script file — unseen code"), so no manager may answer one; routing it to a
   manager tier only parks it until the escalation window expires. The store's predicate is a
   deliberate **superset** of that refusal: over-reserving costs the manager's convenience,
   under-reserving restores the wait.
3. **The risk-class rule** — a card stored with `risk: risk` is the operator's, whatever its
   target. `claude-supervisor`'s `gate-answer-check` refuses such a card to every manager
   ("risk-class card — left for the operator, whatever the target"), and the approve-run helper
   stamps every card it posts with `risk: risk`, so a manager-targeted one could never be
   answered. The store mirrors the refusal so no card is manager-targeted and refused.
4. **The classifier's verdict** (`approveCommandIsManager`) on the same command. Only a
   `manager` or `allowlist` verdict lets the card fall through to its structural owner.
5. **Anything else is the operator's** — no classifier attached, a failed or timed-out call, an
   unknown tier, or a payload with no fenced command. This is the fail-closed direction: an
   undetermined class never defaults to the structural owner.

A `permission` card is excluded from all five steps — it is also `approve`-class but carries a
`Tool: text` payload, and it is tiered by the permission rule above (the classifier verdict
stored on the item at push time).

Steps 1–3 are pure reads of the card's command and risk and run before step 4, which spawns a
classifier subprocess with a timeout: a card a string rule already reserves for the operator
never pays for the classifier's opinion.

The two repos are kept in step by drift tests, not by this page:
`pkg/approve-command-script-file_internal_test.go` checks the script-file refusal, and
`pkg/approve-card-gate-answer-agreement_internal_test.go` drives the installed
`claude-wrapper gate-answer-check` over the card-shape table and fails when the store's first
target is a manager tier while gate-answer-check refuses the card to every manager. Both tests
skip where claude-supervisor is not installed, so they guard the operator's machine rather than
CI.

## Which arms may settle one

| # | Match | Value |
|---|---|---|
| 1 | equals | operator |
| 2 | contains | attention-board |
| 3 | prefix | supervisor:attention-next |

The **empty arm** is allowed on the **close** route — a producer withdrawing its own card names no
actor and answers nothing — and refused on the **answer** route, where an armless answer names no
operator.

⚠️ This is a transition constraint, not authentication. `answered_by` is caller-declared (see
`docs/answer-attribution.md`), so a caller that declares `attention-board` bypasses the refusal.
The control raises the cost of an accidental lower-tier settle; it does not defeat a deliberate
misdeclaration.

⚠️ `answered_by` is stamped on the **first** write only. A `permission` card accepts a second
write — the delivery arm's release write attaching `resolved_by` — and that write must not
relabel the arm that carried the answer: the operator's board answer (`attention-board`) stays
on the record. (Measured 2026-12-21: 40 rows read `supervisor` only because the release write
overwrote the operator's arm.)

## The probe it mirrors

The placement control that measures this population is `attention-placement.py`, a script in the
operator's private vault (not vendored in this repo). It is pinned here by commit and content
hash so a drift is auditable:

- script: `attention-placement.py` (operator's private vault, not in this repo)
- commit: `67925e3e3b6eced83ed8e969838830ca41e5a8ef` (2026-11-20)
- sha256: `250688b15d6e6cb56846d6fb5a5e737742ab76437f38fe0ef44008855ccfb899`
- functions: `expected_tier` (the word list and the `producer_kind` branch), `answer_tier` (the
  operator set)

⚠️ Two deliberate divergences, both in the store's favour:

- **The empty arm on the answer route.** The store refuses an empty `answered_by` on an
  operator-tier item, while the probe treats an armless answer with no `answered_at` as unrated
  (`None`, not a breach). The store is stricter than the probe here.
- **`approve:` on its canonical payload.** The probe's word list is one `\b`-bounded alternation,
  so its trailing `\b` after the `:` in `approve:` fails on the canonical `approve: repair` form
  (the colon is followed by a space, not a word character) and the token never matches. The store
  bounds `approve:` on the left only, so it matches `approve: repair` — the form the cards
  actually carry.

## Where role and owner come from

The session record is the authority for a session's `role` and `owner`
(`docs/session-record.md`). `pkg/owner-tier.go` `OwnerTierReason` reads the record
(`ownerFromRecord`): `goal:<title>`, `topic:<title>`, `fleet` and `operator` map to
the matching target, and a PRESENT record missing `role` or `owner` routes the card
to the operator and writes one `action=owner_tier_record_incomplete` line naming the
session id and the missing field (a complete record writes none). A session with no
record yet, no record store wired, or a record read error
(`action=owner_tier_record_unreadable`) degrades to the ledger-and-vault walk the
pre-record routing used, rather than sending the card to the terminal operator. A
ledger read error still logs `action=owner_tier_ledger_unreadable`. `NextTier` lifts
a manager's card when the manager's record `role` is `manager` and its record
`owner` names the same tier the card is targeted at; an unreadable record is
"unknown" and lifts too (a card one rung too high is still answerable, one on its
producer's own tier is not).

## A card is never targeted at its producer's own tier

The store resolves a card's first target from the producer's structural owner, and a
manager's owner is its own goal or topic — a tier the producer itself serves, where the
wake pass drops the card and nobody can answer it. `resolveTarget` therefore lifts such a
card one rung at push time (`nextTarget`: goal → its declaring topic or the fleet, topic →
the fleet, fleet → the operator) and stores that rung's `escalate_at`. `ownerTierOf` keeps
returning the manager's own tier, because the wake pass's `ownsTier` reads it; only the
stored target moves.

## An answered card is never escalated

An answered card keeps `state: open` with `answered_at` set until its answer is delivered
(the hold — every answer carrying something to deliver, not only a `permission` card), so the
escalation job's open-item read still sees it. Escalating it rewrote
`target` AFTER the answer — measured 2026-12-28 on item `6090b897…`: answered at
`topic:Echo Sky Run` by the `supervisor` arm, then climbed `topic:Echo Sky Run → fleet →
operator` while held, so the stored record read `target: operator` and the placement
control counted a legitimate manager answer as a lower-tier answer to an operator item.
`AdvanceTarget` now returns `false` for an item with `answered_at` set, and `EscalateOnce`
skips it; a re-push already leaves a held card alone (`updateExistingIfLive`), so escalation
was the only writer that could relabel an answered card's target.

## How the answerer's identity is derived

An arm is a declaration. Until 2026-12-09 the controller took it at face value: the
operator tier was a string match on `answered_by`, so any process that could reach the
board listener could settle an operator-tier card by naming itself `operator`.

The answer route now **derives** the identity before it trusts it, and records the
derived value beside the declared one:

| Channel | Proof | Resolves |
|---|---|---|
| The operator's board page | a token minted at process start and injected into the served page, sent as `X-Board-Token` | `operator` |
| A manager session | the declared `resolved_by` is a live member of the session registry | the declared arm |
| A spawned child | `X-Child-Token` + `X-Child-Session`, minted for that child at spawn and registered by the spawner | the child's own session id — never its parent's |

A write whose identity no channel proves is `unverified`; one the controller could not
even check (no registry, no token configured) is `unavailable`, which is a fact about the
controller rather than about the caller. Both are recorded, and neither is proof.

**Enforcement is a separate switch.** `ATTENTION_ENFORCE_ANSWERER` turns observation on
and refuses nothing. `ATTENTION_REFUSE_UNVERIFIED` turns refusal on: an unverified
operator arm, an unverified answer to an operator-tier card, or an unverified answer to a
**manager-tier** card is refused — `401` when the caller presented no identity at all, `403`
when it presented one that does not authorize the declared arm, because those two failures
have different fixes.
They are two switches on purpose — redefining the shipped one would turn every existing
deployment from observe to enforce on upgrade, with no operator action.

**The manager tier is verified too.** An `approve` card is routed to a manager because its
command is not the operator's (`approveCommandIsManager`), and that verdict is stored as the
item's `Target`. The answer gate reads that same stored decision: a card whose target is not
the operator's must be answered by a session the controller can prove is live, so the
routing decision and the verification cannot drift apart. The `permission` mechanism is not
identity-verified by this rule: a manager-tier permission card answers under its own tiering
(`ManagerTierAnswerGrace`), and an operator-target permission card is refused to a lower arm by
the operator-tier gate.

**The stored arm is the one the check proved.** Under enforcement `answered_by` is written
from the channel that passed, not from the body: a board answer stores `operator` even
though the page declares `attention-board`, and a refused answer stores nothing at all. The
caller behind a manager answer is named where it already was — `resolved_by` — because
`answered_by` names the ARM and the tier readers depend on that vocabulary.

**Every refusal is counted, not only logged.** `attention_answer_refused_total` carries
`route`, `reason` (`unverified` / `unavailable`) and `mode` (`enforce`), pre-initialised to
zero so a quiet process reads 0 rather than "no data". The labels are closed vocabularies:
the item id, the declared arm and the client stay in the log line, where an unbounded value
cannot mint a series.

**The line names the client.** A refusal records the item, the declared arm, the outcome,
the reason and the **recorded client** — user agent and remote address, read from the
request rather than accepted from it. "Who tried" is the question a refusal raises, and
`RemoteAddr` is the one part of the answer the caller cannot write for itself; a line
without it cannot tell a script from a stale browser tab. The line is written through a
port (`handler.RefusalLogger`) so a spec can assert its content — a log line nobody can
assert against is a log line nobody can prove.

The limit is deliberate and worth stating plainly: a process that reads the operator's
own channel — the served page, the controller's memory, a browser profile — is not
stopped by this. It stops a script that declares the arm and an agent session that calls
the API as a convenience.
