# Automatic compaction

When a session's context crosses the threshold, the controller compacts it itself. No operator card is raised on a crossing: the compact trio (`/vault-cli:prepare-compact`, `/compact`, `/vault-cli:post-compact`) is typed into the session by the compact job, three separate messages in that order.

## The threshold

`ContextCrossingTokens` is **500,000 tokens**, read from the statusline's `total_input_tokens`. It is an absolute count, not a percentage: a 200k-window session at 90 % (180k) must not be compacted while a 1M-window session at 50 % (500k) must. A zero reading is "nothing measured yet", never a drop.

A crossing is detected only for a **live** session. A dead session's last state file can sit above the threshold indefinitely, so file presence alone raises nothing.

## The three states that delay a compaction

The sequence advances only when the session is idle and reachable. It is left alone and tried again on a later tick when any of these holds:

1. **Busy** — the session transcript was written within the quiet window (`CompactTrioQuiet`, 90 s). The signal is the transcript's mtime, not the registry's `status`: the registry reads `busy` for a session merely holding a background shell, so a shell-holder could never be compacted.
2. **An open question** — the session's live session record names an open question (`question.kind` is not `none`). A stale or absent record does not block; a record read error does, so the controller never types into a session parked on a prompt.
3. **Text in the input line** — the pane's composer is not empty. Typing would submit the operator's half-typed input.

A fourth wait applies to the last command only: `post-compact` is gated on a NEW compaction boundary in the transcript, so it is not typed until `/compact` has actually compacted. A busy or blocked step is bounded by the idle ceiling (`CompactTrioIdleCeiling`, 180 s, restarted at most `CompactTrioRestarts` = 3 times while nothing has been sent) and by the boundary ceiling after `/compact` (`CompactTrioBoundaryCeiling`, 600 s). Once `/compact` has been sent the sequence never restarts.

## At most once per crossing

A crossing is recorded in the **auto-compact book** (`auto-compact-book.json` under the attention state dir), one entry per session: `pending` → `running` → `delivered` or `failed`. `running` is persisted immediately before the first command is sent; `delivered` is written when the third command is sent; `failed` is terminal for the crossing. The book is persisted, so a controller restart reads it and never re-runs a delivered or failed crossing; a `running` entry found with no in-progress sequence (a restart mid-sequence) is not re-run from step 0 — it is marked `failed` and reported as the failure card below.

A real sub-threshold reading ends the crossing and clears the entry, letting the next crossing start fresh — **except a `running` entry**, which is kept: the token drop below the threshold is the compaction's own result, and clearing it mid-sequence would lose `post-compact`. The sequence settles it to `delivered`/`failed`; the next sub-threshold reading clears it then. A `failed` entry whose failure card has not been pushed yet is kept for the same reason — a failure after `/compact` would otherwise clear the entry before the retried push lands; once notified, the next sub-threshold reading clears it. The crossing book (`context-crossing-book.json`) keeps its own one-entry-per-crossing guard, so a session that stays above the threshold is enqueued once.

Each crossing carries a persisted generation, and the auto sequence's carrier key includes it (`auto:<session>:<generation>`): a leftover submit-intent from an earlier failed crossing can never make a later crossing's first command read as already delivered. The card/auto overlap guard is two-way: an auto target is skipped in a pass where an approved compact card already drives the same session, and an approved card whose session is owned by a running or delivered auto sequence is settled delivered instead of starting a second trio — the two paths cannot compact one session twice. A `running` entry left by a previous process still owns the session: the card starts no second trio, and the interrupted entry is failed and reported. A `pending` entry that was only probed (its gate closed, nothing sent) owns nothing: the card's trio runs and settles the pending entry when it ends. When a card sends its first command for a session with a pending auto entry, it claims the entry as `running` first: the card's own `/compact` drops the token count below the threshold, and a sub-threshold re-arm would otherwise clear the pending entry mid-card-sequence and drop the failure card a later card failure must raise. A failed entry whose failure notifier is not wired is marked notified instead of staying unnotified forever. A failed book save rolls the in-memory change back, so the next call retries the write instead of short-circuiting on an already-mutated map. A sequence whose durable settlement write fails is not finished in memory: the next tick retries the settlement (a delivered sequence is not re-sent; a pending or interrupted entry is settled again) instead of leaving the entry wedged in the book.

## Who gets the failure card

When automatic compaction fails — the sequence gives up at a ceiling, abandons after its restarts, or the session cannot be reached (`no-pane` / `refuse`) — the entry is marked `failed` and **one** card is pushed with dedup key `compact-failed:<session>` and class `ack`. The card push is retried on later ticks until it succeeds (the entry stays `failed` with `notified: false` in the book until the push lands); the store's dedup key collapses a repeat push while the earlier card is open, so a retry never mints a second card. An approved card whose session is owned by an in-flight or delivered auto sequence is settled delivered instead of starting a second trio, and a pending auto entry whose crossing's card already durably ended is settled without running the trio — scoped to the crossing by the attempt time (a settled card from an earlier crossing, still on the board, never settles a later crossing's entry; a failed card settles the entry failed, not delivered). A card-driven failure leaves the entry unnotified, so the failure card below is raised like any automatic-compaction failure, and a card's delivery settles the pending auto entry before the card is closed — a failed book write keeps the card open so the next tick retries the settlement instead of leaving a pending entry that could compact the session a second time.

- The card goes to **the manager that owns the session** when one is live: the manager session stamped on the goal page of the session's task goal, else the manager stamped on the topic page that declares that goal. The store's ownership target routes the card to that manager's tier.
- The card is pushed **operator-only** (`operator_only: true`) only when no owning manager is live.

The dedup key does not start with `compact:`, so a failure card is not counted by the operator-answered compact-notice census.
