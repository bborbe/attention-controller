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
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg/vaultapi"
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

// pageStampTimeout bounds the vault-api lookup the producer-kind resolution
// runs, so a wedged vault-api does not stall a producer mid-turn.
const pageStampTimeout = 3 * time.Second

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
// as its manager. The pages come from vault-api's typed goal and topic lists
// (`claude_session_id`, `vault`) — no page is opened and no frontmatter is
// parsed here. An unreachable vault-api is an empty answer (safe direction).
func pageDeclaresManager(sessionID string) bool {
	key := strings.ToLower(strings.TrimSpace(sessionID))
	if key == "" {
		return false
	}
	root := expandHome(obsidianRoot())
	if root == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pageStampTimeout)
	defer cancel()
	baseURL := vaultAPIURL()
	secret := strings.TrimSpace(os.Getenv("VAULT_API_SECRET"))
	vaults, err := vaultapi.ListVaults(ctx, baseURL, secret)
	if err != nil {
		return false
	}
	allowed := map[string]bool{}
	for _, vault := range vaultsUnderRoot(vaults, root) {
		allowed[vault.Name] = true
	}
	if len(allowed) == 0 {
		return false
	}
	client := vaultapi.NewClient(baseURL, secret)
	goals, err := client.ListGoals(ctx)
	if err != nil {
		return false
	}
	for _, goal := range goals {
		if allowed[goal.Vault] && pageStampsSessionID(goal.ClaudeSessionID, key) {
			return true
		}
	}
	topics, err := client.ListTopics(ctx)
	if err != nil {
		return false
	}
	for _, topic := range topics {
		if allowed[topic.Vault] && pageStampsSessionID(topic.ClaudeSessionID, key) {
			return true
		}
	}
	return false
}

// pageStampsSessionID reports whether a vault-api list item's
// claude_session_id matches the lowercased session key.
func pageStampsSessionID(stamp, key string) bool {
	return strings.ToLower(strings.Trim(strings.TrimSpace(stamp), `"'`)) == key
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
