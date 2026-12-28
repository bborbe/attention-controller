# The session-record contract

One Claude Code session has **one record** of what is true for it right now. The session side
writes it, and every reader — the board, the liveness read, the card list, a manager deciding
whether to answer — reads it from there instead of from a heartbeat row, a ledger row, a hook
file, a transcript tail or a pane.

This page is the contract for the **observed half** only: the fields the session itself is the
sole authority on. The desired half (answer actions) is a later stage of the session-state-model
roadmap and is not described here.

The record exists because every observed field has two to four homes today, each with its own
words. `session_type` is `interactive` in the ledger and inferred from an empty `pane_id` in the
event ingest; `activity` is `generating` headless and `busy` on a tab; `role` is
`agent`/`manager`/`human` in the ledger and `worker`/`manager` in the target design; a single
question has three ids. A reader that picks the wrong home answers the wrong question
confidently — that is the defect this store removes.

Code references were re-read on 2026-12-28 at `bborbe/attention-controller@f338e1a7` (release
`v0.186.0`) and `bborbe/claude-supervisor@dc73f99a` (release `v0.603.3`). ⚠️
**`bborbe/claude-wrapper` was archived on 2026-12-08 and its Go source moved to
`bborbe/claude-supervisor`**, which is what the `CS/` prefix below names. Where this page and the
code disagree, the code wins and the disagreement is a finding to report — see *Known
differences*.

## The record

The record is keyed by `session_id` and holds exactly the fields below. A field with no value is
absent from the wire, never a zero value standing in for one.

| Field | Allowed values | Headless source | Tab source |
|---|---|---|---|
| `session_id` | The session's own `CLAUDE_CODE_SESSION_ID` (UUID). Shape-validated — it is the record key and becomes a store key, so `..` and separators are refused. | `Session.ID` (`CS/pkg/session.go`) | The registry entry's session id the tab writer adopted (`CS/pkg/tab_record_writer.go` `adopt`) |
| `role` | `worker`, `manager` | `Session.Role` → `ObservedRoleFor` (`CS/pkg/session_record_writer.go`) | A goal/topic page stamp or fleet-manager registration, else the spawn call's own record (`CS/pkg/tab_spawn_directory.go`), else the spawn ledger's role (`CS/pkg/tab_record_writer.go` `resolveTabIdentity`); a hand-opened tab is `worker` |
| `owner` | `goal:<title>`, `topic:<title>`, `fleet`, `operator` | `ObservedRecord.Owner`, resolved at spawn by `SessionOwnerResolver` (`CS/pkg/session_owner.go`): task goal, goal/topic page stamp, worker-manager registration, spawn-ledger spawner chain, else `fleet` | `ObservedRecord.Owner` resolved by `resolveTabIdentity` (`CS/pkg/tab_record_writer.go`): a goal/topic page stamp or fleet-manager registration (`ManagerOwner`), else the spawn call's own record (`TabSpawnDirectory`; open endpoint: `goal:<subject>`/`topic:<subject>` for manager tabs, `operator` for human tabs), else the spawn ledger's row (`human` → `operator`, else the `OwnerResolver`), else a hand-opened tab is `operator` |
| `task` | A vault task title, or empty. Paired with `vault`: both empty or both set. | **`open`** — `buildObservedRecord` is called with an empty task (`CS/pkg/session_record_writer.go` `publishRecord`) | **`open`** — the tab writer posts no `task` |
| `vault` | A registered vault name, or empty. Paired with `task`. | **`open`** — posted empty with `task` (`CS/pkg/session_record_writer.go` `publishRecord`) | **`open`** — the tab writer posts no `vault` |
| `session_type` | `headless`, `tab` | `ObservedSessionTypeFor(Session.Mode)` (`CS/pkg/session_record_writer.go`) | `ObservedSessionTypeFor("tab")` (`CS/pkg/tab_record.go` `BuildTabObservedRecord`) |
| `location` | `{host, pane}`: `host` is `local` or `pod`; `pane` is a WezTerm pane id for a tab and empty for a headless session | **`open`** — no writer posts `location` (`CS/pkg/session_record_writer.go` `ObservedRecord`) | **`open`** — no writer posts `location` |
| `activity` | `starting`, `busy`, `idle`, `exited` | `Session.State` → `ObservedActivityFor` (`CS/pkg/session_record_writer.go`) | The `<sid>.json` heartbeat hook's `state` → `tabActivityForState` (`CS/pkg/tab_record.go`) |
| `question.id` | A stable id, never minted per call — see *The question id*. Empty when no question is open. | `Question.ToolUseID` (`CS/pkg/session_record_writer.go` `observedQuestionFor`) | The open item's `tool_use_id`, else the closer id `<sid>:closer:<ts>`, else the item id (`CS/pkg/tab_record.go` `tabQuestionFor`) |
| `question.kind` | `permission`, `choice`, `closer`, `none` | `Question.Kind` → `observedKindFor` (`CS/pkg/session_record_writer.go`) | The open item's `kind`; `event: Stop` → `closer` (`CS/pkg/tab_record.go` `tabQuestionKind`) |
| `question.text` | The prompt's own text, or empty | `Question.Questions[0].Question` for an `AskUserQuestion`; empty for a permission prompt (`CS/pkg/session_record_writer.go` `observedQuestionFor`) | The `.open.json` `detail` (`CS/pkg/tab_record.go` `tabQuestionFor`) |
| `question.options` | The choices offered, as a list, or empty | `Question.Questions[0]` option labels (`CS/pkg/session_record_writer.go` `observedQuestionFor`) | `.open.json` `options` / `questions[0].options` (`CS/pkg/tab_record.go` `tabOptionLabels`) |
| `question.opened_at` | RFC3339, when the question opened | `Question.RequestedAt` (`CS/pkg/session_record_writer.go` `observedQuestionFor`) | The `.open.json` `ts` (`CS/pkg/tab_record.go` `tabQuestionFor`) |
| `question.channel` | The channel that can release this question right now: `permission-tool`, `hook-permission`, `ask-hook`, `stdin`, `pane`, or `none` | `Session.Controls` → `permission-tool` when the `answer` control is present, `none` otherwise (`CS/pkg/session_record_writer.go` `observedChannelFor`) | `hook-permission` while a live `PermissionRequest` hook holds the permission prompt (its claim is live), **`pane`** for every other tab question (`CS/pkg/tab_record.go` `tabQuestionFor`, `CS/pkg/tab_record_writer.go` `hookClaimFor`) |
| `closed.question_id` | The id of the last question that closed, or empty | `Question.ToolUseID` of the question that closed (`CS/pkg/supervisor.go` `closeQuestionLocked`) | The open line's `tool_use_id` / closer id / item id (`CS/pkg/tab_record.go` `tabQuestionIDForOpen`) |
| `closed.by` | An action id, `pane`, `moved-on`, `replaced`, `exit`, or — headless — the close path that fired: `answer`, `forget`, `rejected` | The close path: `answer`, `forget`, `rejected`, `replaced`, `exit` (`CS/pkg/session_record_writer.go`) | The close line's event mapped to `pane`, `moved-on`, `replaced`, `exit` (`CS/pkg/tab_record.go` `tabClosedByFor`) |
| `closed.evidence` | A transcript offset or a tool result; for a `closer`, the transcript entry that started the next turn | **`open`** — no code reads the tool result after an answer (`CS/pkg/supervisor.go`), so the field is left empty | **`open`** — the tab writer posts no evidence (`CS/pkg/tab_record.go` `BuildTabObservedRecord`) |
| `composer` | `empty`, `has-text`, `dialog`, `unknown`. Tabs only; absent for a headless session. | n/a — no pane | **`open`** — no writer posts `composer` today (`CS/pkg/tab_record.go` `BuildTabObservedRecord`); the pane read at delivery time is the tab writer's input only (`AC/pkg/pane-text-writer.go`). See *Open Questions → attention-controller* |
| `transcript_offset` | How far the writer has read the transcript, in bytes | **`open`** — no writer posts `transcript_offset` (`CS/pkg/session_record_writer.go` `ObservedRecord`) | **`open`** — no offset is stored today (`AC/pkg/transcript-reader.go`) |
| `observed_at` | RFC3339, **stamped by the store** from its own clock on every accepted observed write | The store stamps it (`AC/pkg/session-record-store.go` `WriteObserved`) | The store stamps it |

