// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"strings"

	"github.com/bborbe/errors"
)

// SubjectKind is the kind of vault page a card's subject names.
type SubjectKind string

const (
	// SubjectTask names a page under `25 Tasks/`.
	SubjectTask SubjectKind = "task"
	// SubjectGoal names a page under `24 Goals/`.
	SubjectGoal SubjectKind = "goal"
	// SubjectTopic names a page under `23 Topics/`.
	SubjectTopic SubjectKind = "topic"
)

// SubjectKinds lists every legal kind.
var SubjectKinds = []SubjectKind{SubjectTask, SubjectGoal, SubjectTopic}

// Validate reports whether the kind is one of SubjectKinds.
func (k SubjectKind) Validate() error {
	if ContainsSubjectKind(SubjectKinds, k) {
		return nil
	}
	return errors.Errorf(context.Background(), "unknown subject kind %q", string(k))
}

// ContainsSubjectKind reports whether kinds holds kind.
func ContainsSubjectKind(kinds []SubjectKind, kind SubjectKind) bool {
	for _, candidate := range kinds {
		if candidate == kind {
			return true
		}
	}
	return false
}

// Subject names what a card is ABOUT when that is not the session that raised
// it — the row a manager's flagged-blocker card refers to, for instance.
//
// ⚠️ It carries a NAME, never a path. The controller builds the vault path at
// render time, so a page renamed or deleted since the push renders no link
// rather than a wrong one, and a producer-supplied path can never be injected
// into an `obsidian://` href. See [[Attention Item Schema]] § Fields and the
// 2026-12-09 amendment to silence 24.
type Subject struct {
	// Kind is the vault page's kind.
	Kind SubjectKind `json:"kind"`
	// Vault is the vault the page lives in. A subject naming a vault other than
	// the configured one resolves no link: the board renders only what it can
	// open.
	Vault string `json:"vault"`
	// Name is the page title, without directory or extension.
	Name string `json:"name"`
}

// Validate rejects a subject the controller cannot safely render.
//
// ⚠️ The name check is the injection guard: a title is a filename under the
// vault, so a separator or a parent segment would let a producer address a file
// outside the three page directories.
func (s Subject) Validate() error {
	if err := s.Kind.Validate(); err != nil {
		return errors.Wrapf(context.Background(), err, "subject kind invalid")
	}
	if strings.TrimSpace(s.Vault) == "" {
		return errors.New(context.Background(), "subject vault must not be empty")
	}
	name := strings.TrimSpace(s.Name)
	if name == "" {
		return errors.New(context.Background(), "subject name must not be empty")
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return errors.Errorf(
			context.Background(),
			"subject name %q must be a bare page title",
			s.Name,
		)
	}
	return nil
}
