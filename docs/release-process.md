# Release Process

How a change reaches a `vX.Y.Z` tag in this repo, and the gate that stands between a pull request and that tag.

## The release is a side effect of the merge

`.maintainer.yaml` sets `release.autoRelease: true`. When a commit lands on `master` carrying a non-empty `## Unreleased` section in `CHANGELOG.md`, the `github-release` watcher emits a release task and `github-releaser-agent` rewrites `## Unreleased` → `## vX.Y.Z`, commits, tags, pushes and publishes the GitHub Release. The tag and the Release object are the bot's; the assets and the cask are built by GitHub Actions.

That is the whole reason the gate sits at the pull request: **the merge is the last moment a person is involved.** Anything not checked before the merge is not checked at all.

## Building the assets — the GitHub Actions workflow

`.github/workflows/release.yml` fires on `release: published` — deliberately not on tag push, so a bare tag never reaches the tap. It builds the frontend, runs GoReleaser (`release --clean`), attaches `checksums.txt` and the archives to the already-published Release, and pushes the generated cask to `bborbe/homebrew-tap` using `HOMEBREW_TAP_TOKEN` (a fine-grained PAT scoped to the tap only). Nothing is signed in CI: the archives hold ad-hoc binaries.

Signing happens after install. `de.bborbe.local-autosign` on the Mac signs every allowlisted binary under `/opt/homebrew/bin` (including all four attention-controller binaries) with the self-signed `bborbe local codesign` certificate, giving each its stable designated requirement `identifier "de.bborbe.<binary>" and certificate leaf = H"…"` — the thing TCC matches — instead of a `cdhash` that changes with every build. The cask's postflight strips `com.apple.quarantine` because the binaries are signed but not notarized (no paid Apple Developer Program membership); re-signing the installed Caskroom copy is still forbidden — the signature comes from `de.bborbe.local-autosign`.

Do not rename `## Unreleased` → `## vX.Y.Z`, do not create a local tag, and do not push a release commit — the bot owns the release commit, and a local copy of it races the bot for the same version number.

## Verifying a release

The merge and the bot's tag are not the same as the assets being attached: check the workflow run, then the assets, then the cask, then the installed binaries:

```bash
gh run list --workflow=release.yml --branch master --limit 1
gh release view <tag> -R bborbe/attention-controller --json assets --jq '.assets[].name'
grep -m1 'version "' /opt/homebrew/Library/Taps/bborbe/homebrew-tap/Casks/attention-controller.rb
brew update && brew list --cask --versions attention-controller
```

1. **The workflow run is green.** `gh run list --workflow=release.yml --branch master --limit 1` shows success for the post-merge commit. A failed run is visible there before the release looks broken at install time.
2. **The assets are attached.** The tag must carry `checksums.txt` and all four archives (`attention-controller_{darwin,linux}_{amd64,arm64}.tar.gz`), each holding all four binaries. A tag with no assets means the workflow run has not finished or failed — not that a local step is pending.
3. **The tap cask moved.** The workflow pushes `Casks/attention-controller.rb` to `bborbe/homebrew-tap`; the push prints `remote: Bypassed rule violations … Changes must be made through a pull request.` because the tap's `master` carries a `pull_request` ruleset and the bot bypasses it — that is the established path, not a failure. Confirm the cask's `version` matches the tag.
4. **`brew update` before `brew upgrade --cask`.** The tap clone `brew` reads only advances on `brew update`; without it `brew upgrade --cask attention-controller` reports "already up to date" and installs nothing, which reads as a failed release.

Then confirm all four installed binaries are the cert-keyed ones (after `de.bborbe.local-autosign` has run, at most ~60 s after install):

```bash
for b in attention-controller attention-controller-approve-run \
         attention-controller-permission-answer-hook attention-log-event; do
  codesign -d -r- "$(brew --prefix)/bin/$b"
done
# each prints: designated => identifier "de.bborbe.<binary>" and certificate leaf = H"…"
```

A `cdhash` on any of them means the binary was not signed post-install — confirm the name is in `~/.config/local-autosign/binaries.txt` and that the launchd job `de.bborbe.local-autosign` ran.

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