### Two values the record never carries

`activity: unknown` is a **read verdict, never a written value**. No writer may set `activity` to
`unknown`; a reader that finds `observed_at` older than the freshness window derives `unknown`
itself (see *Freshness*). A stored `unknown` would be indistinguishable from a session that
genuinely is unknown, and would outlive the window that produced it.

The one other `unknown` in the vocabulary is a different value with a different rule:
`composer: unknown` IS writable, because a pane read can genuinely fail — the field table lists
`unknown` among the composer's allowed values (`AC/pkg/session-record.go`
`UnknownSessionRecordComposer`).

`activity: idle` is never written while a turn is open. The turn boundary is the `result` event,
not `message_stop` — `CS/pkg/supervisor_apply.go` ends a message, not a turn — so a writer that
treats `message_stop` as the turn end writes `idle` inside a live turn, which is the
constant-`idle` defect this record removes.

## The writers

The contract is identical for both session types. Only the writer and the channel differ.

| | Headless (wrapper-owned, stream-json) | Interactive tab (WezTerm pane) |
|---|---|---|
| **The one writer** | `claude-wrapper`, the daemon that holds the child, reading the child's event stream | **`claude-wrapper` too** — the same daemon, reading the tab's own hook files (`heartbeat-state/<sid>.json`, `<sid>.open.json`, `<sid>.events.jsonl`) and posting the record. The tab's hooks stay the source of truth; the daemon is the writer. One writer for both session types (`CS/pkg/tab_record_writer.go`) |
| **Write endpoint** | `POST /api/1.0/session-record/{sessionID}/observed` | The same route |
| **Read endpoint** | `GET /api/1.0/session-record/{sessionID}` for one, `GET /api/1.0/session-record` for all | The same routes |
| **Change stream** | `GET /api/1.0/session-record/stream` | The same route |
| **What identifies the writer** | The per-child token minted at spawn, sent as `X-Child-Token` beside `X-Child-Session` — already the mechanism the answer store uses (`AC/pkg/handler/child-token.go`) | The same per-session token, minted and bound for the tab by the daemon through `POST /api/1.0/attention-child-token` (a tab the daemon did not spawn is bound on the spawner credential it already holds) |

