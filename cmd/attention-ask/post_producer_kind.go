// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"
)

// sessionRoleLedgerTimeout mirrors session-role.py's ATTENTION_SESSION_ROLE_TIMEOUT
// default (3 s): a wedged store must not stall a producer mid-turn. A
// malformed or non-positive value falls back to the default.
func sessionRoleLedgerTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("ATTENTION_SESSION_ROLE_TIMEOUT"))
	if raw == "" {
		return 3 * time.Second
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || seconds <= 0 {
		return 3 * time.Second
	}
	return time.Duration(seconds * float64(time.Second))
}

// pageStampDirs are the directories whose goal/topic pages may declare their
// manager's session id — ported from session-role.py's PAGE_STAMP_DIRS.
var pageStampDirs = []string{"24 Goals", "23 Goals", "23 Topics"}

// pageStampPattern matches the `claude_session_id:` FRONTMATTER FIELD, not a
// bare substring: a page mentions a session id in Progress or metrics_sessions,
// and matching those would label a worker's card `manager`.
var pageStampPattern = regexp.MustCompile(
	`(?m)^claude_session_id:\s*["']?([0-9a-fA-F-]{36})`,
)

// producerKindFor resolves the kind to post: the declared value, or the
// session's ledger role / page stamp — ported from attention-ask.py's
// producer_kind_for and session-role.py's resolve_producer_kind.
//
// Keyed on producerID — the session the item is ABOUT — never on the invoking
// process. Fail-open: an unreachable ledger or unreadable vault resolves
// `session`, the value every producer emitted before this resolution existed.
func producerKindFor(cfg config, producerID, declared string) string {
	declared = strings.TrimSpace(declared)
	if declared != "" && declared != "session" {
		return declared
	}
	sessionID := strings.TrimSpace(producerID)
	if sessionID == "" {
		return "session"
	}
	if ledgerRole(cfg, sessionID) == "manager" {
		return "manager"
	}
	if pageDeclaresManager(sessionID) {
		return "manager"
	}
	return "session"
}

// ledgerRole reads the session-ledger row's `role` for sessionID. Any failure
// returns "" — the same "no declared role" answer as a 404 or dead store.
func ledgerRole(cfg config, sessionID string) string {
	timeout := sessionRoleLedgerTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext( // #nosec G704 -- host is trusted env config; sessionID is path-escaped
		ctx,
		http.MethodGet,
		cfg.baseURL+"/api/1.0/session-ledger/"+url.PathEscape(sessionID),
		nil,
	)
	if err != nil {
		return ""
	}
	request.Header.Set("Accept", "application/json")
	if cfg.token != "" {
		request.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	client := &http.Client{Timeout: timeout}
	response, err := client.Do(request) // #nosec G704 -- request host is trusted env config
	if err != nil {
		glog.V(2).Infof(
			"job=attention-ask action=session_role session=%s ok=false err=%v",
			sessionID, err,
		)
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	glog.V(2).Infof(
		"job=attention-ask action=session_role session=%s status=%d",
		sessionID, response.StatusCode,
	)
	if response.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return ""
	}
	var row struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(body, &row); err != nil {
		return ""
	}
	return strings.TrimSpace(row.Role)
}

// pageDeclaresManager reports whether a goal or topic page stamps sessionID
// as its manager. An unreadable root is an empty answer (safe direction).
func pageDeclaresManager(sessionID string) bool {
	key := strings.ToLower(sessionID)
	root := expandHome(obsidianRoot())
	if root == "" {
		return false
	}
	vaults, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, vault := range vaults {
		if !vault.IsDir() {
			continue
		}
		if vaultDeclaresManager(filepath.Join(root, vault.Name()), key) {
			return true
		}
	}
	return false
}

// vaultDeclaresManager scans one vault's goal and topic directories.
func vaultDeclaresManager(vaultPath, key string) bool {
	for _, sub := range pageStampDirs {
		if dirDeclaresManager(filepath.Join(vaultPath, sub), key) {
			return true
		}
	}
	return false
}

// dirDeclaresManager scans one directory's markdown pages for the stamp.
func dirDeclaresManager(directory, key string) bool {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		if pageStampsSession(filepath.Join(directory, entry.Name()), key) {
			return true
		}
	}
	return false
}

// expandHome expands a leading `~` or `~/`, matching Python's os.path.expanduser.
func expandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

// pageStampsSession reads a page's first 600 bytes and reports whether its
// frontmatter stamps sessionID.
func pageStampsSession(path, key string) bool {
	file, err := os.Open(path) // #nosec G304 -- path is a scanned vault page
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	head, err := io.ReadAll(io.LimitReader(file, 600))
	if err != nil {
		return false
	}
	match := pageStampPattern.FindSubmatch(head)
	if len(match) < 2 {
		return false
	}
	return strings.ToLower(string(match[1])) == key
}
