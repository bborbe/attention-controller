# Stage-Delta Records

The store keeps one small record per completed leg of a card's journey, so the
stage-delta histogram can be folded from those records instead of decoding every
history row on each scrape.

## Record

A record is a `StageDeltaObservation`:

| Field | Meaning |
|---|---|
| `pair_id` | which of the four deltas, in `docs/attention-item-timeline.md` order |
| `seconds` | the leg's duration, signed and unfloored |

The four ids are `pkg.StageDeltaAskedToCreated`, `StageDeltaCreatedToDisplayed`,
`StageDeltaDisplayedToAnswered` and `StageDeltaAnsweredToDelivered`.

## Bucket and key

The bucket is `attention-stage-delta-observations`. A record's key is
`<item_id>|<pair_id>`, so an item's records can be deleted from the item id
alone, without a scan.

## When a record is written

A record is written in the **same transaction** as the write that completes the
leg:

| Leg | Completes at |
|---|---|
| asked→created | the item's creation (`Push`) |
| created→displayed | the first `displayed_at` write (`MarkSeen`) |
| displayed→answered | the answer (`Answer`) |
| answered→delivered | the first delivered attempt (`RecordAttempt`) |

A write that does not complete a leg writes nothing: a redundant carrier after a
settled delivery is not a new delivery.

## Reconciliation

A record is a snapshot of two instants, and the item can move them after the
record is written. Every write compares the item with its stored previous value
and brings the records in line:

- a duplicate-suppressed push rewrites `created_at` (and `asked_at`), so the two
  creation-dependent records are rewritten with the new values;
- a reopen clears `answered_at`, so the displayed→answered record and any
  answered→delivered record are **removed**;
- a changed `answered_at` invalidates the answered→delivered record, which the
  next delivered attempt rewrites.

Without that reconciliation the fold would report legs the read-time collector no
longer saw.

## Removal

`removeItem` deletes an item's records in the same transaction that deletes the
item and its history entry, so the record population is exactly the history
population. Without that coupling an append-only bucket would outlive the rows
the collector counts and grow without bound.

## Backfill

A store that predates the bucket is filled once, on the first read, from the
history index and the delivery attempts. The history index is built first if it
is absent or unbuilt, exactly as the history read does — walking a missing index
would fill nothing and then pin an empty series.

The whole fill is ONE transaction that also writes the marker key — the literal
`!` in the same bucket (`stageDeltaObservationsMarkerKey`) — so an interrupted
fill rolls back entirely: no records, no marker, and the next read redoes it. The trigger is the marker, never "the bucket is empty":
a bucket emptied by anything else would otherwise never be refilled. The records
are idempotent on their key, so a refill overwrites rather than duplicates.

The walk applies the history read's own narrowing — an expired OPEN item
contributes nothing — so the filled population is the population the collector
reports.

## Reading

`StageDeltaObservationsEach` walks the records; the collector folds them into the
four histograms. No history row is decoded on that path.

The one item read is the OPEN index, used to skip an expired OPEN item exactly as
the history walk does: a record outlives the transition that wrote it, so an open
card can pass its deadline before a Read prunes it, and counting its legs would
make the series differ from the one the history read produced.
