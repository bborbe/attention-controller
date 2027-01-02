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
helper has already executed. `bound_version` is the version the cited card is
bound to, and `version_stopped` records the reason of the last start a moved
version stopped.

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

## The bound version

Every card the helper posts names the code version the command is bound to, on
a `version:` line under the `cwd:` line:

```
version: git <40-hex commit> clean
version: git <40-hex commit> dirty <16-hex state>
version: remote <repo> <ref> <40-hex commit> [path]
version: none
```

- `git` is the cwd checkout's `HEAD` commit. `dirty` is a fingerprint of the
  modified tracked files (`git status --porcelain --untracked-files=no` plus the
  `git diff HEAD --binary` content), so a later edit to an already-modified
  tracked file is a moved version too. `clean` means no modified tracked file.
- `remote` is a caller-named version (`-version-repo`, `-version-ref`, optional
  `-version-path`): the ref is resolved with `git ls-remote` when the card is
  posted and the card names the commit it resolved to. Use it when the command
  runs code outside the cwd, e.g. `k8s-apply-publish.sh prod <component>`, whose
  k8s-apply service clones `bborbe/nuke` master, so the version that matters is
  the remote ref, not the cwd's HEAD. Repo, ref and path are whitespace-escaped
  on the line (`%20` etc.) so a local repo path with a space round-trips. A
  credential-bearing repo URL is refused before the card is posted: any URL
  userinfo except an ssh username-only URL (`ssh://git@host/repo`), a URL with a
  query string or fragment, and a URL-shaped value that does not parse. So no
  credential reaches the card payload, the state record or the stop reason; as
  defence in depth the stop reason and the `ls-remote` error text also have the
  raw repo replaced by its redacted form. `git ls-remote` runs after `--` and
  rejects option-like and `<helper>::` repos. Each probe is bounded by a 20 s
  timeout plus a 2 s WaitDelay, with `GIT_TERMINAL_PROMPT=0` and ssh
  `BatchMode=yes`.
- `none` says the cwd is not a git checkout, so no version is bound. Any other
  git probe error fails the bind (the card is not posted) instead of reading as
  `none`. The version line is read from the LAST line of the payload only, so
  command text carrying a `version:` line cannot shadow the binding.

The check runs just before the card is consumed in the helper and just before
the claim in the executor: the bound version is re-resolved and compared with
the one on the card. The consumption/claim write (and the helper's store round
trip) still sit between the check and the command's start, so a change in that
window is not caught. When it differs — or the current version cannot be
resolved — nothing runs and the worker gets a distinct result:

```
VERSION MOVED: <item-id> -- the card is bound to <old>, but the code is now <new>; nothing ran
VERSION UNRESOLVED: <item-id> -- ...
```

Both exit 7 (`exitVersionMoved`). The card record gets a `failed` attempt under
`approve-run:client` from the helper, or under `approve-run:executor` with the
terminal state `version_moved` from the executor; the reason names the old and
the new version. On `VERSION MOVED` both clear the record's `item_id` (and its
`used_at` / `payload`) when the record still cites the stopped card, so the next
run posts a fresh card bound to the new version; a newer card's citation is
left untouched. On `VERSION UNRESOLVED` the citation stays in place, because the
next payload would be identical and re-posting it would be a redundant re-raise
the store suppresses. A card with no `version:` line (posted before this
binding existed) binds no version and runs as before.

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

- a waiting helper holds an exclusive `flock` on `<key>.helper.lock` for the
  life of its wait (taken before it posts the card and released when the wait
  ends). The kernel releases the lock when the helper exits — including on a
  crash — so a stale `helper_pid` later reused by another process cannot make
  the executor wait forever. The executor leaves a card alone while that lock is
  held — the helper itself will run it.
- `helper_pid` is the helper process recorded for diagnostics on every wait
  path (a fresh `-cmd`, a resumed record, and a `-resume` citation — the
  citation's key is derived from the card payload when no record exists yet).
- `pending_since` is stamped when a wait ends `PENDING`. It marks the card as
  one the helper gave up on; the executor picks the answer up when it arrives,
  and the `approved` reason names the stamp.

Every write to `<key>.json` is a load-modify-save under an exclusive `flock` on
`<key>.lock` through a unique temp file, so the helper and the resident
executor — two OS processes — never lose each other's fields (`helper_pid`,
`used_at`, `consumed`, `exec_states`). The helper takes the helper lock BEFORE
it posts the card, so an answer that lands the instant the post is accepted
cannot race the helper.

`attention-controller-approve-run -executor` is the resident executor (launchd
job `com.github.bborbe.attention-approve-executor`, installed by
`make install-approve-executor`). It polls the store for answered
`command-approval:*` cards and advances each one state per pass, recording the
matching delivery outcome on the card's board record (`delivery_status` /
`delivery_outcome`):