⚠️ **The store accepts an observed write from the session's own writer and from nobody else.**
A write that does not carry the token for the session id in its path is refused with **`403`**,
the record is left exactly as it was, and one log line (sampled per session) names the session and
whether a token was supplied (`AC/pkg/handler/session-record-post.go` `refuseSessionRecordWrite`).
It is not a `400`: the body may be perfectly well formed and still be the wrong writer's. It is
not a `409`: nothing conflicted — the caller is simply not the owner.

⚠️ **A read is never gated on the token.** Only writes are. The board, the liveness read and a
manager's roster all read the same records.

### Heartbeat-only sessions

A live session that is neither a headless child the daemon holds nor an interactive tab the tab
writer adopts — a session started outside `claude-wrapper`'s spawn path (a vault-cli work-on
headless run, a direct `claude` probe, a merge-conflict resolver) — has a heartbeat row but no
writer in the two arms above. Its registry entry's `entrypoint` is not `cli`, so the tab writer
never adopts it, and the daemon holds no child for it, so the headless writer never posts it.

**The writer is `claude-wrapper`'s heartbeat poster** (`CS/pkg/heartbeat.go`
`WithHeartbeatRecords` / `heartbeatPoster.postHeartbeatRecord`), the same daemon, in the round
that stamps the session's heartbeat row. For every live registry entry it stamps whose
`entrypoint` is not `cli` it binds a per-session token through
`POST /api/1.0/attention-child-token` on the spawner credential — the same bind the tab writer
uses for a tab the daemon did not spawn — and posts the record.

The record carries the observed-half fields that path can supply:

| Field | Source |
|---|---|
| `session_id` | the registry entry's session id |
| `activity` | the heartbeat row the poster posts for the session (`state` → `ObservedActivityForHeartbeatState`) |
| `session_type` | the registry `entrypoint` (`sdk-cli` → `headless`, else `tab`; `ObservedSessionTypeForEntrypoint`) |
| `role` | the spawn ledger's `role` for the session when the ledger has a row for it (`ObservedRoleFor`); absent when the ledger has no row |
| `owner` | absent — the heartbeat path has no source for it |

A 403 refusal re-binds the token and re-posts, and the poster drops its cached token and role
once the session leaves the registry.

### Freshness

- **The writer posts on every event, and re-posts an unchanged record every 30 s on both arms.**
  The tab arm re-posts every 30 s (`CS/pkg/tab_record_writer.go` `DefaultTabRepostInterval`) — a
  live idle tab fires no hook at all, so the timer is what keeps it inside the window. The
  headless arm re-posts every 30 s too (`CS/pkg/session_record_writer.go`
  `headlessRecordRepostInterval`, `publishRecordForced`); its per-event post (`publishRecord`)
  queues only a changed record, so the timer is what keeps a quiet headless child inside the
  window.
- **A heartbeat-only session's record is re-posted every heartbeat round** — the poster's
  `DefaultHeartbeatInterval` (30 s) — beside the heartbeat row it stamps, so the record stays
  inside the window for as long as the session is live.
- **The freshness window is 60 s** — two 30 s tab re-posts. One missed post still reads live; two
  consecutive missed posts read `unknown`. The value matches today's shipped
  `SESSION_HEARTBEAT_WINDOW` (default `60s`, `AC/main.go`), so stage 1 changes no reader's timing.
- **`observed_at` is stamped by the store, never by the caller.** A writer that could declare its
  own freshness could declare itself immortal.
- **The durable copy lags an unchanged re-post by at most `sessionRecordRefreshInterval` plus one
  flush interval (30 s + 10 s = 40 s).** Every accepted write stamps `observed_at` and the in-memory
  snapshot (every read endpoint) carries it immediately. A content change rewrites the record file
  at once; an unchanged record (only `observed_at` moved) is written by the store's flush tick
  (`sessionRecordFlushInterval`, 10 s) once the persisted stamp is older than 30 s — inside
  the 60 s freshness window, so a restart never reads a live session as stale. On shutdown the
  store flushes every deferred record. The directory scan runs every `sessionRecordWatchInterval`
  (30 s): the store's own writes update the snapshot immediately, so the scan only bounds the view
  of a directory another process wrote.
- **Past the window a reader derives `unknown`.** `unknown` means *the record is stale*, never
  *the session is dead* — the store answers about the record, not about the process. The
  distinction matters because `absent` (no record at all) and `stale` (a record past the window)
  are different answers and authorise different actions: only `absent` may let a caller resume
  onto a session.

