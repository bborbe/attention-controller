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
- **Closed re-raises in a session record.** A session record can still hold a
  question open whose store item was closed as `redundant_reraise`. The board
  drops that record card, because its hide and its answer both resolve to the
  closed item and are refused. Any other close reason keeps the card.

So a card can be in `/attention` and absent from the board (a manager owns it),
and a card can be on the board and absent from `/attention` (it was answered).
Neither direction is a defect.

`hidden` is not a difference between the two server reads: `HiddenAt` is returned
on both and the board page applies the hide as a client-side render filter. A
reader looking for a missing card should check target, answered state, the probe
tag and the answered-twin suppression before concluding anything was dropped.

## What the answered-twin suppression costs

The answered twin withholds a card the store still holds `state: open`, so the
cost is stated here rather than left to be rediscovered from a count that looks
wrong. It is not the only condition that withholds an open card — a synthetic
probe is omitted too — but it is the one whose withholding is not the end of the
story.

The suppression is not a comparison against the items a read happened to decode.
`read(ctx, includeAnswered=true)` calls `suppressAnsweredTwins`, which consults
the durable answered index (`attention-store-answered-twins.go`), keyed on
`askIdentity(item)` — `DedupKey + "\x00" + Payload`. That index outlives the twin
itself: the answered sweep closes an answered item at `answeredMaxAge` (1 h by
default), which removes it from the live index, and the index is what stops the
next push of the same ask from re-rendering a question the operator has already
answered.

Two exemptions are load-bearing and both are checked on the read **and** on the
close, so neither half can undo the other:

- **Escalated.** An item with `escalated_at` set is never suppressed. Escalation
  is the store's own act of raising the ask to a higher tier (`Escalate` stamps
  `escalated_by`/`escalated_at`); withholding the card it just raised would make
  the escalation a no-op. The un-escalated byte-identical re-raise is still
  withheld, so one-ask-one-card still holds.
- **Held.** An item that is open **with `answered_at` set** is the answered card
  itself, not a re-raise of it — the hold keeps the answer on an open card until
  delivery — so it is never suppressed against its own record.

The row is **dropped from the board, not deleted**: the store still writes the
re-raise (suppression is open-scoped, and that rule belongs to the schema).
`closeRedundantReraises`, the second pass of `SweepAnswered` (ticked every
minute), closes a redundant re-raise `open -> closed` so the producer gets its
outcome instead of being parked on the twin's remaining lifetime. ⚠️ **A cron
producer is exempt from that close** (`item.ProducerKind == CronProducerKind`) —
a cron re-scans and re-pushes on its own interval, so closing its re-raise is
what makes the next scan post it again. A cron re-raise therefore stays
`state: open` and withheld from the board until it expires.

Measured 2026-12-13 against the live store:

```
operator-targeted open=108  on-board=104  missing=4
```

All four were answered-twin suppressions, all four were `producer_kind: cron`
(hence still open), and all four were `state: open` with `answered_at: null`.
Each row carries the probe's per-id fields and the three other documented
conditions ruled out for that id:

| Item | Dedup key | Class | Probe fields | Ruled out | Withheld by |
|---|---|---|---|---|---|
| `1d79d15fa7a5` | `fleet-keeper-lapse-1800000000-d0` | pick | `state: open`, `answered_at: null`, `displayed_at: null`, siblings: 2 open — the other two rows of this ask identity | Target — `target: operator`; Answered — `answered_at: null`; Probes — payload carries no probe tag | answered twin (`askIdentity` in the durable index); cron, so `closeRedundantReraises` leaves it open |
| `39645ebf0af7` | `fleet-keeper-lapse-1800000000-d0` | pick | `state: open`, `answered_at: null`, `displayed_at: null`, siblings: 2 open — the other two rows of this ask identity | Target — `target: operator`; Answered — `answered_at: null`; Probes — payload carries no probe tag | answered twin; cron, so not closed |
| `b8dc236cc56e` | `fleet-keeper-lapse-1800000000-d0` | pick | `state: open`, `answered_at: null`, `displayed_at: null`, siblings: 2 open — the other two rows of this ask identity | Target — `target: operator`; Answered — `answered_at: null`; Probes — payload carries no probe tag | answered twin; cron, so not closed |
| `75481d5b84e5` | `park:d8f4586e` | ack | `state: open`, `answered_at: null`, `displayed_at: null`, siblings: 55 closed | Target — `target: operator`; Answered — `answered_at: null`; Probes — payload carries no probe tag | answered twin; cron, so not closed |

The three `fleet-keeper-lapse` rows share one `askIdentity` — the same ask pushed
three times — so each sees the other two as open siblings. `75481d5b84e5`'s 55
closed siblings are its earlier re-raises, counted over the 1000-row
`/attention/history` window.

