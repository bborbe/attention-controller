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

## What the answered-twin suppression costs

Of the four conditions, the answered twin is the only one that withholds a card
**indefinitely while the store still calls it open**, so the cost is stated here
rather than left to be rediscovered from a count that looks wrong.

The suppression is not a comparison against the items a read happened to decode.
`read(ctx, includeAnswered=true)` calls `suppressAnsweredTwins`, which consults
the durable answered index (`attention-store-answered-twins.go`), keyed on
`askIdentity(item)` — `DedupKey + "\x00" + Payload`. That index outlives the twin
itself: the answered sweep closes an answered item at `answeredMaxAge` (1 h by
default), which removes it from the live index, and the index is what stops the
next push of the same ask from re-rendering a question the operator has already
answered. The cost is the other side of that rule — once an ask has been
answered, **every later re-raise of it is withheld from the board** even though
it is a fresh `state: open` item.

Measured 2026-12-13 against the live store:

```
operator-targeted open=108  on-board=104  missing=4
```

All four were answered-twin suppressions, and all four were still `state: open`
with `answered_at: null`:

| Item | Dedup key | Class | Why it is withheld |
|---|---|---|---|
| `1d79d15fa7a5` | `fleet-keeper-lapse-1800000000-d0` | pick | ask already answered |
| `39645ebf0af7` | `fleet-keeper-lapse-1800000000-d0` | pick | ask already answered |
| `b8dc236cc56e` | `fleet-keeper-lapse-1800000000-d0` | pick | ask already answered |
| `75481d5b84e5` | `park:d8f4586e` | ack | ask already answered (55 closed siblings) |

So the count to expect per round is **not zero**: a producer that re-raises on a
timer — a stale-round lapse, a park on a session that stays parked — contributes
one withheld open row per re-raise until it stops pushing or the item expires. A
reader must not treat `missing > 0` as proof of a defect, and must not treat
`missing == 0` as proof the suppression is not firing: the three
`fleet-keeper-lapse` rows above were a single ask pushed three times, which is
why `missing` and "the number of distinct withheld asks" are different numbers.

The consumer side is a manager's problem, not the board's, and it has its own
signal: an asking session polls the re-raise and reads `OPEN`, which is true of
the item and false of the operator's ability to see it. `claude-supervisor`'s
`attention-ask.py poll` prints `ON_BOARD: no` beside `OPEN` for an
operator-targeted item the board does not render, so the manager can tell "not
answered yet" from "cannot be seen" without waiting a tick.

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
