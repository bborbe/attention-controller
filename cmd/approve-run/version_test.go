// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// runTestGit runs git in dir with the global and system git config disabled, so
// the test repo is isolated from the machine's git settings.
func runTestGit(dir string, args ...string) string {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(
		os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, string(out))
	return string(out)
}

// newVersionGitRepo creates a temporary git checkout with one committed file
// and returns its path and the commit sha.
func newVersionGitRepo() (string, string) {
	dir, err := os.MkdirTemp("", "approve-run-version-repo")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(dir) })
	runTestGit(dir, "init", "-q", "-b", "master")
	runTestGit(dir, "config", "user.email", "test@example.com")
	runTestGit(dir, "config", "user.name", "Test")
	runTestGit(dir, "config", "commit.gpgsign", "false")
	writeVersionTestFile(dir, "file.txt", "one\n")
	runTestGit(dir, "add", "file.txt")
	runTestGit(dir, "commit", "-q", "-m", "first")
	return dir, strings.TrimSpace(runTestGit(dir, "rev-parse", "HEAD"))
}

// noneBoundPayload is the card payload the helper posts for a cwd outside git:
// the command and cwd with a `version: none` line appended.
func noneBoundPayload(cmd, cwd string) string {
	return renderPayloadBound(cmd, cwd, "", boundVersion{Kind: versionKindNone})
}

// writeVersionTestFile writes content to dir/name.
func writeVersionTestFile(dir, name, content string) {
	Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)).To(Succeed())
}

// commitVersionTestFile writes content to dir/name and commits it, returning
// the new commit sha.
func commitVersionTestFile(dir, name, content string) string {
	writeVersionTestFile(dir, name, content)
	runTestGit(dir, "add", name)
	runTestGit(dir, "commit", "-q", "-m", "change "+name)
	return strings.TrimSpace(runTestGit(dir, "rev-parse", "HEAD"))
}

