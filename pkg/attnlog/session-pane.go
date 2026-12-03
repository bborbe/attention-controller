// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang/glog"
)

// sessionPaneTimeout bounds the ledger read the Stop branch makes before it
// decides whether the closer can be answered by keystroke.
//
// ⚠️ It is short on purpose. The Stop hook runs after every turn, so a slow
// board must not delay the turn end; and the failure direction is safe — a
// timeout reads as unprovable and the card is kept.
const sessionPaneTimeout = 2 * time.Second

// SessionPaneReader answers whether a session occupies a WezTerm pane.
//
// ⚠️ It reads the session ledger, NOT the event payload. The payload's `pane`
// comes from WEZTERM_PANE, which a headless worker INHERITS from its spawner —
// so a headless worker can carry a pane id it does not own, and keying on that
// field would keep publishing exactly the cards this exists to suppress. The
// ledger's `pane_id` is written for the session itself and is empty for a
// headless one.
//
// `known: false` means "no row", which the caller must treat as unprovable:
// the card is kept, matching the rule the owned-pane check already states — an
// unprovable pane is kept rather than stripped.
type SessionPaneReader interface {
	PaneOf(ctx context.Context, sessionID string) (paneID string, known bool)
}

// NewHTTPSessionPaneReader reads the ledger the board serves.
//
// The base URL defaults to ATTENTION_STORE_URL and then to the board's own
// default port, so the hook needs no configuration it does not already carry.
func NewHTTPSessionPaneReader(baseURL string) SessionPaneReader {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv("ATTENTION_STORE_URL")
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "http://localhost:18080"
	}
	return &httpSessionPaneReader{baseURL: strings.TrimRight(baseURL, "/")}
}

type httpSessionPaneReader struct {
	baseURL string
}

// sessionLedgerRow is the slice of a ledger entry this reader needs.
type sessionLedgerRow struct {
	SessionID string `json:"session_id"`
	PaneID    string `json:"pane_id"`
}

// PaneOf returns the session's pane id and whether a row was found.
//
// Every failure — no id, a transport error, a non-200, an unparseable body —
// answers `known: false`, so the caller keeps the card. The store's own 404 is
// the ordinary "never spawned" answer and is not logged.
func (r *httpSessionPaneReader) PaneOf(
	ctx context.Context,
	sessionID string,
) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, sessionPaneTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		r.baseURL+"/api/1.0/session-ledger/"+url.PathEscape(sessionID),
		nil,
	)
	if err != nil {
		return "", false
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		glog.V(3).Infof("attention-log: session ledger read failed for %s: %v", sessionID, err)
		return "", false
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return "", false
	}
	if response.StatusCode != http.StatusOK {
		glog.V(3).Infof(
			"attention-log: session ledger read for %s returned %d",
			sessionID,
			response.StatusCode,
		)
		return "", false
	}
	var row sessionLedgerRow
	if err := json.NewDecoder(response.Body).Decode(&row); err != nil {
		glog.V(3).Infof("attention-log: session ledger decode failed for %s: %v", sessionID, err)
		return "", false
	}
	return row.PaneID, true
}
