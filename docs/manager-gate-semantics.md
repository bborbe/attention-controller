# The manager gate semantics

`ManagerWakeJob` carries two sources: the attention store, and the transcript-and-registry
source `ManagerTranscriptSource`. The store cannot carry a mid-turn `👤 You:` closer, so the
second source reads the workers' own transcripts and decides whether a tracked session is
**gated** (parked on the operator), **cleared** (settled with no live ask) or **held** (the pass
cannot justify a clear).

This page is the doctrine. The ten-row table below is mirrored from `ManagerGateRows` in
`pkg/manager-gate.go`, and `TestDocTableMatchesCode` parses this table and compares it to that
slice row for row — a missing, extra or reordered row fails the spec, so this page cannot drift
into a stub.

## The gate table

Evaluated in this order; the order is load-bearing.

| # | Condition | Verdict | Reason |
|---|---|---|---|
| 1 | status is None and not headless_live | cleared / held | unregistered:answered / unregistered |
| 2 | stuck truthy | gated | stuck:<cause> or stuck-tab:<cause> |
| 3 | status is None and closer unknown | held | closer-unknown |
| 4 | status is None and closer is an ask | gated | headless+closer |
| 5 | status is None and closer is not an ask | gated / cleared | store:open-item / headless:no-ask |
| 6 | status == "waiting" | gated | registry:waiting |
| 7 | status == "busy" and pending == "AskUserQuestion" and frozen | gated | busy+parked-modal |
| 8 | closer unknown | held | closer-unknown |
| 9 | status == "idle" | gated / cleared | idle+closer / store:open-item / idle:no-ask |
| 10 | anything else (busy, shell) | held | held:<status> |

The dead test (row 1) runs ahead of the stall test (row 2): a session with no registry entry and
no fresh heartbeat is gone, so it is `unregistered` even when its frozen transcript still carries
a stuck marker. The parked-modal limb (row 7) runs ahead of the closer read (row 8): it reads no
closer at all, so an unreadable tail must not demote a park it can see directly.

## The four None causes

The four causes that produce no positive answer keep four distinct behaviours:

- `unregistered` — HELD, membership dropped, and **announced** to the pane only when the session
  holds an open store item; with no item there is no id to name, so the record is dropped
  silently. A dead worker answered nothing, but there is nothing left to hold.
  **One split:** when the session's open items are ALL answered, row 1 clears instead
  (`unregistered:answered`) — the answer already resolved the gate, no arm will ever deliver it,
  and a HELD there is a line that can never clear. A session holding any UNANSWERED open item
  keeps the HELD, because nothing was answered and so there is nothing to clear. The answered
  set is `managerGateInput.AnsweredItems`, produced by `managerAnsweredSessionSet` from the same
  store read as `OpenItems`; it is absent — never empty-by-default — for a store that was not
  consulted, so an unpopulated field can only leave a gate HELD.
- lost-sight — HELD, **recorded** and membership dropped, but **never announced**. A session
  absent from the tracked set (task completed, `claude_session_id` changed, transcript vanished)
  is ordinary bookkeeping, so its record carries the exact-matched `managerUntrackedDetail` and
  no pane line is typed.
- `held:<status>` — **nothing emitted at all**, membership kept. A gated worker that starts a new
  turn reads `busy`; nothing was answered, so the gate stays up.
- `closer-unknown` — **nothing emitted at all**, membership kept. "No closer" is unknown rather
  than observed, and a failed read must not be representable as an empty result.

## The line names an item id

A `NEW GATE` or `AGED` line carries the **store item id** the gated session holds, never its session
id. The only follow-up a manager has is a poll of `GET /api/1.0/attention/<id>`, and the store
resolves item ids only — a session id there can only 404. Measured 2026-12-09: of 22 gate lines one
manager received, 14 named ids the store never held.

A session holding no open item therefore produces no gate line: there is no id to name. Its route
to the pane is the park card (below), which is re-posted for a gated session with no open item —
once that card exists the next pass has an item to name and the line is typed. A `CLEARED` line is
exempt: it names no item and still carries the session prefix.

## The content key

`NEW GATE` is keyed on `reason :: detail` — a hash of the emitted line's content — never on the
session id and never on session + reason. A gate whose body changes under a stable reason (an
`approve:` closer becoming a `pick`) re-emits, because the emitted line would differ; a session
whose content is unchanged emits nothing. A legacy membership-only entry is recorded in place
rather than re-emitted once, and the next pass can then tell a change from a repeat.

## The park card

A gated session whose store holds no open item gets one re-posted card, dedup key
`park:<sid8>`, producer kind `cron` (`pkg/manager-gate-repost.go`). Its shape follows the reason:

- **`registry:waiting` and `busy+parked-modal`** post an `ack` card. The prompt lives in the
  worker's own pane and no board answer can release it, so the card carries no options. Its
  payload names what the pane is waiting on, read from the transcript's pending `tool_use`
  (`TranscriptReader.PendingToolInput`):
  - an `AskUserQuestion`: each question and every option label, verbatim;
  - any other pending call: the tool name and its command (or the file it targets).
  The board's own jump control on the card (`jump_url`, resolved from the producer session's
  pane) opens the pane. The pending input is read only while the session holds no open item,
  so a long park costs one extra transcript read, not one per pass.
- **Every other reason** posts a `message` card whose free-text answer is the session's path.

**An `ack` park card closes only through the wake job's empty arm.** The store refuses a close
naming any arm, the operator's board arm included, with `PARK_CARD_CLOSE_WHILE_PARKED` (HTTP
409), so the board renders no Acknowledge on such a card while it is open. Two writers close it,
both naming no arm:

- **The retract** (`managerObserveRetracts`) once the session stops being parked.
- **The orphan reaper** (`reapOrphanedParkCards`) once the session is no longer live. It is the
  exit for the case the retract cannot reach: `liveManagers()` iterates only LIVE managers, so a
  manager that died while parked is never iterated again, and its card would otherwise sit until
  its 24 h expiry with no control on the board that could clear it (measured 2026-12-10 on
  `park:98ebb7f4`). The reaper runs once per pass, outside the per-manager loop, and reads the
  job's own `SessionLivenessChecker` — never `store.IsSessionLive`, which answers false both for
  a dead session and for a missing checker. It skips a card whose liveness ref names no session
  rather than reading that as dead, and under `session-liveness=off` the AlwaysLive checker
  reports every session live, so nothing is reaped.

**Its corner control HIDES, and that is the one card where the X is not a close — 2026-12-10.**
`POST /api/1.0/attention/{itemID}/hide` stamps `hidden_at` and leaves the item `open`; `/unhide`
clears it. The card is the operator's only pointer to a gate in another session's pane, and an
arm-caused close would silence the gate as well as remove the card: `managerAnswerSuppresses`
reads a later `park:` row as "this park is answered", so `managerRepostCandidates` would never
re-post. Hiding leaves the open item in place, which is what keeps the re-post suppressed
without claiming the park was answered, and both writers above still close it. The hide is
**not** a flag: a flag is the weekly per-producer misroute count's input, and a live park card
is correctly routed. See `Attention Item Schema` § The corner X's park row.

## The measured incidents

- **The dead test ahead of the stall test** (2026-10-09, session `e4fd1919`). A dead session
  whose frozen tail still carried a `stream-closed` marker was gated as `stuck:`, offering the
  operator a gate nothing could answer. The `status is None and not headless_live` row now runs
  first.
- **The content-key change** (2026-10-06, session `7f07a37a`). A session moved from an `approve:`
  closer to a `pick` while `idle+closer` held, and a session-keyed rule never re-emitted. The key
  is now the content, not the membership.
- **The `park:beeb6128` re-post** (2026-10-10). A lost park was re-posted four times, twice after
  the operator answered. An answered row that predates the current park belongs to a previous
  one and must not suppress a later re-post.
- **The `idle+closer` ageing measurement** (2026-11-01). Two sessions parked on fresh
  `AskUserQuestion`s inside 30 minutes delivered no escalation without a park clock. Only
  `ManagerParkedReasons` age, once per threshold per continuous park; a `stuck:` stall is not a
  park and never ages.
- **The content-free park card** (2026-12-10). Four goal managers parked on `AskUserQuestion`
  modals in their own panes. Each `park:` card said only "parked on a prompt in its own pane";
  the operator acknowledged each within 15–30 s, the ack closed the card while the modal stayed
  open, and the operator was left with no card for a live gate. The `ack` park card now names the
  question, and the store refuses an arm-named close on it.
- **The card that named options it would not accept** (2026-12-12, supersedes the option-label
  half of the entry above). The card carries no answer control, so `1. … 2. …` under it read as a
  menu the operator could not click — "it looks like a question that needs an answer, but I can't
  answer it in this form". The ack payload now carries the question only (`managerAskPrompt`); the
  pane remains the answer channel.
- **The answered question beside an open park card** (2026-12-12). The operator's answer to a
  session's question card carries a hashed dedup key, so a re-post suppression keyed on `park:`
  rows alone could not see it: five of six park cards were created AFTER their question had been
  answered, and the board showed every answered question as still open. The answered view is now
  keyed by producer id as well, and `managerAnswerSuppresses` reads both keys.