## The endpoints

Registered on the board's router (`main.go`), so they are reachable wherever the board is:

| Route | Answers |
|---|---|
| `POST /api/1.0/session-record/{sessionID}/observed` | Writes the observed half. `200` with the stored record read back, never the request echoed. `400` for invalid JSON, a malformed `session_id`, a body whose `session_id` differs from the path, or a field outside its allowed values. **`403`** for a writer that is not the session's own — the record is unchanged. `500` for a store failure. |
| `GET /api/1.0/session-record/{sessionID}` | One record, or **`404`** when the id has never been written. `400` for a malformed session id. `500` for a store failure — never `404`. |
| `GET /api/1.0/session-record` | Every record as a JSON array, each with `age_seconds` and `live`, live and stale alike. Served from an in-memory snapshot kept current by a watcher, never a per-request disk scan. |
| `GET /api/1.0/session-record/stream` | The change feed — see *The change stream*. |

⚠️ **`absent` and `stale` are different answers and must stay different.** `404` means *never
written*; `200` with `live: false` means *written, past the window*. Collapsing them is the defect
this endpoint exists to prevent.

⚠️ **An unreadable store is a `500`, never `404`.** "No record" is the answer that authorises a
caller to act as though a session never existed.

## The change stream

`GET /api/1.0/session-record/stream` is a `text/event-stream` response, server-to-client only,
mirroring the attention stream's shape (`docs/attention-stream.md`). Each event is one
`data: <json>` line followed by a blank line:

| Field | Present | Meaning |
|---|---|---|
| `type` | always | `upsert` for a record that appeared or changed, `remove` for a record that left. |
| `session_id` | always | The record this event is about — the key a consumer matches on. |

The event names a record; it is not the record. A consumer that needs the fields reads them back
by id when the event arrives. The baseline rule, the missed-change gap and the "no keep-alive, no
replay, no event ids" promise are the attention stream's and apply unchanged.

## The question id

A question id is set by the session side when the question opens and is never changed or reused.
It is derived from something that survives a resume and a daemon restart:

| Kind | Id | Why it survives |
|---|---|---|
| `permission` | The harness's `tool_use_id` of the tool call that raised the prompt | The tool call and its id are in the transcript, so the same prompt found after a resume or a daemon restart carries the same id. |
| `choice` (`AskUserQuestion`) | The harness's `tool_use_id` of the `AskUserQuestion` call | Same. |
| `closer` | `<session_id>:closer:<turn-key>`, where `turn-key` is the open item's `ts` — the hook carries no transcript entry id (`CS/pkg/tab_record.go` `tabCloserID`) | The `ts` is written once when the closer opens and never rewritten, so the id is stable across a resume and a restart. |

⚠️ **A per-call id is not acceptable.** Today a headless question's `RequestID` is minted from the
tool process's clock at call time (`CS/pkg/mcp.go` `MCPServer.decide`), so a resume produces a new
id and every pending answer would be superseded. The `tool_use_id` is already captured on
`Question.ToolUseID` (`CS/pkg/session.go`) and is unused as identity — it becomes the id.

⚠️ **An identical re-ask gets a new id.** The id is the tool call's, not a hash of the question's
content. Today a tab's `.open.json` id is `sha256(session:kind:redacted detail)`
(`AC/pkg/attnlog/redact.go`), so the same question asked twice gets the same id and a stale answer
can match the later ask. The store's own item id is minted separately again
(`AC/pkg/attention-store-new-item.go` `newItem`); under this contract there is one id, and the
card carries it from creation.

For a tab question whose open item carries no `tool_use_id`, the record's id falls back to the
closer id (for a `closer`) or to the item id — the content hash — which is the only id there is
(`CS/pkg/tab_record.go` `tabQuestionFor`). That fallback is the one place where an identical
re-ask can reuse an id.

### The card carries the id

The board's card carries the same id in `Item.QuestionID`, stamped when the card is created —
from the hook line's `tool_use_id`, or the park's own when the guards prove they name the same
call. A closer card has no tool call: its id is `<session_id>:closer:<turn-key>`, where the turn
key is the open line's own `ts` — the same value the session side's `tabCloserID` derives it from,
so the card and the record name the same id. It is first-write-wins: a re-push may fill an empty id
when creation could not resolve the record, but never replaces one, because re-pointing a card at a
different question is the defect, not a repair. It is deliberately not `RequestID`, which is the
wrapper's per-call, clock-minted value and cannot survive a resume.

For a tab question whose hook line carries no `tool_use_id` (and is not a closer), the id is
stamped from the session record: the record's open `question.id`, or its `closed.question_id` when
no question is open (a `question` object with kind `none` is not open), but only when that id is
the event's own `ItemID` — the hook open line's item id, which is what the record carries for such
a question. The join is that exact identity, never a
time window: a record that still shows an earlier question, or has moved on to a later one, carries
a different id and lends nothing.