var _ = Describe("the bound version", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("round-trips every version kind through the card payload", func() {
		sha := strings.Repeat("a", 40)
		versions := []boundVersion{
			{Kind: versionKindGit, Commit: sha},
			{Kind: versionKindGit, Commit: sha, Dirty: "0123456789abcdef"},
			{Kind: versionKindNone},
			{
				Kind: versionKindRemote,
				Repo: "https://github.com/bborbe/nuke.git",
				Ref:  "master",
				SHA:  sha,
			},
			{
				Kind: versionKindRemote,
				Repo: "https://github.com/bborbe/nuke.git",
				Ref:  "master",
				SHA:  sha,
				Path: "alerts",
			},
			{
				Kind: versionKindRemote,
				Repo: "/tmp/nuke repo",
				Ref:  "master",
				SHA:  sha,
				Path: "sub dir",
			},
		}
		for _, version := range versions {
			payload := renderPayloadBound("echo hi", "/tmp", "", version)
			parsed, ok := parsePayload(payload)
			Expect(ok).To(BeTrue())
			Expect(parsed.HasVersion).To(BeTrue())
			Expect(parsed.VersionErr).NotTo(HaveOccurred())
			Expect(parsed.Version).To(Equal(version))
		}
	})

	It("finds no bound version on a card that carries no version line", func() {
		parsed, ok := parsePayload(renderPayload("echo hi", "/tmp", ""))
		Expect(ok).To(BeTrue())
		Expect(parsed.HasVersion).To(BeFalse())
		Expect(parsed.VersionErr).NotTo(HaveOccurred())
	})

	It("reports an unreadable version line as a parse error", func() {
		payload := renderPayload("echo hi", "/tmp", "") + "\nversion: nonsense"
		parsed, ok := parsePayload(payload)
		Expect(ok).To(BeTrue())
		Expect(parsed.HasVersion).To(BeTrue())
		Expect(parsed.VersionErr).To(HaveOccurred())
	})

	It("reads the bound version from the last line so command text cannot shadow it", func() {
		fake := strings.Repeat("f", 40)
		real := strings.Repeat("a", 40)
		cmd := "echo hi\nversion: git " + fake + " clean"
		payload := renderPayloadBound(cmd, "/tmp", "", boundVersion{Kind: versionKindGit, Commit: real})

		parsed, ok := parsePayload(payload)
		Expect(ok).To(BeTrue())
		Expect(parsed.HasVersion).To(BeTrue())
		Expect(parsed.VersionErr).NotTo(HaveOccurred())
		Expect(parsed.Version.Commit).To(Equal(real))
	})

	It("binds no version for a cwd outside git", func() {
		dir, err := os.MkdirTemp("", "approve-run-version-nogit")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(dir) })

		bound, err := bindVersion(ctx, dir, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Kind).To(Equal(versionKindNone))
		Expect(bound.String()).To(Equal("none"))
	})

	It("binds the cwd checkout commit and its clean state", func() {
		repo, first := newVersionGitRepo()

		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Kind).To(Equal(versionKindGit))
		Expect(bound.Commit).To(Equal(first))
		Expect(bound.Dirty).To(BeEmpty())
		Expect(bound.String()).To(Equal("git " + first + " clean"))
	})

	It("binds a changed dirty fingerprint when a tracked file changes again", func() {
		repo, _ := newVersionGitRepo()
		writeVersionTestFile(repo, "file.txt", "dirty one\n")
		first, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Dirty).NotTo(BeEmpty())

		writeVersionTestFile(repo, "file.txt", "dirty two\n")
		second, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Dirty).NotTo(BeEmpty())
		Expect(second.Dirty).NotTo(Equal(first.Dirty))
	})

	It("requires a ref together with a remote repo", func() {
		dir, err := os.MkdirTemp("", "approve-run-version-remote")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(dir) })

		_, err = bindVersion(ctx, dir, versionSpec{Repo: "bborbe/nuke"})
		Expect(err).To(HaveOccurred())
	})

	It("expands the owner/name repo shorthand to its clone URL", func() {
		Expect(normalizeRemoteRepo("bborbe/nuke")).To(Equal("https://github.com/bborbe/nuke.git"))
		Expect(normalizeRemoteRepo("bborbe/nuke.git")).To(
			Equal("https://github.com/bborbe/nuke.git"),
		)
		Expect(
			normalizeRemoteRepo("git@github.com:bborbe/nuke.git"),
		).To(Equal("git@github.com:bborbe/nuke.git"))
		Expect(
			normalizeRemoteRepo("/tmp/nuke-remote"),
		).To(Equal("/tmp/nuke-remote"))
	})

	It("keeps a relative local path as given instead of rewriting it to a GitHub URL", func() {
		Expect(normalizeRemoteRepo("./nuke")).To(Equal("./nuke"))
		Expect(normalizeRemoteRepo("../nuke")).To(Equal("../nuke"))
		Expect(normalizeRemoteRepo("~/nuke")).To(Equal("~/nuke"))

		root := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "sub", "repo"), 0o755)).To(Succeed())
		orig, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(root)).To(Succeed())
		DeferCleanup(func() { _ = os.Chdir(orig) })
		Expect(normalizeRemoteRepo("sub/repo")).To(Equal("sub/repo"))
	})

	It("refuses an option-like or transport-helper remote repo", func() {
		_, err := bindVersion(ctx, "/tmp", versionSpec{Repo: "-x", Ref: "master"})
		Expect(err).To(HaveOccurred())
		_, err = bindVersion(ctx, "/tmp", versionSpec{Repo: "ext::sh -c id", Ref: "master"})
		Expect(err).To(HaveOccurred())
		_, err = bindVersion(ctx, "/tmp", versionSpec{Repo: "foo::bar", Ref: "master"})
		Expect(err).To(HaveOccurred())
		// a helper address containing :// is still a helper, not a URL
		_, err = bindVersion(ctx, "/tmp", versionSpec{
			Repo: "ext::sh -c \"x://y\"",
			Ref:  "master",
		})
		Expect(err).To(HaveOccurred())
		Expect(isTransportHelperRepo("ext::sh -c \"x://y\"")).To(BeTrue())
		// an IPv6 URL contains :: but is not a transport helper
		Expect(isTransportHelperRepo("https://[::1]/repo")).To(BeFalse())
	})

	It("redacts a credential-bearing repo in a stop reason", func() {
		secret := "ghs_supersecrettoken"
		stop := &versionStop{
			Bound: boundVersion{
				Kind: versionKindRemote,
				Repo: "https://x-access-token:" + secret + "@github.com/bborbe/nuke.git",
				Ref:  "master",
				SHA:  strings.Repeat("a", 40),
			},
			Current: boundVersion{
				Kind: versionKindRemote,
				Repo: "https://x-access-token:" + secret + "@github.com/bborbe/nuke.git",
				Ref:  "master",
				SHA:  strings.Repeat("b", 40),
			},
		}
		Expect(stop.Reason()).NotTo(ContainSubstring(secret))
		Expect(stop.Reason()).To(ContainSubstring("[credentials-redacted]"))
	})

	It("refuses a credential-bearing repo URL and redacts it from the error", func() {
		secret := "ghs_supersecrettoken"
		_, err := bindVersion(ctx, "/tmp", versionSpec{
			Repo: "https://x-access-token:" + secret + "@github.com/bborbe/nuke.git",
			Ref:  "master",
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(secret))
		Expect(err.Error()).To(ContainSubstring("credential-bearing"))
		Expect(redactRepo("https://user:pass@github.com/bborbe/nuke.git")).To(
			Equal("https://github.com/bborbe/nuke.git[credentials-redacted]"),
		)
	})

	It("stops a git probe on a cancelled context", func() {
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		start := time.Now()
		_, err := gitOutput(cancelCtx, "/tmp", "rev-parse", "HEAD")
		Expect(err).To(HaveOccurred())
		Expect(time.Since(start)).To(BeNumerically("<", 3*time.Second))
	})

	It("bounds a hung git probe and a child that holds the output pipe", func() {
		fakeDir := GinkgoT().TempDir()
		script := "#!/bin/sh\nsleep 10 &\nsleep 10\n"
		Expect(os.WriteFile(filepath.Join(fakeDir, "git"), []byte(script), 0o755)).To(Succeed())
		GinkgoT().Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
		origTimeout, origDelay := gitProbeTimeout, gitWaitDelay
		DeferCleanup(func() { gitProbeTimeout, gitWaitDelay = origTimeout, origDelay })
		gitProbeTimeout = 300 * time.Millisecond
		gitWaitDelay = 300 * time.Millisecond

		start := time.Now()
		_, err := gitOutput(context.Background(), "/tmp", "rev-parse", "HEAD")

		Expect(err).To(HaveOccurred())
		Expect(time.Since(start)).To(BeNumerically("<", 3*time.Second))
	})

	It("refuses a query-string repo URL and redacts it from the error", func() {
		secret := "secretquerytoken"
		_, err := bindVersion(ctx, "/tmp", versionSpec{
			Repo: "file:///nonexistent-path-abc123?token=" + secret,
			Ref:  "master",
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(secret))
		Expect(err.Error()).To(ContainSubstring("[credentials-redacted]"))
	})

	It("refuses an unparseable URL repo and redacts it fail-closed", func() {
		secret := "badportsecret"
		_, err := bindVersion(ctx, "/tmp", versionSpec{
			Repo: "https://user:" + secret + "@host:badport/repo",
			Ref:  "master",
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(secret))
		Expect(err.Error()).To(ContainSubstring("[repo-redacted]"))
		Expect(redactRepo("https://user:" + secret + "@host:badport/repo")).To(
			Equal("[repo-redacted]"),
		)
		Expect(sanitizeRepoText("fatal: "+"https://host:badport/repo", "https://host:badport/repo")).To(
			Equal("fatal: [repo-redacted]"),
		)
	})

	It("allows an ssh URL whose userinfo is only a username", func() {
		Expect(validateRemoteRepo(ctx, "ssh://git@github.com/bborbe/nuke.git")).To(Succeed())
		Expect(redactRepo("ssh://git@github.com/bborbe/nuke.git")).To(
			Equal("ssh://git@github.com/bborbe/nuke.git"),
		)
		Expect(
			validateRemoteRepo(ctx, "ssh://git:secret@github.com/bborbe/nuke.git"),
		).NotTo(Succeed())
		Expect(validateRemoteRepo(ctx, "https://ghs_token@github.com/bborbe/nuke.git")).NotTo(
			Succeed(),
		)
	})

	It("binds a remote ref to its commit and sees the ref move", func() {
		remote, first := newVersionGitRepo()
		cwd, err := os.MkdirTemp("", "approve-run-version-cwd")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(cwd) })

		bound, err := bindVersion(ctx, cwd, versionSpec{Repo: remote, Ref: "master"})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Kind).To(Equal(versionKindRemote))
		Expect(bound.SHA).To(Equal(first))
		Expect(boundVersionStop(ctx, cwd, parsedPayload{
			Version: bound, HasVersion: true,
		})).To(BeNil())

		second := commitVersionTestFile(remote, "file.txt", "two\n")
		stop := boundVersionStop(ctx, cwd, parsedPayload{Version: bound, HasVersion: true})
		Expect(stop).NotTo(BeNil())
		Expect(stop.Token()).To(Equal("VERSION MOVED"))
		Expect(stop.Current.SHA).To(Equal(second))
		Expect(stop.Reason()).To(ContainSubstring(first))
		Expect(stop.Reason()).To(ContainSubstring(second))
	})
})

