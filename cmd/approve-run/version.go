// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// versionKind classifies what an approve-run card's command is bound to.
type versionKind string

const (
	// versionKindGit binds the cwd checkout's commit and the state of its
	// modified tracked files.
	versionKindGit versionKind = "git"
	// versionKindRemote binds a caller-named remote repo and ref (and optional
	// path) to the commit the ref resolved to when the card was posted.
	versionKindRemote versionKind = "remote"
	// versionKindNone says the cwd is not a git checkout, so no version is bound.
	versionKindNone versionKind = "none"
)

// boundVersion is the code version an approve-run card's command is bound to.
// It is rendered on the card, kept in the state record, and re-resolved at the
// moment the command is about to start; a difference stops the run.
type boundVersion struct {
	Kind   versionKind
	Commit string // git: 40-hex cwd checkout commit
	Dirty  string // git: 16-hex fingerprint of the modified tracked files; "" when clean
	Repo   string // remote: repo URL, path or owner/name slug
	Ref    string // remote: branch or tag name
	Path   string // remote: optional path inside the repo
	SHA    string // remote: 40-hex commit the ref resolved to at bind time
}

// versionSpec is what the caller named on the command line. No repo binds the
// cwd checkout's git version; a repo with a ref binds that remote version.
type versionSpec struct {
	Repo string
	Ref  string
	Path string
}

// versionStop is a start stopped because the bound version moved after the card
// was asked, or because the current version could not be resolved.
type versionStop struct {
	Bound   boundVersion
	Current boundVersion
	Err     error
}

// Token is the distinct result word the worker reads for a stopped start.
func (s *versionStop) Token() string {
	if s.Err != nil {
		return "VERSION UNRESOLVED"
	}
	return "VERSION MOVED"
}

// Reason names the old and the new version, or why the current one could not
// be resolved. A remote repo is redacted, so a credential in a crafted card's
// version line never reaches the stop reason, the board record or the state.
func (s *versionStop) Reason() string {
	if s.Err != nil {
		return "the card is bound to " + s.Bound.redacted().String() +
			", and the current version could not be resolved (" + s.Err.Error() + "); nothing ran"
	}
	return "the card is bound to " + s.Bound.redacted().String() +
		", but the code is now " + s.Current.redacted().String() + "; nothing ran"
}

// redacted returns the version with a remote repo's credentials dropped.
func (v boundVersion) redacted() boundVersion {
	if v.Kind == versionKindRemote {
		v.Repo = redactRepo(v.Repo)
	}
	return v
}

// String renders the bound version the way the card and the refusal name it.
// Remote fields are whitespace-escaped, so a repo path containing a space
// round-trips through the payload line.
func (v boundVersion) String() string {
	switch v.Kind {
	case versionKindGit:
		if v.Dirty == "" {
			return "git " + v.Commit + " clean"
		}
		return "git " + v.Commit + " dirty " + v.Dirty
	case versionKindRemote:
		text := "remote " + escapeVersionField(v.Repo) + " " +
			escapeVersionField(v.Ref) + " " + v.SHA
		if v.Path != "" {
			text += " " + escapeVersionField(v.Path)
		}
		return text
	default:
		return "none"
	}
}

// escapeVersionField escapes the characters that would split a remote version
// field on the payload line.
func escapeVersionField(value string) string {
	return strings.NewReplacer(
		"%", "%25", " ", "%20", "\t", "%09", "\n", "%0A", "\r", "%0D",
	).Replace(value)
}

// unescapeVersionField reverses escapeVersionField.
func unescapeVersionField(value string) string {
	return strings.NewReplacer(
		"%20", " ", "%09", "\t", "%0A", "\n", "%0D", "\r", "%25", "%",
	).Replace(value)
}

