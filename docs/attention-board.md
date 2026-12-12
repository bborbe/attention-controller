# The board read and the arms' read

Two endpoints read the store, and they serve different populations. This page is
the contract for the split. The handlers are `pkg/handler/attention-read.go`
(`NewAttentionReadHandler`, `NewAttentionBoardReadHandler`); the routes are
`routes_attention.go` and `board_routes.go`. Where this page and those files
disagree, the files win and the disagreement is a finding to report.

## The two sets

| Endpoint | Store view | Population | Consumer |
|---|---|---|---|
| `GET /api/1.0/attention` | `store.Read` | every OPEN item, any target — operator, fleet, or a `goal:`/`topic:` manager; `answered` excluded | the arms (claude-supervisor, the wake job, the answer arm) |
| `GET /api/1.0/attention/board` | `store.ReadBoard`, then `boardItemsOf` | operator-targeted OPEN rows plus the operator-targeted ANSWERED records, each with its `board` render data | the operator board page |
| `GET /api/1.0/attention/stream` | — | a change signal (`upsert` / `remove` per item id), not a payload | the board page, which re-reads `/attention/board` on every frame |

## Why they differ

`/attention/board` is not a superset of `/attention`:

- **Target.** The board renders only `target == operator` (an empty target reads
  as operator). A `goal:` or `topic:` card belongs on that manager's gate feed,
  so the board withholds it even though it is open.
- **Answered.** The board keeps an answered record dimmed until the item closes;
  `/attention` excludes every answered item, because an arm must not be offered a
  question that already has an answer.
- **Probes.** A synthetic probe is omitted from the board and stays in the store
  as an audit trail.
- **Answered twins.** A re-raise whose ask was already answered is suppressed on
  the board; `/attention` still shows the open re-raise.

So a card can be in `/attention` and absent from the board (a manager owns it),
and a card can be on the board and absent from `/attention` (it was answered).
Neither direction is a defect.

`hidden` is not a difference between the two server reads: `HiddenAt` is returned
on both and the board page applies the hide as a client-side render filter. A
reader looking for a missing card should check target, answered state, the probe
tag and the answered-twin suppression before concluding anything was dropped.

## What the SPA reads

The board page fetches `GET /api/1.0/attention/board` for its population and
subscribes to `GET /api/1.0/attention/stream` only to know when to re-read it. It
never reads `GET /api/1.0/attention`. A reader who equates "the board" with
`/attention/board` and "the open set" with `/attention` will see two sets that do
not line up, and that is the reading this page exists to prevent.

## How the split is pinned

`pkg/handler/attention-board-vs-attention_test.go` asserts both directions
against a real boltkv store:

- a manager-targeted open card is in `GET /api/1.0/attention` and absent from
  `GET /api/1.0/attention/board`;
- an answered card is on the board and absent from `GET /api/1.0/attention`.

Each fails if either endpoint starts returning the other's population.
