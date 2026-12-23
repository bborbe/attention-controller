// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("classifier deadlines", func() {
	// newClassifierFile writes an executable stub the resolver accepts as a
	// configured classifier path.
	newClassifierFile := func() string {
		path := filepath.Join(GinkgoT().TempDir(), "claude-wrapper")
		Expect(os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755)).To(Succeed())
		return path
	}

	It("gives the permission tierer the longer permission-tier deadline", func() {
		tierer := NewDefaultPermissionTierer(newClassifierFile())
		Expect(tierer).NotTo(BeNil())
		concrete, ok := tierer.(*routineBashClassifier)
		Expect(ok).To(BeTrue())
		Expect(concrete.timeout).To(Equal(PermissionTierTimeout))
		Expect(PermissionTierTimeout).To(BeNumerically(">", RoutineBashClassifierTimeout),
			"a deadline hit routes a manager-rated card to the operator, so the card path needs more than the settle arm's bound")
	})

	It("keeps the settle arm on the short deadline", func() {
		policy := NewDefaultRoutinePolicy(newClassifierFile())
		concrete, ok := policy.(*routinePolicy)
		Expect(ok).To(BeTrue())
		classifier, ok := concrete.classifier.(*routineBashClassifier)
		Expect(ok).To(BeTrue())
		Expect(classifier.timeout).To(Equal(RoutineBashClassifierTimeout))
	})
})