var (
	versionGitCleanRe = regexp.MustCompile(`^git ([0-9a-f]{40}) clean$`)
	versionGitDirtyRe = regexp.MustCompile(`^git ([0-9a-f]{40}) dirty ([0-9a-f]{16})$`)
	versionRemoteRe   = regexp.MustCompile(`^remote (\S+) (\S+) ([0-9a-f]{40})(?: (\S+))?$`)
	remoteRepoSlugRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// renderVersionLine renders the payload line that names the bound version.
func renderVersionLine(version boundVersion) string {
	return "version: " + version.String()
}

// parseBoundVersion reads the bound version from the LAST line of a card
// payload. The version line is appended after the cwd line, so reading only the
// final line stops command text that contains a `version:` line from shadowing
// the real binding. found is false for a card that carries no version line
// (posted before the binding existed): such a card binds no version and runs as
// before.
func parseBoundVersion(payload string) (boundVersion, bool, error) {
	lines := strings.Split(strings.TrimRight(payload, "\n"), "\n")
	last := lines[len(lines)-1]
	const prefix = "version: "
	if !strings.HasPrefix(last, prefix) {
		return boundVersion{}, false, nil
	}
	version, err := parseVersionValue(strings.TrimSpace(strings.TrimPrefix(last, prefix)))
	if err != nil {
		return boundVersion{}, true, err
	}
	return version, true, nil
}

// parseVersionValue parses the value after `version: ` on the card.
func parseVersionValue(value string) (boundVersion, error) {
	if value == "none" {
		return boundVersion{Kind: versionKindNone}, nil
	}
	if match := versionGitCleanRe.FindStringSubmatch(value); match != nil {
		return boundVersion{Kind: versionKindGit, Commit: match[1]}, nil
	}
	if match := versionGitDirtyRe.FindStringSubmatch(value); match != nil {
		return boundVersion{Kind: versionKindGit, Commit: match[1], Dirty: match[2]}, nil
	}
	if match := versionRemoteRe.FindStringSubmatch(value); match != nil {
		return boundVersion{
			Kind: versionKindRemote,
			Repo: unescapeVersionField(match[1]),
			Ref:  unescapeVersionField(match[2]),
			SHA:  match[3],
			Path: unescapeVersionField(match[4]),
		}, nil
	}
	// ⚠️ Do not echo the raw line: it can carry a credential-bearing repo URL,
	// and this error reaches stdout.
	return boundVersion{}, berrors.Errorf(
		context.Background(),
		"unreadable version line: not a git, none or remote version",
	)
}

// bindVersion resolves the version a command in cwd would use: the cwd
// checkout by default, or the caller-named remote version.
func bindVersion(ctx context.Context, cwd string, spec versionSpec) (boundVersion, error) {
	repo := strings.TrimSpace(spec.Repo)
	ref := strings.TrimSpace(spec.Ref)
	if repo != "" || ref != "" {
		if repo == "" || ref == "" {
			return boundVersion{}, berrors.Errorf(
				ctx, "a remote version needs both -version-repo and -version-ref",
			)
		}
		return bindRemoteVersion(ctx, repo, ref, strings.TrimSpace(spec.Path))
	}
	return probeCwdVersion(ctx, cwd)
}

// bindCardPayload binds the version the command is bound to and renders the
// card payload that names it.
func bindCardPayload(
	ctx context.Context,
	opts options,
	cmd, cwd string,
) (boundVersion, string, error) {
	version, err := bindVersion(ctx, cwd, versionSpec{
		Repo: opts.VersionRepo,
		Ref:  opts.VersionRef,
		Path: opts.VersionPath,
	})
	if err != nil {
		return boundVersion{}, "", err
	}
	return version, renderPayloadBound(cmd, cwd, opts.Reason, version), nil
}

// bindRemoteVersion resolves the caller-named remote ref to its commit now.
func bindRemoteVersion(ctx context.Context, repo, ref, path string) (boundVersion, error) {
	normalized := normalizeRemoteRepo(repo)
	sha, err := resolveRemoteRef(ctx, normalized, ref)
	if err != nil {
		return boundVersion{}, err
	}
	return boundVersion{
		Kind: versionKindRemote,
		Repo: normalized,
		Ref:  ref,
		Path: path,
		SHA:  sha,
	}, nil
}

// normalizeRemoteRepo expands the GitHub owner/name shorthand to its clone URL;
// a URL or a local path (absolute, relative, or an existing directory) is kept
// as given, so a relative local path is never rewritten into a GitHub URL.
func normalizeRemoteRepo(repo string) string {
	if strings.ContainsAny(repo, ":\\~") ||
		strings.HasPrefix(repo, ".") ||
		strings.HasPrefix(repo, "/") ||
		filepath.IsAbs(repo) {
		return repo
	}
	if _, err := os.Stat(repo); err == nil {
		return repo
	}
	if remoteRepoSlugRe.MatchString(repo) {
		return "https://github.com/" + strings.TrimSuffix(repo, ".git") + ".git"
	}
	return repo
}

// probeCwdVersion resolves the cwd checkout's commit and the state of its
// modified tracked files. A cwd outside git binds no version; any other probe
// error fails closed (the bind fails) instead of reading as "no version".
func probeCwdVersion(ctx context.Context, cwd string) (boundVersion, error) {
	inside, err := gitOutput(ctx, cwd, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if isNotAGitRepository(err) {
			return boundVersion{Kind: versionKindNone}, nil
		}
		return boundVersion{}, berrors.Wrap(ctx, err, "probe cwd version failed")
	}
	if strings.TrimSpace(inside) != "true" {
		return boundVersion{Kind: versionKindNone}, nil
	}
	commit, err := gitOutput(ctx, cwd, "rev-parse", "HEAD")
	if err != nil {
		return boundVersion{}, berrors.Wrap(ctx, err, "read cwd checkout commit failed")
	}
	if strings.TrimSpace(commit) == "" {
		return boundVersion{}, berrors.Errorf(ctx, "cwd checkout has no commit")
	}
	status, err := gitOutput(ctx, cwd, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return boundVersion{}, berrors.Wrap(ctx, err, "read modified tracked files failed")
	}
	dirty := ""
	if strings.TrimSpace(status) != "" {
		// The content diff is what makes a later edit to an already-modified
		// tracked file count as a moved version too; --binary keeps a binary
		// file's changed content in the hash.
		diff, diffErr := gitOutput(ctx, cwd, "diff", "HEAD", "--binary")
		if diffErr != nil {
			return boundVersion{}, berrors.Wrap(
				ctx, diffErr, "read modified tracked file state failed",
			)
		}
		dirty = versionFingerprint(status + "\x00" + diff)
	}
	return boundVersion{
		Kind:   versionKindGit,
		Commit: strings.TrimSpace(commit),
		Dirty:  dirty,
	}, nil
}

// versionFingerprint is the 16-hex state fingerprint of the modified tracked
// files.
func versionFingerprint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:16]
}

