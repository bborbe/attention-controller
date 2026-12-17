// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// EvidenceDeadline is how long a `done`-class claim may wait unobserved before
// the item returns to the board.
//
// It is deliberately short: the claim is about work the operator says already
// happened, so an artifact that is not visible within half an hour is either
// not there or not where the answer said it would be — and in both cases the
// operator needs to see the card again rather than trust a `done`.
const EvidenceDeadline = 30 * 60 * 1000 * 1000 * 1000 // 30m in nanoseconds

// EvidenceProbeTimeout bounds ONE probe, so a hung probe costs its own claim
// rather than the sweep's whole budget.
const EvidenceProbeTimeout = 10 * 1000 * 1000 * 1000 // 10s

// MaxEvidenceProbesPerSweep bounds how many parked items one sweep probes.
//
// ⚠️ The sweep runs under its caller's deadline (30 s) and a probe can cost
// EvidenceProbeTimeout, so the batch is sized to stay inside it: two probes at
// the 10 s cap are 20 s, leaving the rest of the budget for the read and the
// apply write. Probing the whole parked set in one tick could outrun the budget
// and fail the apply pass, stranding a parked card with its deadline reopen
// never firing. A small batch per tick drains a backlog over a few minutes.
const MaxEvidenceProbesPerSweep = 2

// DoneClassPrefixes are the answer labels that assert the work is finished.
//
// ⚠️ The match is a case-insensitive PREFIX, not equality: operators answer
// "done — reviewed and flipped both", "merged", "deployed to prod". An exact
// match would have let the 2026-11-13 answer through as an ordinary answer and
// left the false `done` invisible, which is the defect this whole path exists
// to remove.
var DoneClassPrefixes = []string{"done", "merged", "deployed", "shipped", "fixed"}

// IsDoneClassAnswer reports whether the operator's answer claims the work is
// finished.
//
// ⚠️ ONE rule for every answer shape, and it is the whole-word one: the done
// word must stand alone or be followed by a separator, or by the artifact the
// answer names (`done https://…`, `done /srv/app/build.log`). A bare prefix
// would treat `done for now`, `deployed to staging` and `fixed pending review`
// as finished claims — such an answer usually names no artifact, so it would
// park, never verify, and come back to the board 30 minutes later for nothing.
func IsDoneClassAnswer(answer *Answer) bool {
	if answer == nil {
		return false
	}
	// ⚠️ ONE rule for both shapes, and it is the whole-word one. A bare prefix
	// match on free text treats `done for now`, `fixed pending review` and
	// `done? no, still working` as finished claims; such an answer usually names
	// no artifact, so it parks, can never verify, and comes back 30 minutes later
	// for no reason. The motivating answer still matches — `done — reviewed and
	// flipped both` continues with a dash, which is a separator, not a word.
	for _, label := range append([]string{answer.Value}, answer.Values...) {
		if isDoneClassOptionLabel(label) {
			return true
		}
	}
	return false
}

// isDoneClassOptionLabel reports whether an option label names a done word as a
// whole word: `done`, `done — reviewed and flipped both`, `merged: #77` yes;
// `done for now`, `fixed pending review` no.
func isDoneClassOptionLabel(label string) bool {
	normalized := strings.ToLower(strings.TrimSpace(label))
	for _, prefix := range DoneClassPrefixes {
		if normalized == prefix {
			return true
		}
		if !strings.HasPrefix(normalized, prefix) {
			continue
		}
		rest := normalized[len(prefix):]
		// A separator, not a letter: the next rune decides whether the word
		// ended there or the label merely starts with it.
		if rest == "" {
			return true
		}
		// Spaces are skipped, not decisive: `done — reviewed` and `done —
		// reviewed` are the same claim, while `done for now` continues with a
		// word and claims nothing finished.
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return true
		}
		// An artifact may follow the word directly: `done https://github.com/…`
		// and `done /srv/app/build.log` are claims, and the URL or path IS the
		// proof the answer names.
		if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") ||
			strings.HasPrefix(rest, "/") {
			return true
		}
		next, _ := utf8.DecodeRuneInString(rest)
		switch next {
		case '-', '—', '–', ':', ',', '.', '!', '(':
			return true
		}
	}
	return false
}