var _ = Describe("version binding in the helper", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
		clock *fakeClock
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "approve-run-version-helper")
		Expect(err).NotTo(HaveOccurred())
		store = &fakeStore{}
		run_ = &fakeRunner{}
		clock = &fakeClock{now: time.Now()}
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	newOptions := func(cmd, cwd string) options {
		return options{
			Cmd:       cmd,
			Cwd:       cwd,
			Wait:      0,
			Interval:  minInterval,
			SessionID: "session-1",
			StateDir:  dir,
			Stdout:    &bytes.Buffer{},
			Stderr:    &bytes.Buffer{},
			Store:     store,
			Runner:    run_,
			Clock:     clock,
		}
	}
	stdoutOf := func(opts options) string {
		buffer, ok := opts.Stdout.(*bytes.Buffer)
		Expect(ok).To(BeTrue())
		return buffer.String()
	}
	cardBound := func(cmd, cwd string, bound boundVersion) *pkg.Item {
		card := answeredCard(cmd, cwd, approveLabel)
		card.Payload = pkg.Payload(renderPayloadBound(cmd, cwd, "", bound))
		return card
	}

	It("stops the helper's run when the cwd checkout moved after the card was asked", func() {
		repo, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		second := commitVersionTestFile(repo, "file.txt", "two\n")

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		out := stdoutOf(opts)
		Expect(out).To(ContainSubstring("VERSION MOVED: " + testItemID))
		Expect(out).To(ContainSubstring(first))
		Expect(out).To(ContainSubstring(second))
		Expect(store.attempts).To(HaveLen(1))
		Expect(store.attempts[0].Outcome).To(Equal(pkg.FailedOutcome))
		Expect(store.attempts[0].Reason).To(ContainSubstring(first))
		Expect(store.attempts[0].Reason).To(ContainSubstring(second))
		record := loadState(dir, stateKey(cmd, repo))
		Expect(record.ItemID).To(BeEmpty())
		Expect(record.VersionStopped).To(ContainSubstring(first))
	})

	It("stops the helper's run when a tracked file changed after the card was asked", func() {
		repo, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Dirty).To(BeEmpty())
		writeVersionTestFile(repo, "file.txt", "modified\n")
		current, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Dirty).NotTo(BeEmpty())

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		out := stdoutOf(opts)
		Expect(out).To(ContainSubstring("VERSION MOVED"))
		Expect(out).To(ContainSubstring(first + " clean"))
		Expect(out).To(ContainSubstring(first + " dirty " + current.Dirty))
	})

	It("stops the helper's run when a modified tracked file changes again", func() {
		repo, _ := newVersionGitRepo()
		writeVersionTestFile(repo, "file.txt", "dirty one\n")
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Dirty).NotTo(BeEmpty())
		writeVersionTestFile(repo, "file.txt", "dirty two\n")
		current, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Dirty).NotTo(Equal(bound.Dirty))

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		out := stdoutOf(opts)
		Expect(out).To(ContainSubstring("VERSION MOVED"))
		Expect(out).To(ContainSubstring(bound.Dirty))
		Expect(out).To(ContainSubstring(current.Dirty))
	})

	It("runs once when the cwd checkout is unchanged", func() {
		repo, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{cmd}))
	})

	It("refuses a re-run whose consumed record carries the legacy unbound fingerprint", func() {
		repo, _ := newVersionGitRepo()
		cmd := "echo hi"
		key := stateKey(cmd, repo)
		legacy := renderPayload(cmd, repo, "")
		Expect(saveState(ctx, dir, key, state{
			ItemID: "aed1f831ea239560d26cd2e486a6f0b3",
			Cmd:    cmd,
			Cwd:    repo,
			Consumed: []consumedRecord{
				{
					Payload: payloadFingerprint(legacy),
					ItemID:  "aed1f831ea239560d26cd2e486a6f0b3",
					UsedAt:  "2026-12-06T18:09:43Z",
				},
			},
		})).To(Succeed())

		opts := newOptions(cmd, repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitRefused))
		Expect(store.posts).To(BeEmpty())
		Expect(run_.calls).To(BeEmpty())
		Expect(stdoutOf(opts)).To(ContainSubstring("was already consumed"))
	})

	It("refuses a re-run of a consumed command using the bound payload fingerprint", func() {
		repo, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, repo)
		Expect(run(ctx, opts)).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{cmd}))

		store.posts = nil
		second := newOptions(cmd, repo)
		code := run(ctx, second)

		Expect(code).To(Equal(exitRefused))
		Expect(store.posts).To(BeEmpty())
		Expect(run_.calls).To(HaveLen(1))
		Expect(stdoutOf(second)).To(ContainSubstring("was already consumed"))
	})

	It("posts the card with the cwd commit and clean state named", func() {
		repo, first := newVersionGitRepo()
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) {
			return &pkg.Item{ItemID: pkg.ItemID(testItemID), State: pkg.OpenState}, nil
		}

		opts := newOptions("echo hi", repo)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitPending))
		Expect(store.posts).To(HaveLen(1))
		Expect(string(store.posts[0].Payload)).To(
			ContainSubstring("version: git " + first + " clean"),
		)
		record := loadState(dir, stateKey("echo hi", repo))
		Expect(record.BoundVersion).To(Equal("git " + first + " clean"))
	})

	It("binds no version for a cwd outside git and runs the approved card once", func() {
		cmd := "echo hi"
		card := cardBound(cmd, dir, boundVersion{Kind: versionKindNone})
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, dir)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{cmd}))
		Expect(string(store.posts[0].Payload)).To(ContainSubstring("version: none"))
	})

	It("stops the helper's run when the bound remote ref moved after the card was asked", func() {
		remote, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, remote, versionSpec{Repo: remote, Ref: "master"})
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Kind).To(Equal(versionKindRemote))
		Expect(bound.SHA).To(Equal(first))
		second := commitVersionTestFile(remote, "file.txt", "two\n")

		cmd := "echo hi"
		card := cardBound(cmd, dir, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, dir)
		opts.VersionRepo = remote
		opts.VersionRef = "master"
		opts.VersionPath = "alerts"
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		out := stdoutOf(opts)
		Expect(out).To(ContainSubstring("VERSION MOVED"))
		Expect(out).To(ContainSubstring(first))
		Expect(out).To(ContainSubstring(second))
		Expect(string(store.posts[0].Payload)).To(
			ContainSubstring("version: remote " + remote + " master " + second + " alerts"),
		)
	})

	It("runs once when the bound remote ref has not moved", func() {
		remote, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, remote, versionSpec{Repo: remote, Ref: "master"})
		Expect(err).NotTo(HaveOccurred())

		cmd := "echo hi"
		card := cardBound(cmd, dir, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, dir)
		opts.VersionRepo = remote
		opts.VersionRef = "master"
		code := run(ctx, opts)

		Expect(code).To(Equal(exitOK))
		Expect(run_.calls).To(Equal([]string{cmd}))
	})

	It("reports VERSION UNRESOLVED when the bound remote version cannot be resolved", func() {
		cmd := "echo hi"
		bound := boundVersion{
			Kind: versionKindRemote,
			Repo: "/nonexistent-version-repo-xyz",
			Ref:  "master",
			SHA:  strings.Repeat("a", 40),
		}
		card := cardBound(cmd, dir, bound)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, dir)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		out := stdoutOf(opts)
		Expect(out).To(ContainSubstring("VERSION UNRESOLVED: " + testItemID))
		Expect(out).To(ContainSubstring(strings.Repeat("a", 40)))
		// the payload is unchanged on an unresolved version, so the citation stays
		// (re-posting an identical payload would be a redundant re-raise)
		record := loadState(dir, stateKey(cmd, dir))
		Expect(record.ItemID).To(Equal(testItemID))
	})

	It("stops a -resume of a cited card whose checkout moved", func() {
		repo, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		commitVersionTestFile(repo, "file.txt", "two\n")

		cmd := "echo hi"
		card := cardBound(cmd, repo, bound)
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions("", repo)
		opts.Resume = testItemID
		opts.ExpectOption = approveLabel
		code := run(ctx, opts)

		Expect(code).To(Equal(exitVersionMoved))
		Expect(run_.calls).To(BeEmpty())
		Expect(stdoutOf(opts)).To(ContainSubstring("VERSION MOVED: " + testItemID))
	})

	It("refuses a card whose version line is unreadable", func() {
		cmd := "echo hi"
		card := answeredCard(cmd, dir, approveLabel)
		card.Payload = pkg.Payload(
			renderPayload(cmd, dir, "") + "\nversion: nonsense",
		)
		store.postFunc = func(context.Context, pkg.PushRequest) (pkg.Item, error) {
			return pkg.Item{ItemID: pkg.ItemID(testItemID)}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }

		opts := newOptions(cmd, dir)
		code := run(ctx, opts)

		Expect(code).To(Equal(exitRefused))
		Expect(run_.calls).To(BeEmpty())
		Expect(stdoutOf(opts)).To(ContainSubstring("unreadable version line"))
	})
})