Both creation-time joins are lag-tolerant. The wrapper probe is re-tried every 250 ms for up to
15 s while the ask is younger than `gateAskLag` (the wrapper's park can register ~9 s after the
ask), and the tab record is re-read on the same cadence and
deadline until it names the event's item — a record that already shows a question opened after the
ask is the record moving on, not lag, and stops the retry at once. One deadline bounds both binds,
so the serial ingest pass is held at most once per event.

A headless permission card whose hook line carries no `tool_use_id` and whose park did not match
takes its id from the session transcript: the assistant `tool_use` block whose name and input
match the event's detail, and whose id is the harness's `tool_use_id`. A pending block (no
`tool_result` yet) is preferred; when the ingest consumes the open line late — 15–30 s after the
ask, by which time the gate has been answered and the tool has run — the matching block already
carries its `tool_result`, so a completed block is accepted when its own record timestamp sits in
the ask window (`[ask − gateAskLag, ask + gateAskSkew]`). Only one matching block is accepted; zero
or an ambiguity leaves the id empty and the card `gate_held`.

The detail body is matched against the rendering each hook produces for the block's input: the Go
hook's first priority key value (`command`, `file_path`, `path`, `url`, `pattern`, `query`,
`description`, `prompt`), else compact JSON; the Python hook's (`attention-log.py`
`tool_detail()`) first priority key value (`command`, `description`, `file_path`), else
`json.dumps(input)` — default separators (`, ` / `: `), ASCII-escaped strings, input key order.
A hook's fallback is a candidate only when no priority key gives a value, as in the hook itself.
The PermissionRequest hook on the Mac is the Python one, so a fallback detail (a tool with none of
those keys — e.g. `Skill`) arrives as `{"skill": "playwright-cli"}` with a space after the colon;
matching only compact JSON left every such card with an empty `question_id` (4 mismatches in the
2026-12-27/28 SC5 reading). The Python fallback is accepted only when the whole `json.dumps` fits
in 120 characters: the Python hook hashes the detail after cutting it, so a cut detail is a prefix
of every call sharing the first 120 characters and both the string match and the event-id hash
proof would bind a park to the wrong call. A card whose Python fallback detail was cut therefore
stays without a `question_id`, as before this change.

Two cases widen that lookup without loosening the join. **A failed wrapper probe is not evidence
of a tab session:** when the probe returned no mode, the session record's `session_type` decides —
a `headless` record runs the transcript lookup, a `tab` record never does (a declared
`interactive` mode is never overridden). **An ambiguous transcript match** (an identical block
from an earlier ask inside the loose window) is settled from the record only when the record's
question id is provably this ask's: EXACTLY ONE matching transcript block must have been emitted
at the ask (its record timestamp within `gateAskSkew` either side), and the record's id must be
that block; an open question's `opened_at` must sit inside `[ask − gateAskSkew, ask + gateAskLag]`;
and no other card of the session may already carry the id (the transcript lookup refuses an id
already carried too, so the same ask presented twice never stamps one id on two cards). Two
parallel identical blocks inside the ask window leave the id empty — nothing tells them apart,
and a wrong id is worse than an empty one.

A permission card is not created at all when the prompt is already over: every transcript block
matching the event's detail at the ask (within `gateAskSkew` either side) already carries its
`tool_result` — the call ran (or was refused), so no matching ask is still open. The skip needs
that positive proof: an unreadable transcript, no matching block at the ask, or any matching block
without its result keeps the card, and so does an open question — a wrapper park the probe saw,
or an open question on the session record. The first open of a repeated prompt is already dropped
as decided by the wrapper's permissions log; this skip covers the second presentation of an
already-answered ask.

The same skip covers a `question` card (`AC/pkg/gate-tool-use-id.go` `questionAskSettled`): it is
not created when every transcript `AskUserQuestion` block matching the question text at the ask
already carries its `tool_result` — an answer, a cancel, a timeout, or a refusal by a `PreToolUse`
hook; a still-open menu has none. Two things differ from a permission card. An open question on
the session record does not keep the card, because a tab record takes its question from the hook
event log, which never sees a refused call end. And while a matching block has no result yet, the
read repeats until `questionRefusalSettleWindow` (1 s) after the ask, so a refusal written just
after the question's open line still counts. The positive proof and the wrapper-park exception
above apply unchanged.

⚠️ **The card is closed by the controller; the question is not.** A `question-reconcile` job
(15 s backstop) reads the board once per pass and closes, with a recorded `close_reason`, any open
card whose `QuestionID` is not its session record's open question: `question_closed` when the
record names it as the last one closed, `moved_on` when the record closes it `moved-on`,
`not_open_question` when the record has moved on to a newer question. This is
a producer-side withdrawal of the card, not a statement about the question — the session side
remains the only closer of a question. A permission card stays open when the record closed its
question with `closed.by: replaced` (`cardQuestionLive`): a second park replaces the first in the
record, but the replaced park still waits in the wrapper's pending registry and this card is its
only answer route. An empty id, a missing record, a stale record, and a card
younger than the record's own freshness window are each left alone: absence is not a
contradiction, a stale record is a snapshot rather than a statement about now, and the card and
the record are written by two producers whose order is not guaranteed so a fresh card's mismatch
is lag rather than evidence. A held card (open with `answered_at` set) is closed as undelivered
when the record proves the question ended (`CloseUndeliveredQuestionEnded`), because the hold has
no menu left to type the answer into.

