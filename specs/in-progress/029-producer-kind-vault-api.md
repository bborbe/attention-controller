---
status: approved
approved: "2026-12-17T18:00:00Z"
branch: fix/attention-ask-producer-kind-vault-api
---

## Summary

- `attention-ask post` resolves a card's `producer_kind` by asking whether a goal or topic page stamps the producer session as its manager (`claude_session_id:`).
- Today that lookup walks every vault under `OBSIDIAN_DIR`, `os.ReadDir`s `24 Goals`/`23 Goals`/`23 Topics`, opens each page and regex-parses the frontmatter — the last direct vault-page reader in `attention-controller`.
- The same data is already projected by vault-api's `GET /api/v1/goals` and `GET /api/v1/topics` (`claude_session_id`, `vault`), so the lookup becomes two list calls scoped to the vaults under the obsidian root.
- Behaviour is unchanged: a matching stamp resolves `manager`; a differing or absent stamp, or an unreachable vault-api, resolves `session`.

## Problem

`cmd/attention-ask/post_producer_kind.go` reads `24 Goals/*.md` and `23 Topics/*.md` from disk directly (`os.ReadDir` at `:131`/`:158`, `os.Open` at `:191`, `claude_session_id:` regex at `:46`). It is a short-lived CLI process, so the daemon-pid `fs_usage` trace that proved the daemon's conversion did not see it — the repo still opens vault pages outside tests, violating the goal's SC4 ("zero direct frontmatter parsing ... outside tests").

## Goal

`attention-ask post` resolves the goal/topic manager stamp through vault-api, and no non-test Go file in the repo opens a goal or topic page from disk.

## Non-goals

- The daemon-side readers and the `claude-wrapper` read path.
- Changing the ledger-role lookup or the resolution order (declared kind → ledger role → page stamp).

## Acceptance Criteria

- [ ] `git grep -nE 'os\.(ReadDir|Open|Stat)\(' cmd/attention-ask/post_producer_kind.go` returns nothing.
- [ ] A spec against a vault-api fake asserts both directions: a goal page and a topic page whose `claude_session_id` matches the session resolve `manager`; a page whose stamp differs resolves `session`.
- [ ] The built `attention-ask post` against the live vault-api resolves a stamped session as `producer_kind: manager` and an unstamped session as `session`, matching the pre-change binary.
- [ ] `make precommit` exits 0.

## Verification

- `make precommit`
- `go test ./cmd/attention-ask/... -count=1`
- `git grep -nE 'os\.(ReadDir|Open|Stat)\(' cmd/attention-ask/post_producer_kind.go` — no output.

## Desired Behavior

1. `pageDeclaresManager(sessionID)` lists the vaults under the obsidian root via vault-api (`ListVaults` + `vaultsUnderRoot`), then reads `ListGoals` and `ListTopics`, and returns true when any item in an allowed vault carries a `claude_session_id` matching the session (case-insensitive).
2. A vault not under the obsidian root does not count.
3. Any vault-api failure returns false, so `producerKindFor` falls back to `session` (fail-open, unchanged).
4. No page file is opened and no frontmatter is parsed by the CLI.

## Constraints

- The resolution order (declared kind → ledger role → page stamp) and the fail-open answer (`session`) do not change.
- The lookup is bounded by a 3 s timeout so a wedged vault-api does not stall a producer mid-turn.

## Failure Modes

| Trigger | Expected behaviour | Recovery |
|---|---|---|
| vault-api unreachable / 5xx | `pageDeclaresManager` returns false; kind resolves `session` | next post retries |
| vault-api lists a vault outside `OBSIDIAN_DIR` | its stamps are ignored | none needed |
| no goal/topic page stamps the session | kind resolves `session` | none needed |

## Do-Nothing Option

The CLI keeps opening vault pages directly and the goal's SC4 ("zero direct frontmatter parsing ... outside tests") stays violated.
