# The approve-run state record and its evidence log

`attention-controller-approve-run` keeps one record per key between invocations.
This page names both files and, most importantly, the one thing a reader must not
do with them.

## The key

```
key = first 40 hex of sha256(cwd + "\x00" + cmd)
```

The key is derived from the command and its working directory, so the same
command in the same directory always maps to the same key — which is what lets a
retry resume the card it already posted rather than mint a twin.

## The record: `<state-dir>/<key>.json`

`state-dir` defaults to `~/.claude/state/command-approval` and honours
`APPROVE_RUN_STATE_DIR`.

The record holds the card the key currently cites (`item_id`), the payload, the
`used_at` stamp, a decline cooldown, and a `consumed` list of every payload the
helper has already executed.

It is **both state and evidence at once**, and that is the defect this page
exists to prevent a reader from tripping over.

## The evidence log: `<state-dir>/consumed/<key>.jsonl`

One JSON object per line, appended on every consumption and never rewritten:

```json
{"payload":"<fingerprint>","item_id":"<card>","used_at":"<RFC3339>"}
```

The guard (`refuseConsumedReRun`) checks the in-record `consumed` list first,
then this log. The log is what survives a cleared record.

## ⚠️ Do not clear the record to "force a fresh card"

Deleting `<key>.json` is the workaround that used to be handed around, and it
**destroys the only in-record proof that the key was consumed** — the `consumed`
list lives in that same file.

Clearing it is therefore not a neutral reset:

- A key whose record was cleared is **not** a key that never ran. The helper now
  refuses the re-run and says so, naming the evidence log, its `used_at` and its
  card id — precisely so the two states cannot be confused again.
- It must never be used as a **test recipe**. A test of the duplicate-card
  refusal needs a consumed key; deleting the record to make the test "fresh"
  deletes the thing under test.

To exercise the refusal in a test, point `APPROVE_RUN_STATE_DIR` at a temporary
directory and consume a throwaway key there — the evidence log is written under
the same root, so the test gets both the record and the evidence for free. See
`cmd/approve-run/consumed_evidence_test.go`.

To run an already-consumed command again deliberately, cite its answer:

```bash
attention-controller-approve-run --resume <item-id> --expect-option 'run it'
```

## When the cited card is gone

A record can outlive the card it cites: the store prunes, the record persists.
A record citing a card the store no longer holds is refused — never `FAILED: no
such item` — and the refusal names the recovery:

```
REFUSED: the state record for this command cites card <id>, which the attention
store no longer holds; nothing ran. ... To ask again, run from a different --cwd:
a different cwd is a fresh key and posts a fresh card. The record stays as the
guard's evidence; nothing ran
```

The key is `sha256(cwd + "\x00" + cmd)`, so a changed `--reason` is the same key
and does not post a fresh card; a different `--cwd` is a fresh key. The record
is kept as the guard's evidence — do not clear it. A record that shows the
payload already ran (`used_at` or a `consumed` entry) is refused as already
consumed instead, naming `-resume <id> -expect-option 'run it'`; a vanished
citation is never re-posted automatically.

Measured 2026-12-06: a worker cleared a record and re-ran the identical command.
The helper could not recognise the repeat, posted duplicate card `aed1f831…`, and
held 338 s past its 300 s deadline.

## The executor: answers that arrive after the helper's wait

A foreground helper waits `--wait` (default 300 s). When the operator answers
after the wait elapsed the helper has already exited `PENDING`, so nothing
would run the approved command. Two state fields close that gap:

- `helper_pid` is the helper process currently waiting on the key's card. It is
  written before the wait and cleared when the wait ends. The executor leaves a
  card alone while that pid is alive — the helper itself will run it.
- `pending_since` is stamped when a wait ends `PENDING`. It marks the card as
  one the helper gave up on, so the executor picks the answer up when it
  arrives.

`attention-controller-approve-run -executor` is the resident executor (launchd
job `com.github.bborbe.attention-approve-executor`, installed by
`make install-approve-executor`). It polls the store for answered
`command-approval:*` cards and advances each one state per pass, so the card's
board record (`delivery_status` / `delivery_outcome`) shows every state:

| state | written when |
|---|---|
| `approved` | the operator answered `run it`; the card is queued for the executor |
| `accepted` | the executor accepted the answered card |
| `executing` | the command starts |
| `completed` | the command exited; the reason carries its exit code |

A card answered after its `expires_at` is never run: the executor records
`expired` with the reason and leaves the card visible. A declined, hidden or
skipped card runs nothing. The consumed record (`used_at`, `consumed` list and
the evidence log) is written **before** the command runs, so a crash mid-run
leaves the card consumed: the next pass reconciles against the log instead of
running the command twice.