### Close evidence and who may close

- **Who may close:** the session's own writer, and nobody else. The store never closes a question
  on a timer, and the controller never closes one — a question is closed when the session side
  observes it closed.
- **`permission` and `choice`:** the evidence is the released tool call's result, or the answer
  present in the transcript beyond the `transcript_offset` recorded when the question opened
  (the contract's evidence rule; no writer posts `transcript_offset` or `closed.evidence` today —
  see *Known differences*).
- **`closer`:** the evidence is the transcript entry that started the session's next turn. A real
  operator prompt arriving (the operator moved on) ends the closer question. A machine message —
  a task notification, system reminder, hook text, peer-session message, wake text typed by the
  attention system, or a slash-command envelope — does NOT: the session record keeps the question
  open (`CS/pkg/tab_record.go` `ReadTabQuestionState`, which walks the events tail back to the
  newest question open line and asks whether a legitimate ending came after it), so the card stays
  open and the answer the operator gives is delivered when the session is free. Idle rows and
  further machine messages in between change nothing; a board-delivered operator answer
  (`Operator answer, via attention board: …`) is the operator's answer and ends the question. The
  hook side already treats a system envelope as a local-only close (`closed_by: UserPromptSubmit`,
  `forward: false`); the record writer reads that close as local-only too.
- **`closed.by`** names what closed it: for a headless park the close path that fired — `answer`,
  `forget`, `rejected`, `replaced` or `exit` (`CS/pkg/session_record_writer.go`); for a tab
  `pane` (an answer typed into the pane), `moved-on` (the session started its next turn),
  `replaced` (a new question opened over it), or `exit` (`CS/pkg/tab_record.go`
  `tabClosedByFor`).

⚠️ **The shipped writers leave `closed.evidence` empty.** Neither arm posts evidence
(`CS/pkg/session_record_writer.go`, `CS/pkg/tab_record.go` `BuildTabObservedRecord`); see *Known
differences*.

⚠️ **A closer question cannot be observed closed before the next prompt arrives.** There is no
session-side close event for a closer today; the next turn is the only evidence — and only a turn
the operator started. A machine message that starts a turn leaves the closer open
(`CS/pkg/tab_record.go` `ReadTabQuestionState`, `CS/pkg/tab_record_turn.go`
`IsMachineMessagePrompt`). A reader that needs "is this closer still open" reads it as open until
the next operator turn starts. See *Open Questions → claude-supervisor*.

## The mapping from today's stores

Every observed field has a home today. This table maps each of the sixteen observed-half rows of
the gap analysis's "Record Fields" table onto the record, with the vocabulary translation each one
needs.

| Record field | Heartbeat row | Ledger row | Hook `.open.json` | Attention item | Wrapper session state | Translation |
|---|---|---|---|---|---|---|
| `session_id` | `session_id` | `session_id` | `session_id` in the file path | `session_id` | `Session.ID` | none |
| `role` | none | `role` | none | producer kind | `Session.Role` | `agent` → `worker`; `human` → `worker` + `owner: operator`; `manager` unchanged |
| `owner` | none | none | none | `target` (resolved at push) | the spawn's resolved owner (headless); the `OwnerResolver` (tab) | the item's `target` is a resolved tier, not an owner; the record's `owner` is the spawn's owner for a headless child (`CS/pkg/session_owner.go` `resolveSpawnOwner`) and the `OwnerResolver`'s for a tab (`CS/pkg/tab_record_writer.go`) |
| `task`, `vault` | `task`, `vault` | `task`, `vault` | none | none | `SessionRecord.Vault` | none; both empty or both set |
| `session_type` | none | `mode` | none | none | `Session.Mode` | `interactive` → `tab`; `headless` unchanged |
| `location` | `location` | `pane_id` | none | none | none | heartbeat `local`/`pod` → `location.host`; ledger `pane_id` → `location.pane` |
| `activity` | `state` | none | none | none | `Session.State` | `generating` → `busy`; `waiting-on-operator` → `busy` **with** `question.id` set; `starting`/`idle`/`exited` unchanged |
| `question.id` | none | none | `item_id` (a content hash) | `question_id` (stamped at creation; was `ItemID`, minted by the store) | `Question.RequestID` (minted per call) | all three → the `tool_use_id` |
| `question.kind` | none | none | `permission` / `question` / `idle` | none | `Question.Kind` | `question` → `choice` or `closer` by the tool name; `idle` → `none` |
| `question.text`, `.options` | none | none | `detail`, `options`, `questions` | `detail` | `Question.Input`, `.Questions[]` | none |
| `question.opened_at` | none | none | `ts` | `asked_at` | `Question.RequestedAt` | none |
| `question.channel` | none | none | none | `answer_mechanism` (board-rendered) | `Session.Controls` | headless `answer` → `permission-tool`, else `none`; `answer_mechanism` is a board control, not a channel — tab `pane`, or `hook-permission` while a live hook holds the prompt (`CS/pkg/tab_record.go` `tabQuestionFor`) |
| `closed.*` | none | none | close line in `.events.jsonl` | `closed_at`, `close_reason` | the last close the child recorded | headless `closed.by` is the close path that fired; `close_reason` → `closed.by`; evidence `open` |
| `composer` | none | none | none | none | n/a | a pane read at delivery time only; `dialog` has no source today; no writer posts `composer` (see *Known differences*) |
| `transcript_offset` | none | none | none | none | event `seq` (in memory) | headless `seq` → bytes read; tab `open`; no writer posts `transcript_offset` (see *Known differences*) |
| `observed_at` | `at` (store-stamped) | `spawned_at` (caller-stamped) | writer `ts` | `asked_at` | `child.lastEventAt` | only the heartbeat's `at` is store-stamped; the record takes that rule for all writes |

