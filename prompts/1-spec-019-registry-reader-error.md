---
spec: ["019-who-needs-me-data-endpoint"]
status: draft
created: "2026-12-02T00:00:00Z"
---

# Make the session-registry reader report a failed read

<summary>
- The one session-registry reader can now tell its callers whether the read succeeded.
- A caller can distinguish "no sessions registered" from "the registry could not be read".
- Existing readers keep their behavior: an unreadable registry still resolves no name.
- The provenance resolver and the worker-coverage check are updated to the new shape.
- The who-needs-me reader consumes the same error to report a per-source status.
- A test proves an unreadable directory returns an error instead of a silent empty result.
- No second directory walk and no second registry reader are introduced.
- `make precommit` passes.
</summary>

<objective>
Extend `readSessionNames` in `pkg/session-registry-reader.go` to return `(map[string]sessionName, error)` and update every call site, so the who-needs-me feed can set `sources.registry: "failed"` without adding a second registry reader.
</objective>

<context>
Read before changing anything:

- `pkg/session-registry-reader.go` — the whole file. Today `readSessionNames` returns only `map[string]sessionName` and delegates to `readSessionNamesWithError`; `readSessionRegistryEntries` performs the one directory walk and already returns `(entries, error)`.
- `pkg/provenance.go` — `sessionNames` (the resolver's call site) and `sessionName` (`Name`, `Source`). Its fail-open rendering must not change.
- `pkg/session-liveness-checker.go` — `sessionRegistryEntry` (`SessionID`, `Name`, `NameSource`, `Status`) is the on-disk JSON shape.
- `pkg/worker-coverage-parity_internal_test.go` — the env-gated parity spec calls `readSessionNames` and assigns one return value; it must compile with two.
- `pkg/who-needs-me.go` — `hostSnapshot` calls `readSessionNamesWithError` today. If this file exists in the baseline, update its call in this prompt; otherwise prompt `2-spec-019-who-needs-me-reader.md` creates it and will call the two-value `readSessionNames`.
- `pkg/pkg_suite_test.go` — the existing Ginkgo suite; do not add a second `RunSpecs`.
- The spec `specs/in-progress/019-who-needs-me-data-endpoint.md`, especially AC5 and the `readSessionNames` constraint.

Reference docs (in-container paths):

- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-patterns.md`
- `docs/dod.md`

<!-- Open question for the reviewer: the merged tree carries both `readSessionNames` (fail-open) and `readSessionNamesWithError` (shared walk). This prompt follows the spec constraint literally — fold the error into `readSessionNames`, delete the helper, keep `readSessionRegistryEntries` as the only walk. If the reviewer prefers to keep the two-function shape, skip requirement 2 and the `readSessionNamesWithError` grep in `<verification>`. -->
</context>

<requirements>
1. In `pkg/session-registry-reader.go`, make `readSessionNames` the error-returning reader:

   ```go
   func readSessionNames(ctx context.Context, sessionsDir string) (map[string]sessionName, error)
   ```

   Move the body of the current `readSessionNamesWithError` into it. `readSessionRegistryEntries` stays the one directory walk; do not add a second walk or a second reader.

   Behavior:
   - An empty `sessionsDir` returns an empty map and `nil` error (the entry walk already does this).
   - An `os.ReadDir` failure returns the empty map and the wrapped `read session registry failed` error produced by `readSessionRegistryEntries`.
   - Cancellation during the scan returns the names read so far plus the wrapped `session registry scan cancelled` error.
   - A per-entry read or JSON parse failure is still skipped, not an error: one corrupt entry must not turn the whole registry into a failed read.
   - Keep the existing `glog.V(...)` lines at their current verbosity.

2. Delete `readSessionNamesWithError`. There must be exactly one exported-to-package registry reader (`readSessionNames`) over one walk (`readSessionRegistryEntries`).

3. Update `pkg/provenance.go`'s `sessionNames` to the two-value form while preserving its fail-open contract:

   ```go
   func (r *provenanceResolver) sessionNames(ctx context.Context) map[string]sessionName {
       names, _ := readSessionNames(ctx, r.sessionsDir)
       // Fail open: a failed registry resolves no name. The reader already logs
       // the failure at V(2), so this call only keeps the partial map.
       return names
   }
   ```

4. Update `pkg/worker-coverage-parity_internal_test.go` to compile with two values:

   ```go
   names, err := readSessionNames(ctx, sessionsDir)
   Expect(err).To(BeNil())
   ```

   The spec is skipped unless `ATTENTION_COVERAGE_PARITY=1`, but it must compile and pass `go vet`.

5. Update `pkg/who-needs-me.go`'s `hostSnapshot` to call `readSessionNames(ctx, r.sessionsDir)` (two values) and set `sources.Registry = sourceFailed` when the error is non-nil, keeping the returned partial map. If `pkg/who-needs-me.go` does not exist yet, skip this step; prompt 2 will create it against the new signature.

6. Run `grep -rn 'readSessionNames' pkg/` and update every remaining call site. `readSessionNamesWithError` must no longer be referenced.

7. Add `pkg/session-registry-reader_internal_test.go` (`package pkg`) with Ginkgo/Gomega specs:
   - A temp directory holding one `<session-id>.json` with `{"sessionId":"<id>","name":"<name>","nameSource":"user"}` returns that entry and a `nil` error.
   - An empty directory returns an empty map and a `nil` error.
   - Pointing `sessionsDir` at a regular file written with `os.WriteFile` makes `os.ReadDir` fail with `ENOTDIR`; the call returns a non-nil error and an empty map. This is the failure AC5's registry status depends on.

   The `pkg` package already has a Ginkgo suite; do not add a second `RunSpecs`.

8. Before finishing, re-run `<verification>` and walk every requirement above against the change.
</requirements>

<constraints>
- This is the only registry reader; do not add a second one or a second directory walk.
- Existing behavior is preserved: a failed read still resolves no name for the provenance resolver and the worker-coverage check.
- Error handling follows `github.com/bborbe/errors` patterns (`errors.Wrap`), not bare `fmt.Errorf`.
- Never call `time.Now()`; this prompt introduces no clock use.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- `make precommit` must pass.
</constraints>

<verification>
- `ROOTDIR=/workspace make test` — passes, including the new registry-reader specs.
- `ROOTDIR=/workspace make precommit` — exits 0.
- `grep -n 'func readSessionNames(ctx context.Context, sessionsDir string) (map' pkg/session-registry-reader.go` — prints the two-value signature.
- `! grep -rq 'readSessionNamesWithError' pkg/` — exits 0 (no references remain).
- `test -f pkg/session-registry-reader_internal_test.go` — exits 0.
</verification>