| internal state | board outcome | written when |
|---|---|---|
| `approved` | `approved` | the operator answered `run it`; the card is queued for the executor |
| `accepted` | `accepted` | the executor accepted the answered card |
| `executing` | `executing` | the claim owner records it AFTER winning the claim and BEFORE the command starts; fail-closed — a store error or superseded answer releases the claim and stops the run |
| `completed` | `completed` | the command exited; the reason carries its exit code |
| `completed` | `failed` | the command could not be started (reason names the error) |
| `expired` | `expired` | the answer arrived after the card's `expires_at`; nothing ran |
| `refused` | `failed` | the shared `approveChecks` refused the card (attribution, payload, cwd, secret-print guard); nothing ran |
| `interrupted` | `failed` | the card was claimed (consumed written) and the process died before the exit record: it is not re-run and the board records `failed`, never `completed`; the reason says whether the evidence log shows the command started (`interrupted after the command started…`) or not (`interrupted before the command started; nothing ran`) |
| `version_moved` | `failed` | the code version moved after the card was asked (or the current version could not be resolved); nothing ran and the card is not retried |

A losing executor (another path already consumed the card, or a helper still
holds the helper lock) writes NOTHING to the board, so it can never overwrite a
winner's terminal outcome with a non-terminal `executing`. A refused executing
receipt releases the claim (`used_at` cleared when it is the claim's own stamp).
The claim owner holds `<key>.<item>.exec.lock` for the duration of the run; a
pass that sees `executing` + consumed reconciles the card to `interrupted` only
when that lock is not held (the owner died), so a second executor never
misreconciles a running command. The executor saves its local lifecycle state
even when a board record fails, so a completed command is never reconciled to
`interrupted`; the refused board outcome is parked in `pending_record` (bound to
the answer it was parked for, never the card's current answer) and retried on
the next pass until it lands — a re-answered card makes the store refuse the old
retry as superseded and the parked record is dropped. The helper-lock probe
fails closed on any unexpected error (only a missing lock file reads as no
helper waiting), and crash reconciliation treats a failed delivery-report read
as unknown and does not overwrite the board.

The helper treats `PENDING` as a state of its wait, never as an exit code: a
command that exits 4 does not stamp `pending_since`. `make
install-approve-executor` resolves the binary from the local install
(`~/.local/bin`) or the brew-cask locations (`brew --prefix/bin`,
`/opt/homebrew/bin`, `/usr/local/bin`), so it works on a brew-cask-only
machine.

The helper fails closed on the same guards: it refuses to post or resume when
it cannot take the key's helper lock (another helper is already waiting), and
before running an approved card it refuses when the card is already consumed
(the executor may have run it while the helper waited or was resumed). It writes
the board receipt (`approve-run:client` delivered) BEFORE its local consumed
proof (`used_at`/`consumed`/evidence), so a failed or superseded receipt leaves
the card unconsumed and re-runnable instead of stuck.

An approved card whose payload carries no readable command or cwd gets a
terminal `failed` record once (never held forever). An answer at or after
`expires_at` is expired (the same boundary as the store's `isExpired`). The
executor tracks the `answered_at` each lifecycle state belongs to: a re-answered
card starts a fresh lifecycle instead of inheriting a terminal state. On the
board, a command-approval card keeps the undeliverable marker for an
executor-recorded `failed` outcome but not for `never_attempted`.

The lifecycle state is kept per card (`exec_states` maps item id → state), not
one slot per key: two answered cards for the same command each advance on their
own and both run exactly once. The consumed list holds one entry per
(payload, card), so each card keeps its own consumed proof.

A card answered after its `expires_at` is never run: the executor records
`expired` with the reason and leaves the card visible. A declined, hidden or
skipped card runs nothing. Before running, the executor re-reads the card from
the store and refuses to run if its answer was reopened (cleared), re-answered
with another option, or answered at a different time since the list snapshot.
The consumed record (`used_at`, `consumed` list and the evidence log) is written
**before** the command runs, so a crash mid-run leaves the card consumed: the
next pass reconciles an `executing` card that has a consumed record to
`interrupted` (board `failed`, reason says it was not re-run) instead of
running the command twice. A card left in `executing` with no consumed record
cannot be written by the claim; if present (e.g. a hand-edited record) the
command never started and runs.

The attention watcher skips command-approval cards as pane deliveries and owns
their hold bound: it settles a card whose report's effective OUTCOME is terminal
from a consumer's own carrier — `delivered` under `approve-run:client` from the
helper, `completed` / `failed` / `expired` under `approve-run:executor` from
the executor, or `declined` under `approve-run:watcher` — and a declined /
hidden / skipped answer at once (it records `declined` under
`approve-run:watcher` BEFORE settling, so the card does not read
`never_attempted` and the lost-answer metric does not count it; `SettleAnswer`
leaves `answer_delivery` empty for command-approval cards, which are never
delivered into a session); an approved
answer no consumer has recorded yet stays held on the board (never marked
undeliverable, never reopened), so the answer waits for the executor instead of
being cleared. The check reads the report's `outcome` field, never the derived
`status`, because status can be overridden from the card's shape (a
`not_deliverable` card reads not_deliverable whatever its outcome). A `failed`
attempt from another carrier never settles it. The board does not paint a
command-approval card with the undeliverable failure marker for a
`never_attempted` status: no watcher arm delivers these cards, so that status is
their normal state until a consumer records an outcome.

The executor claims a card atomically: under the key's lock it re-checks the
consumed record and the live-helper gate, then writes `executing`, `used_at`
and the consumed entry together before the command runs, so the check and the
write cannot interleave with the helper or a second executor process.