### The vocabulary, in one place

| Record | Today | Translation |
|---|---|---|
| `session_type: tab` | `interactive` (ledger `mode`) | the word changes; the meaning does not |
| `activity: busy` | `generating` (wrapper), `busy` (heartbeat) | `generating` is a child with an assistant turn open — the same thing the heartbeat calls `busy` |
| `activity: busy` with a question | `waiting-on-operator` (heartbeat) | a session blocked on a prompt is inside a turn, so `busy`; the open question is `question.id`, not an activity value |
| `role: worker` | `agent` (ledger), `human` (a hand-opened tab) | `human` is a session no manager spawned — a worker whose `owner` is `operator` |
| `question.kind: choice` | `question` (hook, headless) | an `AskUserQuestion` call |
| `question.kind: closer` | `question` (hook) | a free-text prompt at turn end |

## Known differences

The contract's intended source and the shipped writers, at `bborbe/attention-controller@f338e1a7`
(release `v0.186.0`) and `bborbe/claude-supervisor@dc73f99a` (release `v0.603.3`):

- `task`, `vault`, `location`, `composer` and `transcript_offset` are accepted by the store and
  defined by the contract, but no writer posts them: the headless writer fills the record with
  `buildObservedRecord(*session, "", "")` (`CS/pkg/session_record_writer.go`), leaving `task`
  and `vault` empty, and the tab arm (`CS/pkg/tab_record.go` `BuildTabObservedRecord`) posts
  none of them either.
- `owner` is posted by both arms: a headless child from its spawn's resolved owner
  (`CS/pkg/session_owner.go` `resolveSpawnOwner` → `Session.Owner`), and a tab from a
  goal/topic page stamp or fleet-manager registration, else the spawn call's own record
  (`CS/pkg/tab_spawn_directory.go`), else the spawn ledger (`CS/pkg/tab_record_writer.go`
  `resolveTabIdentity`, `CS/pkg/session_owner.go` `ResolveOwner`); a hand-opened tab is
  `operator`.
- `role` is posted by both arms: a headless child from its spawn's role, and a tab from a
  goal/topic page stamp or fleet-manager registration, else the spawn call's own record, else
  the spawn ledger's row when it has one (`CS/pkg/tab_record_writer.go` `resolveTabIdentity` →
  `TabRecordInputs.Role`); a hand-opened tab is `worker`.
- The 30 s re-post runs on both arms (`CS/pkg/tab_record_writer.go` `DefaultTabRepostInterval`,
  `CS/pkg/session_record_writer.go` `headlessRecordRepostInterval`).
- A tab closer's id uses the open item's `ts` as its turn key, not a transcript entry id
  (`CS/pkg/tab_record.go` `tabCloserID`), and a tab question with no `tool_use_id` falls back to
  the item id (a content hash), so an identical re-ask can reuse an id in that case.
- `closed.evidence` is posted by neither writer (`CS/pkg/session_record_writer.go`,
  `CS/pkg/tab_record.go`).
- The board and the liveness read are served from the record: the board's
  session-question cards come from records with an open question routed to the
  operator, its controls follow `question.channel`, a stale record renders
  `unknown` as its activity, and `SessionLivenessChecker.Liveness` answers
  `live` / `unknown` / `exited` from the record (`AC/pkg/handler/attention-board-record.go`,
  `AC/pkg/session-liveness-checker.go`). Plain attention items with no session
  (a cron card) stay on the board from the attention store. A stale record's
  open question with no attention-store card is omitted from the board: it has
  no answer control and no card to hide, so it would sit there until the record
  was pruned. A stale backed record card keeps its card (activity `unknown`).
- Every record card has a corner X, and every open one has an answer form, Allow/Deny or
  Acknowledge. Allow/Deny cards send Deny from the X; on every other record card the X and
  Acknowledge hide the card and leave the question open. A card with no attention-store item gets
  one on its first answer or hide, created from the record's open question
  (`AC/pkg/handler/attention-record-backing.go`).

