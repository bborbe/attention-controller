// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	libboltkv "github.com/bborbe/boltkv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// A vault-path claim must resolve through vault-api, never os.Stat on the
// vault: a live fs_usage trace of the daemon showed 8 lstat64 hits on
// `25 Tasks/...` paths from EvidenceObserved's os.Stat (2026-12-16).
var _ = Describe("Evidence probe vault-path claims", func() {
	var ctx context.Context
	var vaultDir string
	var claim string

	BeforeEach(func() {
		ctx = context.Background()
		vaultDir = GinkgoT().TempDir()
		taskDir := filepath.Join(vaultDir, "25 Tasks")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		claim = filepath.Join(taskDir, "Demo Task.md")
		Expect(os.WriteFile(claim, []byte("---\n---\n"), 0o644)).To(BeNil())
	})

	It("resolves a vault-path claim through vault-api", func() {
		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(pkg.EvidenceObserved(ctx, claim, nil, vault)).To(BeTrue())
		Expect(lookup.PageExistsCallCount()).To(Equal(1))
		_, vaultArg, pathArg := lookup.PageExistsArgsForCall(0)
		Expect(vaultArg).To(Equal("private-personal"))
		Expect(pathArg).To(Equal("25 Tasks/Demo Task.md"))
	})

	// The file EXISTS on disk and the lookup answers false: the probe must trust
	// vault-api, not stat the vault file — an os.Stat would answer true here.
	It("does not stat the vault file when vault-api reports the page absent", func() {
		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(false, nil)
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(pkg.EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
		Expect(
			lookup.PageExistsCallCount(),
		).To(Equal(1), "the lookup is what answered, not os.Stat")
	})

	It("treats a failed vault-api lookup as unobserved", func() {
		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(false, errors.New("vault-api down"))
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(pkg.EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
	})

	It("never stats a vault path when no vault-api lookup is configured", func() {
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", nil)

		Expect(pkg.EvidenceObserved(ctx, claim, nil, vault)).To(BeFalse())
	})

	It("never stats the vault root itself", func() {
		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(pkg.EvidenceObserved(ctx, vaultDir, nil, vault)).To(BeFalse())
		Expect(lookup.PageExistsCallCount()).To(Equal(0))
	})

	It("still stats an absolute path outside the vault root", func() {
		outside := filepath.Join(GinkgoT().TempDir(), "build.log")
		Expect(os.WriteFile(outside, []byte("ok"), 0o644)).To(BeNil())
		lookup := &mocks.PageLookup{}
		vault := pkg.NewEvidenceVault(vaultDir, "private-personal", lookup)

		Expect(pkg.EvidenceObserved(ctx, outside, nil, vault)).To(BeTrue())
		Expect(
			lookup.PageExistsCallCount(),
		).To(Equal(0), "a path outside the vault is not a vault page")
	})

	It("routes a claim naming the canonical path of a symlinked vault root", func() {
		realVault := GinkgoT().TempDir()
		taskDir := filepath.Join(realVault, "25 Tasks")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		Expect(
			os.WriteFile(filepath.Join(taskDir, "Demo Task.md"), []byte("---\n---\n"), 0o644),
		).To(BeNil())
		linkVault := filepath.Join(GinkgoT().TempDir(), "vault-link")
		Expect(os.Symlink(realVault, linkVault)).To(BeNil())
		canonical, err := filepath.EvalSymlinks(realVault)
		Expect(err).To(BeNil())

		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)
		vault := pkg.NewEvidenceVault(linkVault, "private-personal", lookup)

		Expect(
			pkg.EvidenceObserved(
				ctx, filepath.Join(canonical, "25 Tasks", "Demo Task.md"), nil, vault,
			),
		).To(BeTrue())
		Expect(lookup.PageExistsCallCount()).To(Equal(1))
		_, _, pathArg := lookup.PageExistsArgsForCall(0)
		Expect(pathArg).To(Equal("25 Tasks/Demo Task.md"))
	})

	It("resolves the canonical root lazily when the vault target is absent at boot", func() {
		realVault := GinkgoT().TempDir()
		taskDir := filepath.Join(realVault, "25 Tasks")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		Expect(
			os.WriteFile(filepath.Join(taskDir, "Demo Task.md"), []byte("---\n---\n"), 0o644),
		).To(BeNil())
		linkVault := filepath.Join(GinkgoT().TempDir(), "vault-link")

		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)
		// Constructed while the link target does not exist yet: EvalSymlinks fails
		// at construction and the canonical root must be resolved lazily.
		vault := pkg.NewEvidenceVault(linkVault, "private-personal", lookup)
		Expect(os.Symlink(realVault, linkVault)).To(BeNil())
		canonical, err := filepath.EvalSymlinks(realVault)
		Expect(err).To(BeNil())

		Expect(
			pkg.EvidenceObserved(
				ctx, filepath.Join(canonical, "25 Tasks", "Demo Task.md"), nil, vault,
			),
		).To(BeTrue())
		Expect(lookup.PageExistsCallCount()).To(Equal(1))
		_, _, pathArg := lookup.PageExistsArgsForCall(0)
		Expect(pathArg).To(Equal("25 Tasks/Demo Task.md"))
	})

	It("routes a claim under a vault dir that did not exist at construction", func() {
		missingVault := filepath.Join(GinkgoT().TempDir(), "not-yet-created")
		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)
		vault := pkg.NewEvidenceVault(missingVault, "private-personal", lookup)

		Expect(
			pkg.EvidenceObserved(
				ctx, filepath.Join(missingVault, "25 Tasks", "Demo Task.md"), nil, vault,
			),
		).To(BeTrue())
		Expect(lookup.PageExistsCallCount()).To(Equal(1))
		_, _, pathArg := lookup.PageExistsArgsForCall(0)
		Expect(pathArg).To(Equal("25 Tasks/Demo Task.md"))
	})
})

