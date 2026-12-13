---
status: approved
approved: "2026-12-12T22:19:40Z"
branch: dark-factory/ledger-identity-projection
---

## Summary

- `GET /api/1.0/session-ledger` answers the whole spawn ledger: **9 019 rows, 22 180 604 bytes** measured 2026-12-12, polled two to three times a second by every supervisor script and manager loop.
- The spawn-cap census is the largest consumer and needs six fields per row; it currently decodes all of them. One field, `result`, is **75.39 %** of the body on its own, and the six identity fields together are **9.48 %**.
- Add a `?fields=` query parameter that accepts exactly those six field names and returns the same row population with each row reduced to them. No `?fields=` means today's body, byte for byte.
- The projection is served from its own per-row fragment cache, so a read allocates nothing and a write re-encodes only the row it changed — the same shape the whole-array body already uses.
- A Prometheus counter records projected requests, so a client-side cache that skips requests is visible rather than silent.

## Problem

The ledger is append-only and every consumer downloads all of it. `pkg/session-ledger-store.go` already caches the marshalled whole-row bytes and streams them, so a read allocates nothing — but the body is still 22 MB on the wire and the caller still decodes it. For the census that decode is 98.14 % of its chain, and the chain is the daemon's largest single allocation source.

No claude-wrapper-side fix exists: the response carries no `ETag`, `Last-Modified` or `Content-Length`, so there is nothing to key a conditional GET or a version cache on, and a stale-tolerant cache is forbidden because a stale count authorises an over-spawn. The only remaining shape is server-side — a smaller response for callers that need fewer fields.

## Goal

The ledger endpoint offers an identity projection whose body is roughly a tenth of the whole array, returns the identical row population at the identical freshness, is served without a per-request re-marshal, and is observable: an operator can see from `/metrics` that the projection is being requested once per census run rather than served from a client cache.

## Non-goals

- **Not a count route.** The census is a four-source join (registry ∪ ledger ∪ heartbeats ∪ children); a server-side ledger count cannot see the join and would return a number the spawn cap must not admit on.
- **Not a delta or `?since=` route.** The population must be every row; a newest-N or changed-since route silently drops live sessions whose rows are old, which is the over-spawn this change exists to prevent.
- **Not a general field mask.** The accepted `?fields=` value is one canonical set. An arbitrary mask makes the fragment cache's key space unbounded and invites a per-request re-marshal.
- **Not a change to the whole-array body.** Absent or empty `?fields=` must stay byte-identical to today.
- **Not a change to the attention store, the board, or the cluster backend.** Only the session-ledger list route moves.

## Assumptions

- **No other consumer needs a smaller field set today.** The spawn-cap census is the only reader that has asked, and the six fields are exactly what `LedgerIdentity` declares. A second consumer later adds a second canonical set, not a general mask — which is why the cache holds one projection rather than a map.
- **The canonical set does not grow on its own.** Adding a seventh field is a spec change with its own cache entry, not a runtime possibility.
- **One projected fragment per row is bounded.** The ledger's row count is the fleet's own history (9 019 rows measured 2026-12-12), the same bound the whole-row fragment map already carries.
- **An empty ledger is a real answer.** Both URLs return `[]` for zero rows; `loaded` is distinct from `entries != nil` in the existing cache, and the projection keeps that distinction.

## Acceptance Criteria

