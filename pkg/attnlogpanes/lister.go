// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package attnlogpanes reads the live pane listing for the attention-log hook's
// owned-pane check. It reaches claude-wrapper's pane route over HTTP rather than
// shelling out to `wezterm cli`: claude-wrapper owns sessions and panes, so
// exactly one daemon drives a pane. It lives outside `pkg/attnlog` so the hook's
// hot path and the writer package carry no HTTP client of their own; the lister
// is consulted only when an item opens.
package attnlogpanes

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/attnlog"
)

const (
	// listTimeout bounds one pane listing request.
	listTimeout = 5 * time.Second
)

// New creates a pane lister over the claude-wrapper pane route. An empty base URL
// leaves every listing failing rather than reading an empty fleet.
func New(baseURL string) attnlog.PaneLister {
	return &lister{baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/")}
}

type lister struct {
	baseURL string
}

// ListPanes returns pane id -> title, or an error when the listing could not be
// read. An unreadable listing is not an empty one: the caller keeps the pane
// rather than eliminating it on a question it never got answered.
func (l *lister) ListPanes() (map[int]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()
	if l.baseURL == "" {
		return nil, errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.baseURL+"/api/1.0/panes", nil)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "build pane listing request failed")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list panes failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf(ctx, "list panes answered %d", resp.StatusCode)
	}
	var envelope struct {
		Panes []struct {
			PaneID int    `json:"pane_id"`
			Title  string `json:"title"`
		} `json:"panes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, errors.Wrap(ctx, err, "parse pane listing failed")
	}
	titles := make(map[int]string, len(envelope.Panes))
	for _, pane := range envelope.Panes {
		titles[pane.PaneID] = pane.Title
	}
	return titles, nil
}