var _ = Describe("version binding in the executor", func() {
	var (
		ctx   context.Context
		dir   string
		store *fakeStore
		run_  *fakeRunner
		clock *fakeClock
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "approve-run-version-executor")
		Expect(err).NotTo(HaveOccurred())
		store = &fakeStore{}
		run_ = &fakeRunner{}
		clock = &fakeClock{now: time.Now()}
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	newOptions := func() options {
		return options{
			Interval: minInterval,
			StateDir: dir,
			Stdout:   &bytes.Buffer{},
			Stderr:   &bytes.Buffer{},
			Store:    store,
			Runner:   run_,
			Clock:    clock,
		}
	}
	outcomesOf := func() []pkg.DeliveryOutcome {
		out := make([]pkg.DeliveryOutcome, 0, len(store.attempts))
		for _, a := range store.attempts {
			out = append(out, a.Outcome)
		}
		return out
	}
	executorCard := func(cmd, cwd string, bound boundVersion) *pkg.Item {
		card := approveRunCard(cmd, cwd, approveLabel)
		card.Payload = pkg.Payload(renderPayloadBound(cmd, cwd, "", bound))
		return card
	}

	It("stops the executor's run when the cwd checkout moved after the card was asked", func() {
		repo, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		second := commitVersionTestFile(repo, "file.txt", "two\n")

		card := executorCard("echo hi", repo, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()

		executorPass(ctx, opts) // approved
		executorPass(ctx, opts) // accepted
		executorPass(ctx, opts) // accepted -> execute -> version stop

		Expect(run_.calls).To(BeEmpty())
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.FailedOutcome,
		}))
		last := store.attempts[len(store.attempts)-1]
		Expect(last.Reason).To(ContainSubstring(first))
		Expect(last.Reason).To(ContainSubstring(second))
		record := loadState(dir, stateKey("echo hi", repo))
		Expect(record.ExecStates[testItemID]).To(Equal(execStateVersionMoved))
		Expect(record.ItemID).To(BeEmpty())
		Expect(record.VersionStopped).To(ContainSubstring(first))

		// a later pass does nothing more
		executorPass(ctx, opts)
		Expect(run_.calls).To(BeEmpty())
		Expect(store.attempts).To(HaveLen(3))
	})

	It("keeps a newer card's citation when the executor stops an older card on a moved version", func() {
		repo, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		commitVersionTestFile(repo, "file.txt", "two\n")

		card := executorCard("echo hi", repo, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()
		key := stateKey("echo hi", repo)
		newerID := strings.Repeat("b", storeItemIDLen)
		Expect(saveState(ctx, dir, key, state{
			ItemID: newerID,
			Cmd:    "echo hi",
			Cwd:    repo,
		})).To(Succeed())

		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(BeEmpty())
		record := loadState(dir, key)
		Expect(record.ItemID).To(Equal(newerID), "the newer card's citation must survive")
		Expect(record.VersionStopped).NotTo(BeEmpty())
	})

	It("keeps the citation when the executor stops an unresolved remote version", func() {
		bound := boundVersion{
			Kind: versionKindRemote,
			Repo: "/nonexistent-version-repo-xyz",
			Ref:  "master",
			SHA:  strings.Repeat("a", 40),
		}
		card := executorCard("echo hi", dir, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()
		key := stateKey("echo hi", dir)
		Expect(saveState(ctx, dir, key, state{
			ItemID: testItemID,
			Cmd:    "echo hi",
			Cwd:    dir,
		})).To(Succeed())

		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(BeEmpty())
		last := store.attempts[len(store.attempts)-1]
		Expect(last.Reason).To(ContainSubstring("could not be resolved"))
		record := loadState(dir, key)
		Expect(record.ItemID).To(Equal(testItemID), "the citation stays on an unresolved version")
	})

	It("stops the executor's run when a tracked file changed after the card was asked", func() {
		repo, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())
		writeVersionTestFile(repo, "file.txt", "modified\n")
		current, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())

		card := executorCard("echo hi", repo, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()

		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(BeEmpty())
		last := store.attempts[len(store.attempts)-1]
		Expect(last.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(last.Reason).To(ContainSubstring(first + " clean"))
		Expect(last.Reason).To(ContainSubstring(first + " dirty " + current.Dirty))
	})

	It("runs once when the cwd checkout is unchanged", func() {
		repo, _ := newVersionGitRepo()
		bound, err := bindVersion(ctx, repo, versionSpec{})
		Expect(err).NotTo(HaveOccurred())

		card := executorCard("echo hi", repo, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()

		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(Equal([]string{"echo hi"}))
		Expect(outcomesOf()).To(Equal([]pkg.DeliveryOutcome{
			pkg.ApprovedOutcome, pkg.AcceptedOutcome, pkg.ExecutingOutcome, pkg.CompletedOutcome,
		}))
	})

	It("stops the executor's run when the bound remote ref moved after the card was asked", func() {
		remote, first := newVersionGitRepo()
		bound, err := bindVersion(ctx, remote, versionSpec{Repo: remote, Ref: "master"})
		Expect(err).NotTo(HaveOccurred())
		second := commitVersionTestFile(remote, "file.txt", "two\n")

		card := executorCard("echo hi", dir, bound)
		store.listFunc = func(context.Context) ([]pkg.Item, error) {
			return []pkg.Item{*card}, nil
		}
		store.getFunc = func(context.Context, pkg.ItemID) (*pkg.Item, error) { return card, nil }
		opts := newOptions()

		executorPass(ctx, opts)
		executorPass(ctx, opts)
		executorPass(ctx, opts)

		Expect(run_.calls).To(BeEmpty())
		last := store.attempts[len(store.attempts)-1]
		Expect(last.Outcome).To(Equal(pkg.FailedOutcome))
		Expect(last.Reason).To(ContainSubstring(first))
		Expect(last.Reason).To(ContainSubstring(second))
	})
})