- [ ] `make precommit` exits 0.
- [ ] **The projection returns the whole population, reduced** — evidence: a spec posts N rows (N ≥ 3, with distinct `session_id`, `role` and `mode`), requests `?fields=session_id,agent_id,role,mode,cwd,label`, and asserts the decoded array has **length N** and every element carries **exactly those six keys** and no other key; a second spec on an **empty store** asserts both URLs return `[]` (not `null`, not 404).
- [ ] **An unsupported `?fields=` value is refused, not reduced** — evidence: a spec requests `?fields=session_id,role` and `?fields=bogus`, asserts **400** for each, and asserts the response body names the accepted set (`session_id,agent_id,role,mode,cwd,label`). A third spec asserts the accepted set is order- and repetition-insensitive: `?fields=label,cwd,mode,role,agent_id,session_id` returns **200** with the same six keys.
- [ ] **No `?fields=` is byte-identical to today** — evidence: a spec asserts the body written by `ListJSON` and the body served for a request with no `fields` parameter are **equal byte slices**, and that `?fields=` (empty value) is also equal to it.
- [ ] **The projection is served without re-marshalling on a warm cache** — evidence: `go test -run TestSessionLedgerStore -bench BenchmarkLedgerIdentityList -benchmem` reports `0 B/op` and `0 allocs/op` for a projected read after the cache is warm; the benchmark is committed with the change. ⚠️ A non-zero `B/op` is a fail, not a note: it means the handler re-marshals rows and the allocation this change removes has moved onto this service.
- [ ] **A write is visible in the projection immediately** — evidence: a spec lists (warm cache), posts a new row, then requests the projection and asserts the new `session_id` is present with its posted `role` and `mode`; a second spec patches an existing row's `role` and asserts the projected value changes.
- [ ] **The projection request counter exists, is pre-initialised, and counts** — evidence: `curl -s http://127.0.0.1:18080/metrics | grep 'attention_session_ledger_projection_requests_total'` returns a series with value `0` on a freshly started instance (pre-initialised, not "no data"); a spec on a private registry asserts one projected request increments it by exactly 1 and a whole-array request increments it by 0.
- [ ] **`CHANGELOG.md` carries an `## Unreleased` bullet** — evidence: `awk '/^## /{s=$0} /identity projection/{print s}' CHANGELOG.md` prints `## Unreleased`, and `grep -c '^## Unreleased$' CHANGELOG.md` prints `1`.
- [ ] **Post-Deploy (Rung-3): the live Mac board serves a smaller projected body** — evidence: on the deployed build, the two curls return a projection/whole ratio **≤ 0.5**, with both sizes, the pid and the image path quoted.
  - `deploy_check:` `curl -s http://127.0.0.1:18080/ | grep -o 'commit <span class="bi-value">[^<]*'`
  - `deploy_target:` the short SHA of the merged commit

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `make precommit` — lint, gosec, license headers, `funlen` 80, tests.
- `make test` — the Ginkgo suite.
- `grep -n 'attention_session_ledger_projection_requests_total' pkg/boardmetrics/metrics.go` — returns ≥ 1.
- `grep -n 'SessionLedgerIdentityProjectionFields' pkg/session-ledger-projection.go` — returns ≥ 1.
- `go test ./pkg/... -run 'Projection|Identity' -count=1` — the new specs pass.
- `grep -c 'func (s \*sessionLedgerStore) ListJSONIdentity' pkg/session-ledger-store.go` — prints `1`.

### Operator-executable (runs on the host after merge, on the Mac)

- `curl -s -o /dev/null -w '%{size_download}' 'http://127.0.0.1:18080/api/1.0/session-ledger'` and the same with `?fields=session_id,agent_id,role,mode,cwd,label` — quote both sizes and the ratio; the projection must be ≤ 0.5 × the whole array.
- `curl -s '<projection URL>' | jq 'length'` and the same against the whole-array URL — the whole array must exceed the projection by 0–3 rows (append rate), never be smaller.
- `PID=$(launchctl print gui/$UID/com.bborbe.attention-controller | awk '/^\tpid = /{print $3; exit}'); lsof -p "$PID" | awk '$4=="txt"{print $NF}' | head -1` — quote the image path beside the sizes.
- `curl -s http://127.0.0.1:18080/metrics | grep 'attention_session_ledger_projection_requests_total'` — quote the value; scrape twice around a census window and difference it.

## Desired Behavior