// pullRequestURL matches a GitHub pull-request URL and captures owner, repo and
// number.
var pullRequestURL = regexp.MustCompile(`https://github\.com/([^/\s]+)/([^/\s]+)/pull/([0-9]+)`)

// absolutePath matches an absolute path token in free text.
//
// ⚠️ It accepts a delimiter before the slash (`(`, a quote, a bracket) so a
// markdown link like `[build](/srv/app/build.log)` yields its path, and it
// stops at closing delimiters so the captured token is the path itself. The
// trailing punctuation of prose (`done, see /srv/app/build.log.`) is stripped
// by trimming after the match — a regex alone cannot tell a full stop from a
// dot inside a filename, and the stat is what settles it.
var absolutePath = regexp.MustCompile(`(?:^|[\s(\["'<=])(/[^\s,;:)\]}"'<>]+)`)

// pathTrailingPunctuation is what a sentence may append to a path.
const pathTrailingPunctuation = ".,;:!?"

// AnswerText is the operator's own words on an answer, whichever kind carried
// them.
func AnswerText(answer *Answer) string {
	if answer == nil {
		return ""
	}
	parts := make([]string, 0, 1+len(answer.Values))
	if answer.Value != "" {
		parts = append(parts, answer.Value)
	}
	parts = append(parts, answer.Values...)
	return strings.Join(parts, " ")
}

// EvidenceClaimsFromText returns every artifact an answer named as proof, or
// an empty slice when it named none.
//
// ⚠️ ALL matches are returned, never just the first. The answer this feature
// exists for named two PRs, and a first-match rule would close the card as soon
// as one merged while the other claim was untouched.
//
// Pull-request URLs win over paths when the text carries both: a path can exist
// for unrelated reasons, while a merged PR is the effect itself.
func EvidenceClaimsFromText(text string) []string {
	if matches := pullRequestURL.FindAllString(text, -1); len(matches) > 0 {
		return uniqueStrings(matches)
	}
	claims := make([]string, 0)
	for _, match := range absolutePath.FindAllStringSubmatch(text, -1) {
		claim := strings.TrimRight(match[1], pathTrailingPunctuation)
		// A bare "/" or a one-segment token is not a usable artifact.
		if strings.Count(claim, "/") >= 2 {
			claims = append(claims, claim)
		}
	}
	return uniqueStrings(claims)
}

// uniqueStrings drops duplicates while keeping the first occurrence's order.
func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// EvidenceRunner runs one external probe and reports whether it succeeded. It
// exists so the sweep can be tested without shelling out.
type EvidenceRunner func(ctx context.Context, name string, args ...string) (string, error)

// DefaultEvidenceRunner runs the probe on this machine.
func DefaultEvidenceRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// ⚠️ WaitDelay bounds the CALL, not just the process: if `gh` leaves a
	// descendant holding the inherited stdout pipe, Output() blocks until that
	// descendant exits even after the context killed `gh` — and this probe runs
	// inside the store's write transaction. Same shape and same fix as
	// pane-lister.go.
	cmd.WaitDelay = EvidenceProbeTimeout
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// EvidenceVault is the vault an evidence probe resolves vault-path claims
// against. A claim naming a path under one of its roots is checked through
// Lookup (vault-api) — the probe never calls os.Stat on a vault path.
type EvidenceVault struct {
	dir    string
	name   string
	lookup vaultapi.PageLookup
	roots  []string
	cache  *vaultRootCache
}