## Open Questions

Each question names the repo that decides it. None of them blocks the fields above from being
written; each blocks a reader relying on that field without a fallback.

### bborbe/attention-controller

1. **What writes `owner` for a tab?** **Answered: the tab writer.** The spawn call records
   `operator` for a human tab and `goal:<subject>`/`topic:<subject>` for a manager tab
   (`CS/pkg/tab_spawn_directory.go`); a hand-opened or late-promoted tab resolves the owner with
   its `OwnerResolver` — the vault page, the spawn ledger and the spawner chain
   (`CS/pkg/session_owner.go` `ResolveOwner`) — and posts it in the record
   (`CS/pkg/tab_record_writer.go` `WithTabRecordOwnerResolver`, `resolveTabIdentity`); a
   session whose owner cannot be resolved posts none. The channel is answered — the tab writer
   posts `question.channel: hook-permission` while a live `PermissionRequest` hook holds the
   prompt and `pane` otherwise (`CS/pkg/tab_record.go` `tabQuestionFor`). A reader that finds
   no owner still falls back to routing its card to the operator.
2. **What is the source of `composer` for a tab?** No hook reports composer state, and the target
   design forbids a pane scrape as a stored truth. Today only `wezterm cli get-text` yields it
   (`AC/pkg/pane-text-writer.go`). This contract allows a pane read at delivery time as the tab
   writer's input and nothing else. *Decides:* the attention-controller owner, with the
   claude-supervisor owner on whether a hook can report it.

### bborbe/claude-wrapper

3. **How does a headless session record `closed.question_id`, `closed.by` and `closed.evidence`?**
   **Answered for `closed.question_id` and `closed.by`; `closed.evidence` stays `open`.** The
   question id is the `tool_use_id` of the question that closed, and `closed.by` names the close
   path that actually fired — `answer`, `forget`, `rejected`, `replaced` or `exit` — recorded in
   the same write that clears the park (`CS/pkg/supervisor.go` `closeQuestionLocked`). `replaced`
   and `exit` are this contract's own words; the rest name the code path, because the path is the
   evidence that exists locally. `closed.evidence` remains `open`: no code reads the released tool
   call's result after an answer, so the writer leaves it empty rather than inventing one — reading
   it from the stream is still a later stage of the roadmap. *Decided by:* the claude-wrapper owner,
   2026-12-12, task `15ebf228-cafe-4276-ae46-55afb7df8dae`.
4. **Do concurrent permission prompts break the one-open-question rule?** R7 assumes one open
   question, with an ordered queue if the harness raises prompts concurrently. Today the MCP
   server reads the next `tools/call` only after the previous one decides (`CS/pkg/mcp.go`), so a
   second prompt is invisible until the first resolves; if a second registration does arrive,
   `setQuestion` overwrites the first park. Whether the harness can raise concurrent prompts at
   all is unverified. *Decides:* the claude-wrapper owner, by establishing the harness behaviour
   before the queue is specified.

### bborbe/claude-supervisor

5. **How does a live idle tab stay inside the freshness window?** **Answered: `claude-wrapper`.**
   The tab's own hooks stay the source of truth — `heartbeat-state` records activity at the event,
   `attention-log-event` records the question and its close — and the daemon reads those
   per-session files and posts the record, exactly as it posts a headless child's from that
   child's event stream. The daemon's tab arm re-posts every 30 s when the files are unchanged,
   which is what keeps an idle tab inside the 60 s window; it also polls the files every second
   (`CS/pkg/tab_record_writer.go` `DefaultTabPollInterval`) so an event lands inside 2 s. The
   heartbeat poster stops stamping an interactive tab, so the constant `idle` row is no longer a
   second answer. A tab the daemon did not spawn is bound a
   token through `POST /api/1.0/attention-child-token`, for which the daemon already holds the
   credential. *Decided 2026-12-13.*
6. **Which hook writes the event-log lines a headless child's record is built from?** Ingest turns
   hook log lines into cards, but where `attention-log-event` is registered and whether it fires
   for a headless child on every park is not established in either repo. *Decides:* the
   claude-supervisor owner, with the attention-controller owner on the ingest side.
7. **How is a `closer` question seen closed before the next prompt arrives?** The next turn is the
   only session-side evidence today (`AC/pkg/attnlog/stop.go`), so "closed" cannot be observed
   before the answer is typed. *Decides:* the claude-supervisor owner, with Open Decision 2 of the
   target design on the structured channel that would carry it.

## Related

- The session-state-model target design — rules R1–R42; this page specifies the observed half of
  its record.
- The session-state-model gap analysis — today's code against each rule; the source of the
  "Record Fields" table mapped above.
- The session-state-model roadmap — stage 1, which this contract is the foundation of.
- `docs/session-heartbeat.md` — today's liveness store, whose window rule this page adopts.
- `docs/session-ledger.md` — today's identity store, whose `role` and `mode` vocabularies this
  page translates.
- `docs/attention-stream.md` — the change-stream shape this page's stream mirrors.