var _ = Describe("Evidence sweep with a vault-path claim", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("closes a parked item when vault-api reports its vault-path claim exists", func() {
		vaultDir := GinkgoT().TempDir()
		taskDir := filepath.Join(vaultDir, "notes")
		Expect(os.MkdirAll(taskDir, 0o755)).To(BeNil())
		// No spaces in the path: the free-text claim extractor stops at
		// whitespace, and this spec is about the store passing its vault through,
		// not about claim extraction.
		claim := filepath.Join(taskDir, "Demo-Task.md")
		Expect(os.WriteFile(claim, []byte("---\n---\n"), 0o644)).To(BeNil())

		lookup := &mocks.PageLookup{}
		lookup.PageExistsReturns(true, nil)

		db, err := libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		DeferCleanup(func() { Expect(db.Close()).To(BeNil()) })
		liveness := &mocks.SessionLivenessChecker{}
		liveness.IsLiveReturns(true)
		store := pkg.NewAttentionStore(
			db,
			pkg.NewItemIDGenerator(),
			liveness,
			libtime.NewCurrentDateTime(),
			libtime.Duration(15*60*1e9),
			pkg.WithEvidenceVault(
				pkg.NewEvidenceVault(vaultDir, "private-personal", lookup),
			),
		)

		item, err := store.Push(ctx, pkg.PushRequest{
			ProducerID:      "session-a",
			ProducerKind:    pkg.SessionProducerKind,
			LivenessRef:     pkg.LivenessRef("session:session-a"),
			DedupKey:        "question-evidence-vault",
			InterruptClass:  "pick",
			Payload:         "Did the flip land?",
			AnswerMechanism: pkg.MessageAnswerMechanism,
			Options: pkg.AnswerOptions{
				{Label: "done — reviewed and flipped both", Recommended: true},
				{Label: "not yet"},
			},
		})
		Expect(err).To(BeNil())

		_, err = store.Answer(ctx, item.ItemID, "attention-board", "", "", &pkg.Answer{
			Kind:  pkg.TextAnswerKind,
			Value: "done " + claim,
		}, nil, nil)
		Expect(err).To(BeNil())

		_, err = store.SweepAnswered(ctx, libtime.Duration(15*60*1e9))
		Expect(err).To(BeNil())

		got, err := store.Get(ctx, item.ItemID)
		Expect(err).To(BeNil())
		Expect(got.State).To(Equal(pkg.AnsweredState))
		Expect(lookup.PageExistsCallCount()).To(Equal(1))
		_, vaultArg, pathArg := lookup.PageExistsArgsForCall(0)
		Expect(vaultArg).To(Equal("private-personal"))
		Expect(pathArg).To(Equal("notes/Demo-Task.md"))
	})
})