// remoteRefPatterns lists the ls-remote patterns that match ref: a branch or
// tag name (origin/<name> is accepted for the remote-tracking spelling), or a
// full ref as given.
func remoteRefPatterns(ref string) []string {
	if strings.HasPrefix(ref, "refs/") {
		return []string{ref}
	}
	base := strings.TrimPrefix(ref, "origin/")
	return []string{"refs/heads/" + base, "refs/tags/" + base}
}

// looksLikeURL reports whether repo is URL-shaped (has a scheme or a query)
// rather than a plain local path or scp-like git spec.
func looksLikeURL(repo string) bool {
	return strings.Contains(repo, "://") || strings.Contains(repo, "?")
}

// sshUsernameOnly reports whether parsed is an ssh URL whose userinfo is only a
// username (ssh://git@host/repo) — a username, not a credential.
func sshUsernameOnly(parsed *url.URL) bool {
	if parsed == nil || parsed.Scheme != "ssh" || parsed.User == nil {
		return false
	}
	_, hasPassword := parsed.User.Password()
	return !hasPassword
}

// redactRepo renders a repo value safe for an error message, a stop reason and
// the state record: a URL's userinfo and query are dropped so a credential
// embedded in a repo URL never reaches stdout, the board record or the state. A
// URL-shaped value that fails to parse is redacted whole (fail closed).
func redactRepo(repo string) string {
	parsed, err := url.Parse(repo)
	if err != nil {
		if looksLikeURL(repo) {
			return "[repo-redacted]"
		}
		return repo
	}
	if parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" {
		return repo
	}
	if sshUsernameOnly(parsed) && parsed.RawQuery == "" && parsed.Fragment == "" {
		return repo
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.Path + "[credentials-redacted]"
}

// sanitizeRepoText removes a repo URL's credential parts from free text (a git
// error or stderr echo), so a query token or userinfo never reaches the stop
// reason, the board record or the state. A URL-shaped value that fails to
// parse is replaced whole (fail closed).
func sanitizeRepoText(text, repo string) string {
	parsed, err := url.Parse(repo)
	if err != nil {
		if looksLikeURL(repo) {
			text = strings.ReplaceAll(text, repo, "[repo-redacted]")
			if idx := strings.Index(repo, "?"); idx >= 0 {
				text = strings.ReplaceAll(text, repo[idx:], "?[credentials-redacted]")
			}
		}
		return text
	}
	text = strings.ReplaceAll(text, repo, redactRepo(repo))
	if parsed.User != nil {
		text = strings.ReplaceAll(text, parsed.User.String()+"@", "")
		text = strings.ReplaceAll(text, parsed.User.String(), "[credentials-redacted]")
	}
	if parsed.RawQuery != "" {
		text = strings.ReplaceAll(text, "?"+parsed.RawQuery, "?[credentials-redacted]")
		text = strings.ReplaceAll(text, parsed.RawQuery, "[credentials-redacted]")
	}
	return text
}