So the count to expect per round is **not zero**: a cron producer that re-raises
on a timer — a stale-round lapse, a park on a session that stays parked —
contributes one withheld open row per re-raise until it stops pushing or the
item expires. A reader must not treat `missing > 0` as proof of a defect, and
must not treat `missing == 0` as proof the suppression is not firing: the three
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

## The order the board renders in

The board sorts its population by arrival, ascending — the oldest card first, the
newest last — in `boardItemsOf` (`pkg/handler/attention-board-view.go`), before any
row is built. The sort is `(first_seen_at, item_id)`:

- **`first_seen_at`, not `created_at`.** `created_at` is rewritten on every
  duplicate re-push (`updateExistingIfLive`), because a suppressed re-push is a
  re-ask. Ordering by it would move a card every time its producer re-asked — a
  worse jump than no order at all. `first_seen_at` is first-write-wins, written
  once at insert, so a card's place is fixed when it first arrives.
- **`item_id` breaks ties.** A batch push writes several items inside one
  transaction and they can share a nanosecond, so `first_seen_at` alone is not a
  total order. The id makes it total, and it never changes, so two rows cannot
  swap between reads.
- **A nil `first_seen_at` falls back to `created_at`.** That is a row written
  before the field existed and never re-pushed since; it is filled on its first
  re-push from that row's *prior* `created_at`, so a legacy card freezes where it
  already sits instead of jumping once.
- **Answered rows stay interleaved.** They are ordered by the same key, not
  grouped below the open ones — grouping would make every answer a visible jump.

This is the only ordering the board adopts, and it is neutral between classes:
arrival carries no interrupt class, risk or producer. See `[[Attention Item
Schema]]` § The stack does not rank, which permits an ordering on exactly that
condition.

⚠️ The sort lives in the handler, **not** in the store's read. `Read` and
`ReadBoard` still return their items in index order and the store still ranks
nothing — the ordering is a property of this page's rendering, which is the
boundary the schema page draws.

## The row cache

`GET /api/1.0/attention/board` carries each row's rendered `pkg.BoardItem`
over from the previous read when everything the row derives from is unchanged
(`pkg/handler/attention-board-read-cache.go`). The cache is held by the board
read handler (one per process, like the stream's `boardRenderer`) and compares
each row's input on every read — the item, its resolved provenance, the
delivery report, the pending-delivery record, the live claim and the resolved
subject page. An input that differs rebuilds that row; an unchanged board
builds zero rows and serves the same response bytes an uncached build renders.
The cache is pruned to the current board's items on every read.

⚠️ Provenance and the store's delivery/pending reads still run on every read,
because a changed session or provenance state, or a newly answered card, must
appear on the next read exactly as it does without the cache; only the row
building (`newBoardRow`, including its consequence regex) is skipped.

## How the split is pinned

`pkg/handler/attention-board-vs-attention_test.go` asserts both directions
against a real boltkv store:

- a manager-targeted open card is in `GET /api/1.0/attention` and absent from
  `GET /api/1.0/attention/board`;
- an answered card is on the board and absent from `GET /api/1.0/attention`.

Each fails if either endpoint starts returning the other's population.


## Undelivered answers

An answered-but-undelivered card is an ordinary board card. The answered filter alone decides whether it shows: `hide=none` shows it, `hide=pending` and the default `hide=all` hide it (see `attention-item-flagging.md` § Two filters). The card carries the named waiting reason (`board.pending_delivery_reason`, falling back to `board.delivery_reason`) and, when the endpoint below accepts one, a Retry control. The header's delivery badge counts undelivered answers at every filter level. It lists answers still queued for another attempt (`retrying`) apart from those that are not (`lost`), each with the recorded answer. **Clear** closes one card as the corner X does; **Clear all older than 24 h** closes only lost cards. Nothing is cleared without a click.

The page treats a card as answered from the moment the answer request succeeds or returns `ALREADY_ANSWERED`, before any board read shows it (`frontend/src/cardState.ts`). A board read that began after that and still shows the card unanswered means it was reopened, and it becomes answerable again.

⚠️ 2026-12-22: a separate "ANSWERS AWAITING DELIVERY" section, shown at every filter level, was removed on the operator's decision: it repeated cards the filter already covers and took the space above the queue.

`POST /api/1.0/attention/<item-id>/retry-delivery` re-evaluates the session and its delivery targets and resets `next_attempt_at` to now when the previous attempt ended on a recoverable blocker and no receipt exists. It returns `200` with the updated item on success and `409` when the answer generation is superseded, a receipt (`delivered`/`accepted`) exists, `sent_unrecorded` is recorded, the answer expired, an operator hold is active, or the previous attempt ended on a non-recoverable blocker. It never re-posts the answer and never writes `answer`, `answered_at` or `decision`.