1. `GET /api/1.0/session-ledger` with no query parameter returns exactly today's body.
2. `GET /api/1.0/session-ledger?fields=session_id,agent_id,role,mode,cwd,label` returns a JSON array of the same length as the whole array, each element an object whose keys are exactly those six.
3. The six names are accepted in any order and any repetition; any other name, or any subset, returns 400 whose message names the accepted set.
4. The projected body is produced from a per-row fragment cache that a write updates for the one row it changed and a cold read rebuilds once; a warm read allocates no body buffer and marshals no row.
5. Every projected request increments `attention_session_ledger_projection_requests_total{projection="identity"}`, which is registered pre-initialised at 0.
6. A write that lands between two projected reads is visible on the second read (generation-guarded, the same rule the whole-row cache uses).

## Constraints

- `ListJSON`'s output bytes must not change. The projected path is a sibling method, not a branch inside `ListJSON`.
- The counter label is a closed set (`identity`); no session id, no field list, no raw query string becomes a label.
- The cache holds exactly one projection. No map keyed by requested field strings.
- Errors use the repo's `{error: {code, message, details}}` shape via `libhttp.WrapWithCode`; no `fmt.Errorf`, no bare `return err`.
- No new dependency. The registry is the one `boardmetrics.NewMetrics` already receives.
- `sessionLedgerStore` is mocked with counterfeiter; the mock must be regenerated for the new interface method.

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| `?fields=` names an unknown field | 400 naming the accepted set; no rows served | caller corrects the value; the next request returns 200 with six keys, asserted by the AC3 spec |
| `?fields=` names a strict subset | 400 (same path as unknown) — never a silently reduced row | caller requests the full six; AC3's 400 spec covers it |
| Cold cache on the first projected request | one list + encode, then cached; the request still succeeds | none needed — the second request is the evidence: it must report `0 B/op` in the benchmark |
| A write lands during a projected list | generation guard discards the pre-write snapshot and the next read re-lists | none needed — AC5's write-visibility spec asserts the posted row appears on the next read |
| A row fails to marshal in the projection | the cache drops the projected fragments and the next read rebuilds; the request returns 500 with the wrapped error | re-request returns 200 once the row is encodable, which the rebuild makes observable |
| The counter is registered twice | `MustRegister` panics at startup | process never reaches `Listen`; `make test` constructs the metrics on a private registry and fails first |

## Security / Abuse Cases

- The projection is a **subset** of a body this endpoint already serves on the same listener; it discloses nothing new.
- The only unbounded dimension a caller could add is the `?fields=` value, and it is a closed set: no cache key, no metric label, no allocation is derived from arbitrary input. A caller sending random field lists gets 400s and cannot grow memory.
- The response is still unauthenticated on `127.0.0.1:18080`, exactly as today; this change does not widen the listener's exposure.

## Suggested Decomposition

Prompts should be generated in this order — each row is a single prompt with a clear scope.

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Projection type, field list and `?fields=` parser, with specs | 3 | 2, 3 | — |
| 2 | `ListJSONIdentity` + the projected fragment cache on `ledgerListCache`, with specs and the benchmark | 4, 6 | 5, 6 | prompt 1 (uses the type) |
| 3 | Handler wiring, 400 path, counter + `boardmetrics` registration, factory/main plumbing, mock regeneration | 1, 2, 5 | 1, 3, 4, 7 | prompts 1, 2 |
| 4 | `CHANGELOG.md` bullet | — | 8 | prompt 3 |

## Do-Nothing Option

The 22 MB body keeps being fetched two to three times a second and decoded by every consumer. The spawn-cap census stays the daemon's largest allocation chain, and the goal's per-run cost target cannot move, because no client-side change can cut a read whose size is decided by the server and whose response carries no validator.

## Related

- `docs/session-ledger.md` — the ledger's contract and why `session_id` is the only sound key.
- Vault task `0fde53e7-63c9-456e-a6dd-ee6dcd85f799` — the row this spec serves, with the measurements above.
- Measured 2026-12-12 on the live Mac service: 22 180 604 bytes / 9 019 rows; `result` 75.39 %; six identity fields 9.48 %.
