# Release Process

How a change reaches a `vX.Y.Z` tag in this repo, and the gate that stands between a pull request and that tag.

## The release is a side effect of the merge

`.maintainer.yaml` sets `release.autoRelease: true`. When a commit lands on `master` carrying a non-empty `## Unreleased` section in `CHANGELOG.md`, the `github-release` watcher emits a release task and `github-releaser-agent` rewrites `## Unreleased` → `## vX.Y.Z`, commits, tags and pushes. The tag and the Release object are the bot's; attaching the signed assets is one local step (below).

That is the whole reason the gate sits at the pull request: **the merge is the last moment a person is involved.** Anything not checked before the merge is not checked at all.

## Attaching the signed assets — a local step

All four Darwin binaries are signed with the `bborbe local codesign` certificate from this Mac's login keychain, so that a `brew upgrade --cask` installs bytes whose designated requirement is still `identifier "de.bborbe.attention-controller" and certificate leaf = H"…"` — the thing TCC matches — instead of a `cdhash` that changes with every build. This repo is public, so the signing key is never a GitHub secret and there is no CI release job: `.github/workflows/release.yml` is deleted.

After the bot has published the tag and the Release, on the Mac that holds the key and on the tagged commit:

```bash
make release         # goreleaser release --clean: signs, uploads assets, pushes the cask
make release-check   # goreleaser release --snapshot --clean: builds and signs, publishes nothing
```

`scripts/release.sh` refuses before any build starts when the identity is absent from the login keychain or when `HEAD` is not tagged, so a release can never publish unsigned bytes. It takes both `GITHUB_TOKEN` and `HOMEBREW_TAP_TOKEN` from `gh auth token` — no second credential is stored. Signing happens in `scripts/sign-darwin.sh`, wired as a build hook on each of the four build entries, so the archive, `checksums.txt` and the cask `sha256` all describe the signed bytes. Each binary carries its own identifier (`de.bborbe.attention-controller`, `-approve-run`, `-permission-answer-hook`, `attention-log-event`); a shared one would let a grant on the board match its clients.

The cask's postflight still strips `com.apple.quarantine`: the binaries are signed but not notarized (no paid Apple Developer Program membership), so a quarantined copy would otherwise be blocked by Gatekeeper. Re-signing the installed Caskroom copy after install remains forbidden — the signature must come from the artifact.


Do not rename `## Unreleased` → `## vX.Y.Z`, do not create a local tag, and do not push a release commit — the bot owns the release commit, and a local copy of it races the bot for the same version number.

## Verifying a release

`make release` reports success as soon as goreleaser exits, which is not the same as the release being complete. Check three things, in this order:

```bash
gh release view <tag> -R bborbe/attention-controller --json assets --jq '.assets[].name'
grep -m1 'version "' /opt/homebrew/Library/Taps/bborbe/homebrew-tap/Casks/attention-controller.rb
brew update && brew list --cask --versions attention-controller
```

1. **The assets are attached.** The tag must carry `checksums.txt` and all four archives (`attention-controller_{darwin,linux}_{amd64,arm64}.tar.gz`), each holding all four binaries. A tag with no assets is the normal state between the bot's cut and `make release` — it means the local run has not happened yet, not that it failed.
2. **The tap cask moved.** `make release` pushes `Casks/attention-controller.rb` to `bborbe/homebrew-tap`; the push prints `remote: Bypassed rule violations … Changes must be made through a pull request.` because the tap's `master` carries a `pull_request` ruleset and the bot bypasses it — that is the established path, not a failure. Confirm the cask's `version` matches the tag.
3. **`brew update` before `brew upgrade --cask`.** The tap clone `brew` reads only advances on `brew update`; without it `brew upgrade --cask attention-controller` reports "already up to date" and installs nothing, which reads as a failed release.

Then confirm all four installed binaries are the signed ones:

```bash
for b in attention-controller attention-controller-approve-run \
         attention-controller-permission-answer-hook attention-log-event; do
  codesign -d -r- "$(brew --prefix)/bin/$b"
done
# each prints: designated => identifier "de.bborbe.<binary>" and certificate leaf = H"…"
```

A `cdhash` on any of them means an unsigned release was installed — check that the tag you released contains the signing change, not just that it is newer.

## The release gate: run `make e2e` before you merge

`make precommit` is necessary but not sufficient. It runs format, lint, unit tests and the licence check; it does **not** run the browser suite, and it cannot catch the class of defect this repo keeps producing — post-load behaviour in a real browser, where a toggle disappears, hide defaults the wrong way, or a submit button sends the wrong answer shape.

The rule: **run `make e2e` and get a green suite before you open a pull request for merge.** The suite is the only thing between your branch and a tag.

```bash
make e2e
```

`make e2e` installs the Playwright Chromium build, then runs `go test -mod=mod -tags e2e -count=1 -timeout 15m ./e2e/`. The suite builds its own binary, serves it on a random port against a temp `DATADIR` and a temp session registry, and stubs the tts endpoint. It never contacts the launchd service on `:18080` — see [[Never Drive a Verification Browser Against the Live Board]] for why that matters, and for the fixture rules (temp datadir, a port other than `18080`, `-sessions-dir`) to follow if you run the suite by hand.

The scenarios in `scenarios/` describe the cases the suite asserts:

- `scenarios/001-board-browser-cases.md` — the board's post-load behaviour
- `scenarios/002-board-answer-shapes.md` — what each answer shape stores

## When the suite is red

**A red suite stops the merge.** Fix the regression, rerun, and merge only when the suite is green. "I will fix it in a follow-up" is not a merge reason: the merge cuts the tag, and the tag is what ships.

If a spec was **already red on `master` before your change**, name it in the pull request body — the spec name and the evidence that it fails without your diff. A pre-existing failure you name is a known defect; one you stay quiet about is a green suite that isn't.

As of 2026-11-12 `master` carries no known pre-existing failure — the long-standing session-kind one was a stale expectation and was corrected that day. If you find one, name it here with its date so the next person inherits the fact rather than rediscovering it.

## Reading the spec count

`make e2e` prints no Ginkgo summary — the `e2e` target runs without `-v`, and `go test` discards a passing package's stdout. So a count assertion is read from the verbose command instead:

```bash
go test -mod=mod -tags e2e -count=1 -v ./e2e/
```

That command's `Ran N of N Specs` line is the number to compare against `scenarios/001` and `scenarios/002`. Do not read the count off `make e2e`, and do not increment a total by hand — re-derive it from the suite's own line.

## Shipping

1. Run `make e2e` — green.
2. Add a `## Unreleased` bullet to `CHANGELOG.md` describing the change for a reader, not the commit log. Without the bullet the watcher emits no release task and no tag is cut.
3. Open the pull request, get bot review, merge on green.
4. Confirm the tag contains the merge: `git fetch --tags && git tag --contains <merge-sha>`.
5. Confirm it is on `master`, not only on your branch: `git describe --tags --abbrev=0`.

## See also

- `docs/dod.md` — the general definition of done
- `scenarios/001-board-browser-cases.md`, `scenarios/002-board-answer-shapes.md` — the cases the gate runs
- `.maintainer.yaml` — `release.autoRelease`, which makes the merge the release