// isTransportHelperRepo reports whether repo is a git transport-helper spec
// `<name>::<address>` (ext:: and friends). A URL whose address merely contains
// `::` (an IPv6 host) is not a helper: its `::` sits after a `://` prefix.
func isTransportHelperRepo(repo string) bool {
	idx := strings.Index(repo, "::")
	if idx <= 0 {
		return false
	}
	prefix := repo[:idx]
	if strings.Contains(prefix, "://") {
		return false
	}
	for _, char := range prefix {
		isName := (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '+' || char == '.' || char == '-'
		if !isName {
			return false
		}
	}
	return true
}

// validateRemoteRepo refuses a repo value git would parse as an option, hand to
// a transport helper, or that carries credentials: a leading `-` (option
// injection such as --upload-pack), a `<helper>::` transport spec (ext:: and
// friends), a URL with userinfo (except an ssh username-only URL like
// ssh://git@host/repo), a URL with a query string or fragment, and a URL-shaped
// value that does not parse.
func validateRemoteRepo(ctx context.Context, repo string) error {
	if repo == "" || strings.HasPrefix(repo, "-") {
		return berrors.Errorf(ctx, "invalid version repo %q", redactRepo(repo))
	}
	if isTransportHelperRepo(repo) {
		return berrors.Errorf(
			ctx, "invalid version repo %q: transport helper not allowed", redactRepo(repo),
		)
	}
	parsed, err := url.Parse(repo)
	if err != nil {
		if looksLikeURL(repo) {
			return berrors.Errorf(
				ctx, "invalid version repo %q: unparseable URL", redactRepo(repo),
			)
		}
		return nil
	}
	if parsed.User != nil && !sshUsernameOnly(parsed) {
		return berrors.Errorf(
			ctx,
			"invalid version repo %q: a credential-bearing URL is not allowed; use an SSH URL or a credential helper",
			redactRepo(repo),
		)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return berrors.Errorf(
			ctx,
			"invalid version repo %q: a URL with a query string is not allowed; use an SSH URL or a credential helper",
			redactRepo(repo),
		)
	}
	return nil
}

// resolveRemoteRef asks the remote repo what commit ref currently points to.
func resolveRemoteRef(ctx context.Context, repo, ref string) (string, error) {
	if err := validateRemoteRepo(ctx, repo); err != nil {
		return "", err
	}
	// `--` ends option parsing, so neither the repo nor a ref can be read as a
	// git option.
	args := append([]string{"ls-remote", "--", repo}, remoteRefPatterns(ref)...)
	out, err := gitOutput(ctx, "", args...)
	if err != nil {
		return "", berrors.Errorf(
			ctx,
			"resolve remote version %s %s failed: %s",
			redactRepo(repo),
			ref,
			sanitizeRepoText(err.Error(), repo),
		)
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			refs[fields[1]] = fields[0]
		}
	}
	base := strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
	base = strings.TrimPrefix(base, "origin/")
	for _, candidate := range []string{
		"refs/heads/" + base,
		"refs/tags/" + base + "^{}",
		"refs/tags/" + base,
	} {
		if sha, ok := refs[candidate]; ok {
			return sha, nil
		}
	}
	if sha, ok := refs[ref]; ok {
		return sha, nil
	}
	return "", berrors.Errorf(ctx, "remote version %s %s not found", redactRepo(repo), ref)
}

// gitProbeTimeout bounds one git version probe, so a hung remote cannot stall
// the helper or the executor. gitWaitDelay bounds the wait for a child process
// that inherited the stdout/stderr pipes and holds them open after the context
// cancels the probe.
var (
	gitProbeTimeout = 20 * time.Second
	gitWaitDelay    = 2 * time.Second
)

// isNotAGitRepository reports whether err is git's "not a git repository"
// failure — the one probe error that means "no version is bound" rather than a
// failed probe.
func isNotAGitRepository(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not a git repository")
}

