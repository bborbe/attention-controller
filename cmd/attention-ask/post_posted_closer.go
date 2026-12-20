// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// recordPostedCloser names the closer line a posted card corresponds to, for
// the hook's Stop branch — ported from attention-ask.py's record_posted_closer.
//
// A session that posts a card and then ends its turn with the same ask on its
// closer line would otherwise produce two store items: this card's declared
// dedup key and the hook's derived sha256 echo key, which can never collide.
// Writing <sid>.posted.json supplies the identity the hook cannot derive.
//
// Best-effort by design: a write failure still leaves the card posted, and the
// hook falls back to its pre-change behaviour rather than a wrong suppression.
// Written under BOTH producerID and CLAUDE_CODE_SESSION_ID when they differ,
// because the hook keys on its session_id and the feed keys on producer_id.
func recordPostedCloser(producerID, closer, dedupKey, itemID string) {
	if closer == "" {
		return
	}
	keys := []string{
		strings.TrimSpace(producerID),
		strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")),
	}
	seen := map[string]bool{}
	for _, key := range keys {
		if !validPostedCloserKey(key) || seen[key] {
			continue
		}
		seen[key] = true
		writePostedCloser(key, closer, dedupKey, itemID)
	}
}

// validPostedCloserKey rejects a key that would escape the state directory —
// the same safeguard attnlog's validSessionID applies: the key is
// producer-supplied and becomes part of a file name.
func validPostedCloserKey(key string) bool {
	if key == "" {
		return false
	}
	if strings.ContainsAny(key, `/\`) {
		return false
	}
	return !strings.Contains(key, "..")
}

// writePostedCloser atomically writes one <key>.posted.json record.
func writePostedCloser(key, closer, dedupKey, itemID string) {
	stateDir := attentionStateDir()
	if stateDir == "" {
		return
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		glog.V(2).Infof(
			"job=attention-ask action=posted_closer ok=false err=%v", err,
		)
		return
	}
	path := filepath.Join(stateDir, key+".posted.json")
	tmp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	record := postedCloserRecord{
		Closer:   closer,
		DedupKey: dedupKey,
		TS:       float64(libtime.NewCurrentDateTime().Now().Time().UnixNano()) / 1e9,
		ItemID:   itemID,
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil { // #nosec G703 -- path is the attention state dir plus a session key
		glog.V(2).Infof(
			"job=attention-ask action=posted_closer ok=false err=%v", err,
		)
		return
	}
	if err := os.Rename(tmp, path); err != nil { // #nosec G703 -- path is the attention state dir plus a session key
		_ = os.Remove(tmp)
		glog.V(2).Infof(
			"job=attention-ask action=posted_closer ok=false err=%v", err,
		)
		return
	}
	glog.V(2).Infof("job=attention-ask action=posted_closer key=%s ok=true", key)
}

// postedCloserRecord is the JSON record the Stop hook reads.
type postedCloserRecord struct {
	Closer   string  `json:"closer"`
	DedupKey string  `json:"dedup_key"`
	TS       float64 `json:"ts"`
	ItemID   string  `json:"item_id,omitempty"`
}

// attentionStateDir resolves the hook's attention state directory, matching
// attention-log.py's resolution.
func attentionStateDir() string {
	if dir := strings.TrimSpace(os.Getenv("ATTENTION_STATE_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "state", "attention")
}