// vaultRootCache shares the canonical vault root between copies of an
// EvidenceVault, so a construction-time symlink resolution that failed (the
// vault target was absent at boot) is retried lazily and resolved once.
type vaultRootCache struct {
	mu       sync.Mutex
	resolved string
}

// canonicalRoot returns the symlink-resolved vault directory, retrying the
// resolution until it succeeds. An empty string means it could not be resolved.
func (c *vaultRootCache) canonicalRoot(dir string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resolved != "" {
		return c.resolved
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	c.resolved = filepath.Clean(resolved)
	return c.resolved
}

// WithEvidenceVault attaches the vault the evidence probe resolves vault-path
// claims against, so those claims are checked through vault-api rather than
// stat'd on disk. Without it a vault-path claim is never observed (fail closed).
func WithEvidenceVault(vault EvidenceVault) AttentionStoreOption {
	return evidenceVaultOption{vault: vault}
}

type evidenceVaultOption struct {
	vault EvidenceVault
}

func (o evidenceVaultOption) applyAttentionStoreOption(store *attentionStore) {
	if store.evidenceVault.lookup == nil && len(store.evidenceVault.roots) == 0 {
		store.evidenceVault = o.vault
	}
}

// NewEvidenceVault builds the vault-path resolver for the evidence probe.
//
// ⚠️ The vault root is resolved to its canonical form here, at construction, so
// the per-probe path never calls EvalSymlinks (which lstats the path). When the
// target is absent at boot the resolution is retried lazily on the first probe
// that misses every root, and cached once it succeeds.
func NewEvidenceVault(vaultDir, vaultName string, lookup vaultapi.PageLookup) EvidenceVault {
	trimmed := strings.TrimSpace(vaultDir)
	if trimmed == "" {
		return EvidenceVault{name: strings.TrimSpace(vaultName), lookup: lookup}
	}
	clean := filepath.Clean(trimmed)
	vault := EvidenceVault{
		dir:    clean,
		name:   strings.TrimSpace(vaultName),
		lookup: lookup,
		roots:  []string{clean},
		cache:  &vaultRootCache{},
	}
	if vault.name == "" {
		vault.name = filepath.Base(clean)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(resolved)
		vault.cache.resolved = resolved
		if resolved != clean {
			vault.roots = append(vault.roots, resolved)
		}
	}
	return vault
}

// relativePagePath reports whether claim names a path under the vault root, and
// if so returns it as a vault-relative page path (`25 Tasks/Foo.md`). An empty
// page path with true means the vault root itself — a directory, never a page.
func (v EvidenceVault) relativePagePath(claim string) (string, bool) {
	if v.dir == "" {
		return "", false
	}
	cleaned := filepath.Clean(claim)
	if pagePath, ok := matchVaultRoot(cleaned, v.roots); ok {
		return pagePath, true
	}
	// ⚠️ Lazy retry: when the vault target was absent at boot EvalSymlinks failed
	// at construction, so a claim naming the canonical path would miss every root
	// and fall through to os.Stat. Retry until the root resolves, then cache it.
	if v.cache != nil {
		if resolved := v.cache.canonicalRoot(v.dir); resolved != "" {
			if pagePath, ok := matchVaultRoot(cleaned, []string{resolved}); ok {
				return pagePath, true
			}
		}
	}
	return "", false
}

// matchVaultRoot reports whether cleaned sits under one of roots, returning the
// vault-relative page path (empty with true for the root directory itself).
func matchVaultRoot(cleaned string, roots []string) (string, bool) {
	for _, root := range roots {
		if cleaned == root {
			return "", true
		}
		prefix := root + string(filepath.Separator)
		if strings.HasPrefix(cleaned, prefix) {
			return filepath.ToSlash(strings.TrimPrefix(cleaned, prefix)), true
		}
	}
	return "", false
}

// observed reports whether the vault page exists, through vault-api.
//
// ⚠️ A nil lookup or a failed read is UNOBSERVED, never a reason to fall back
// to os.Stat: the vault path must never be touched directly, and a claim whose
// probe could not run is not evidence the work landed.
func (v EvidenceVault) observed(ctx context.Context, pagePath string) bool {
	if v.lookup == nil || v.name == "" {
		glog.V(2).Infof("evidence probe for vault page %s has no vault-api lookup", pagePath)
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, EvidenceProbeTimeout)
	defer cancel()
	exists, err := v.lookup.PageExists(probeCtx, v.name, pagePath)
	if err != nil {
		glog.V(2).Infof("evidence probe for vault page %s failed: %v", pagePath, err)
		return false
	}
	glog.V(2).Infof("evidence probe for vault page %s answered exists=%v", pagePath, exists)
	return exists
}

// EvidenceObserved reports whether the claimed artifact is visible.
//
// A claim that is neither a pull-request URL nor an absolute path is never
// observed: the store does not guess what the operator meant, because a guess
// that happens to succeed would close the card on evidence the store invented.
//
// ⚠️ A path claim under the configured vault root is resolved through vault-api
// (see EvidenceVault) and never stat'd on disk — the vault is read only through
// vault-api. Only a path OUTSIDE the vault is stat'd directly.
func EvidenceObserved(
	ctx context.Context,
	claim string,
	run EvidenceRunner,
	vault EvidenceVault,
) bool {
	claim = strings.TrimSpace(claim)
	if claim == "" {
		return false
	}
	if match := pullRequestURL.FindStringSubmatch(claim); len(match) == 4 {
		owner, repo, number := match[1], match[2], match[3]
		if run == nil {
			run = DefaultEvidenceRunner
		}
		// ⚠️ Bounded per probe, not only by the sweep's own deadline: the probe
		// runs in the read-only pass, so one hung `gh` costs this claim rather than
		// the whole sweep's budget.
		ctx, cancel := context.WithTimeout(ctx, EvidenceProbeTimeout)
		defer cancel()
		out, err := run(
			ctx,
			"gh",
			"-R",
			owner+"/"+repo,
			"pr",
			"view",
			number,
			"--json",
			"state",
			"--jq",
			".state",
		)
		if err != nil {
			glog.V(2).Infof("evidence probe failed for %s: %v", claim, err)
			return false
		}
		state := strings.ToUpper(strings.TrimSpace(out))
		// ⚠️ `MERGED` only. `CLOSED` means closed WITHOUT merging, so a PR that
		// was abandoned or superseded would close the item as satisfied while the
		// work it claimed never landed — the exact false `done` this state exists
		// to prevent, arriving through the probe instead of the answer.
		glog.V(2).Infof("evidence probe for %s answered state=%s", claim, state)
		return state == "MERGED"
	}
	if strings.HasPrefix(claim, "/") {
		if pagePath, inVault := vault.relativePagePath(claim); inVault {
			if pagePath == "" {
				// The vault root itself is a directory, not a page — and never
				// stat'd.
				return false
			}
			return vault.observed(ctx, pagePath)
		}
		info, err := os.Stat(claim)
		return err == nil && !info.IsDir()
	}
	return false
}

// NewEvidenceDeadline returns the deadline for an item parked now.
func NewEvidenceDeadline(now libtime.DateTime) *libtime.DateTime {
	deadline := now.Add(libtime.Duration(EvidenceDeadline))
	return &deadline
}

// parkForEvidence moves the item to `awaiting_evidence` when the answer claims
// the work is done, recording what would prove it and when the claim stops
// waiting. It is a no-op for every other answer, and it REPORTS whether it
// parked.
//
// ⚠️ The return value is load-bearing for the caller's state write. An item that
// was already parked and receives an answer that does not re-park must leave
// `awaiting_evidence`, or it stays there with its stale claim and deadline: it is
// not `open`, so no arm delivers the answer, and the next sweep reopens it and
// erases the answer. A `false` is the caller's signal that the item is no longer
// parked and needs its own state.
//
// It lives here rather than inline in the store's Answer method so that method's
// cognitive complexity stays inside the lint bound — the rule this path exists
// to satisfy is the claim, and it reads better named.
func (i *Item) parkForEvidence(
	prior State,
	answer *Answer,
	answers Answers,
	now libtime.DateTime,
) bool {
	// ⚠️ Only a move the table HAS. A `permission` item accepts a second write
	// from the ARM carrying `resolved_by`, and that write can carry a done-class
	// answer; parking it would move answered → awaiting_evidence, which is not a
	// row of AvailableTransitions, and the later reopen would clear the
	// operator's Decision/ResolvedBy and drop the answered-index entry — erasing
	// an authorization verdict and putting the gate back on the board.
	if prior != OpenState && prior != AwaitingEvidenceState {
		return false
	}
	// ⚠️ The claim can arrive in EITHER shape, and every done-class answer's
	// claims are UNIONED. Reading only the single `answer` let a multi-question
	// card skip the gate entirely; taking only the first done-class entry let a
	// two-tab card close on one tab's artifact while the other tab's claimed work
	// was never checked — the same false `done`, one tab narrower.
	done := make([]*Answer, 0, 1+len(answers))
	if IsDoneClassAnswer(answer) {
		done = append(done, answer)
	}
	for index := range answers {
		if IsDoneClassAnswer(&answers[index].Answer) {
			done = append(done, &answers[index].Answer)
		}
	}
	if len(done) == 0 {
		return false
	}
	claims := make([]string, 0)
	for _, entry := range done {
		claims = append(claims, EvidenceClaimsFromText(AnswerText(entry))...)
	}
	claims = uniqueStrings(claims)
	// ⚠️ An empty claim set does NOT park: the answer stands as given and the
	// item keeps the `answered` state the caller stamped before this call.
	//
	// A `done` that names no artifact is the case the probe can never check, so
	// parking it could never resolve — the sweep would reopen it at every
	// deadline, and each reopen clears AnsweredBy / AnsweredClient / Answer, so
	// the loop also destroys its own record of who answered. Measured 2026-11-20:
	// one card reopened 27 times in 22 hours, 30 minutes apart, on an answer
	// (`done` on "run /mcp → Reconnect") that names nothing a probe can see.
	//
	// The protection this path exists for is NOT weakened. A done-class answer
	// that DOES name a PR or a path still parks and is still verified, so
	// `done — merged https://…` cannot close an unmerged PR. What changed is only
	// the answer the probe could never judge.
	if len(claims) == 0 {
		return false
	}
	i.State = AwaitingEvidenceState
	i.EvidenceClaims = claims
	i.EvidenceDeadline = NewEvidenceDeadline(now)
	return true
}

// EvidenceAllObserved reports whether EVERY claim is visible. An empty claim set
// is never observed: the store does not treat "the answer named nothing" as
// satisfied, because that is the case it cannot check.
//
// ⚠️ Since an empty claim set no longer parks (see parkForEvidence), this branch
// is a guard for an item that is already parked with none — one written before
// that rule — rather than the live path it once was.
func EvidenceAllObserved(
	ctx context.Context,
	claims []string,
	run EvidenceRunner,
	vault EvidenceVault,
) bool {
	if len(claims) == 0 {
		return false
	}
	for _, claim := range claims {
		if !EvidenceObserved(ctx, claim, run, vault) {
			return false
		}
	}
	return true
}

// clearStaleEvidence drops the claim and deadline a parked item was waiting on
// once it is no longer parked.
//
// ⚠️ A non-done answer to a parked item leaves that state behind: the item is
// answered now, so its claim and deadline are stale and would be read by the
// next sweep.
func (i *Item) clearStaleEvidence() {
	if i.State == AwaitingEvidenceState {
		return
	}
	i.EvidenceClaims = nil
	i.EvidenceDeadline = nil
}