// gitOutput runs git with args (in dir via -C when dir is set) and returns its
// stdout without the trailing newline. The probe is bounded by gitProbeTimeout
// and WaitDelay. The log line names only the git subcommand and the argument
// count, never the argv, because a repo URL can carry credentials.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	subcommand := ""
	if len(args) > 0 {
		subcommand = args[0]
	}
	probeCtx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	// #nosec G204 -- git is the version probe; its arguments are fixed flags or
	// the caller-named version repo and ref, passed after `--`.
	cmd := exec.CommandContext(probeCtx, "git", full...)
	// WaitDelay closes the output pipes after the context cancels, so a child
	// process that inherited them cannot hold the probe open past its timeout.
	cmd.WaitDelay = gitWaitDelay
	// LC_ALL=C keeps git's messages in English, so the "not a git repository"
	// check below does not depend on the operator's locale; GIT_TERMINAL_PROMPT
	// and the ssh BatchMode keep a private remote from blocking on a prompt.
	cmd.Env = append(
		os.Environ(),
		"LC_ALL=C",
		"LANG=C",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := libtime.NewCurrentDateTime().Now()
	if err := cmd.Run(); err != nil {
		glog.Warningf(
			"git %s failed args=%d elapsed_ms=%d err=%v",
			subcommand,
			len(full),
			time.Since(start.Time()).Milliseconds(),
			err,
		)
		return "", berrors.Wrapf(
			ctx,
			err,
			"git %s failed: %s",
			subcommand,
			strings.TrimSpace(stderr.String()),
		)
	}
	glog.V(1).Infof(
		"git %s ok args=%d bytes=%d elapsed_ms=%d",
		subcommand,
		len(full),
		stdout.Len(),
		time.Since(start.Time()).Milliseconds(),
	)
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// boundVersionStop checks the card's bound version against the code the command
// would use now. It returns nil when the version is unchanged or the card binds
// none; a non-nil stop means nothing may run.
func boundVersionStop(ctx context.Context, cwd string, parsed parsedPayload) *versionStop {
	if !parsed.HasVersion || parsed.Version.Kind == "" || parsed.Version.Kind == versionKindNone {
		return nil
	}
	current, err := currentVersion(ctx, cwd, parsed.Version)
	if err != nil {
		return &versionStop{Bound: parsed.Version, Err: err}
	}
	if !sameVersion(parsed.Version, current) {
		return &versionStop{Bound: parsed.Version, Current: current}
	}
	return nil
}

// currentVersion re-resolves the version the command would use now, from the
// same source the bound version came from.
func currentVersion(ctx context.Context, cwd string, bound boundVersion) (boundVersion, error) {
	switch bound.Kind {
	case versionKindGit:
		return probeCwdVersion(ctx, cwd)
	case versionKindRemote:
		sha, err := resolveRemoteRef(ctx, bound.Repo, bound.Ref)
		if err != nil {
			return boundVersion{}, err
		}
		return boundVersion{
			Kind: versionKindRemote,
			Repo: bound.Repo,
			Ref:  bound.Ref,
			Path: bound.Path,
			SHA:  sha,
		}, nil
	}
	return bound, nil
}

// sameVersion reports whether two bound versions are the same version. For a
// git checkout that is the commit AND the modified-tracked-files state, so a
// later change to a modified tracked file counts as a moved version too.
func sameVersion(a, b boundVersion) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case versionKindGit:
		return a.Commit == b.Commit && a.Dirty == b.Dirty
	case versionKindRemote:
		return a.Repo == b.Repo && a.Ref == b.Ref && a.Path == b.Path && a.SHA == b.SHA
	}
	return true
}

// clearVersionCitation records why a start was stopped on the key's state
// record and clears the card citation, so the next invocation posts a fresh
// card bound to the version the code has now instead of resuming the stopped
// one. Shared by the helper and the resident executor.
//
// ⚠️ The citation is cleared only when the record still cites the stopped card
// (itemID): a newer card posted meanwhile keeps its citation, or clearing it
// would strand that card and invite a duplicate.
func clearVersionCitation(ctx context.Context, opts options, key, itemID, reason string) {
	if err := updateState(ctx, opts.StateDir, key, func(record *state) {
		record.VersionStopped = reason
		if record.ItemID == itemID {
			record.ItemID = ""
			record.UsedAt = ""
			record.Payload = ""
		}
	}); err != nil {
		fmt.Fprintf(opts.Stderr, "WARNING: record version stop for %s failed: %v\n", key, err)
	}
}
