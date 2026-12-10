// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/golang/glog"
)

// sessionPageIndex maps a manager session to the goal or topic page whose
// `claude_session_id` frontmatter names it.
//
// ⚠️ It exists because the task index answers only half the question. A worker
// session is anchored to a task file, and the task file carries the `goals:`
// list the card's goal and topic are derived from. A MANAGER session anchors no
// task at all — it is stamped on a goal or topic page instead — so the task
// lookup misses and the card renders no vault link whatsoever. Measured on the
// live board 2026-12-09: 0 of 12 manager rows carried any link while 6 of 7
// worker rows did.
//
// ⚠️ It is built ONCE per board read, never per item. `goalScope.goalOf` and
// `topicPageNameOf` each scan their whole directory on every call, which is
// right for a routing decision made once per park and wrong for a provenance
// lookup made once per card.
//
// ⚠️ It is deliberately STRICTER than `goalOf`. That function resolves a
// routing tier, where picking one of several claims fails open — the fleet
// manager picks the card up. A rendered link has no such fallback: a guessed
// goal is a WRONG link, which the board's own rule forbids ("an unresolvable
// value is absent, never a stand-in"). So a session claimed by two pages
// resolves nothing here.
type SessionPageIndex struct {
	goals  map[string][]string
	topics map[string][]string
}

// NewSessionPageIndex reads both page directories and records every non-empty
// `claude_session_id` stamp against the page that carries it.
//
// An unreadable directory yields no claims from that directory — the same
// degradation the provenance resolver already applies to its other vault reads:
// a card loses a link, and nothing invents one.
func NewSessionPageIndex(vaultDir string) *SessionPageIndex {
	index := &SessionPageIndex{
		goals:  map[string][]string{},
		topics: map[string][]string{},
	}
	if vaultDir == "" {
		return index
	}
	index.collect(vaultDir, goalDirName, index.goals)
	index.collect(vaultDir, topicDirName, index.topics)
	return index
}

// collect appends every page in dir that stamps a session to into[session].
func (i *SessionPageIndex) collect(vaultDir, dir string, into map[string][]string) {
	entries, err := os.ReadDir(filepath.Join(vaultDir, dir))
	if err != nil {
		glog.V(2).Infof("session page index: read %s failed: %v", dir, err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(vaultDir, dir, entry.Name()))
		if err != nil {
			glog.V(2).Infof("session page index: read %s/%s failed: %v", dir, entry.Name(), err)
			continue
		}
		// ⚠️ Normalised through sweepGateOwnerID, never compared raw: the vault
		// writes both `claude_session_id: abc` and `claude_session_id: "abc"`,
		// and a raw comparison under-fires on the quoted form — silently.
		sessionID := sweepGateOwnerID(frontmatterValue(content, taskSessionKey))
		if sessionID == "" {
			continue
		}
		into[sessionID] = append(into[sessionID], strings.TrimSuffix(entry.Name(), ".md"))
	}
}

// Lookup returns the goal or topic page stamped with sessionID, and reports
// whether exactly one page claims it.
//
// Exactly one claim in total wins. Two goals, two topics, or one of each all
// resolve nothing: the session cannot be said to manage a single page, and a
// link is a claim about which body of work the card belongs to.
func (i *SessionPageIndex) Lookup(sessionID string) (goal string, topic string, ok bool) {
	if i == nil || sessionID == "" {
		return "", "", false
	}
	goals := i.goals[sessionID]
	topics := i.topics[sessionID]
	if len(goals)+len(topics) != 1 {
		return "", "", false
	}
	if len(goals) == 1 {
		return goals[0], "", true
	}
	return "", topics[0], true
}

// LookupPaths is Lookup with the vault-relative paths the board renders links
// from. Both halves are empty when nothing resolved — an unresolvable value is
// absent, never a stand-in.
func (i *SessionPageIndex) LookupPaths(
	sessionID string,
) (goalName, goalPath, topicName, topicPath string) {
	goal, topic, ok := i.Lookup(sessionID)
	if !ok {
		return "", "", "", ""
	}
	if goal != "" {
		return goal, goalDirName + "/" + goal + ".md", "", ""
	}
	return "", "", topic, topicDirName + "/" + topic + ".md"
}
