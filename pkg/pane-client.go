// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bborbe/errors"
)

// paneClientTimeout bounds one claude-wrapper pane request. The wrapper owns the
// WezTerm CLI, so an unresponsive wrapper must degrade to "no pane fact" rather
// than park the caller: the same bound the wrapper applies to its own subprocess.
const paneClientTimeout = 10 * time.Second

// PaneClient reaches WezTerm panes through the claude-wrapper HTTP API.
//
// It replaces the direct pane subprocesses this package used to run:
// claude-wrapper owns sessions and panes, so exactly one daemon drives a pane.
// The client implements PaneLister, PaneActivator and SessionJumper, and carries
// the text half the PaneTextWriter needs, so one value serves every consumer.
//
// ⚠️ The base URL is accepted only when it is a LOOPBACK http(s) URL — the same
// gate the wrapper client applies — because a pane id is only meaningful to the
// WezTerm on this host.
type PaneClient struct {
	baseURL string
	client  *http.Client
}

// NewPaneClient creates the client. An empty or non-loopback URL leaves baseURL
// empty, and every call then fails rather than driving a pane the caller did not
// name.
func NewPaneClient(rawURL string) *PaneClient {
	return &PaneClient{
		baseURL: normaliseWrapperURL(rawURL),
		client:  &http.Client{Timeout: paneClientTimeout},
	}
}

// List returns the live panes keyed by pane id.
//
// ⚠️ A failure is an error, never an empty map. "No panes" and "could not ask"
// are different facts, and only the first licenses a claim about a pane.
func (c *PaneClient) List(ctx context.Context) (map[int]Pane, error) {
	if c.baseURL == "" {
		return nil, errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	status, body, err := c.get(ctx, "/api/1.0/panes")
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list panes failed")
	}
	if status != http.StatusOK {
		return nil, errors.Errorf(ctx, "list panes answered %d", status)
	}
	var envelope struct {
		Panes []Pane `json:"panes"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.Wrap(ctx, err, "parse pane listing failed")
	}
	byID := make(map[int]Pane, len(envelope.Panes))
	for _, pane := range envelope.Panes {
		byID[pane.PaneID] = pane
	}
	return byID, nil
}

// SessionPaneResult is the wrapper's answer to "which pane holds this session's terminal".
type SessionPaneResult struct {
	PaneID int
	Found  bool
	Reason string
}

// SessionPane asks the wrapper which pane holds the session's terminal. The
// wrapper resolves a dtach-wrapped session through its dtach attach client, which
// the local tty-equality join cannot do.
func (c *PaneClient) SessionPane(
	ctx context.Context,
	sessionID string,
) (SessionPaneResult, error) {
	if c.baseURL == "" {
		return SessionPaneResult{}, errors.New(
			ctx,
			"no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)",
		)
	}
	path := "/api/1.0/sessions/" + url.PathEscape(sessionID) + "/pane"
	status, body, err := c.get(ctx, path)
	if err != nil {
		return SessionPaneResult{}, errors.Wrapf(ctx, err, "session pane %s failed", sessionID)
	}
	if status == http.StatusNotFound {
		var envelope struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &envelope)
		return SessionPaneResult{Found: false, Reason: envelope.Error.Message}, nil
	}
	if status != http.StatusOK {
		return SessionPaneResult{}, errors.Errorf(
			ctx,
			"session pane %s answered %d",
			sessionID,
			status,
		)
	}
	var envelope struct {
		PaneID string `json:"pane_id"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return SessionPaneResult{}, errors.Wrapf(
			ctx,
			err,
			"parse session pane %s failed",
			sessionID,
		)
	}
	paneID, err := strconv.Atoi(envelope.PaneID)
	if err != nil {
		return SessionPaneResult{}, errors.Wrapf(
			ctx,
			err,
			"session pane %s returned non-numeric pane_id %q",
			sessionID,
			envelope.PaneID,
		)
	}
	return SessionPaneResult{PaneID: paneID, Found: true}, nil
}

// Activate brings the pane forward through the wrapper's cross-window raise.
func (c *PaneClient) Activate(ctx context.Context, pane string) error {
	paneID, err := strconv.Atoi(pane)
	if err != nil {
		return errors.Wrapf(ctx, err, "pane %q is not a pane id", pane)
	}
	if c.baseURL == "" {
		return errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	status, err := c.post(ctx, "/api/1.0/panes/"+strconv.Itoa(paneID)+"/activate", nil)
	if err != nil {
		return errors.Wrapf(ctx, err, "activate pane %d failed", paneID)
	}
	if status == http.StatusNotFound {
		return errors.Errorf(ctx, "pane %d is not a live pane", paneID)
	}
	if status < 200 || status >= 300 {
		return errors.Errorf(ctx, "activate pane %d answered %d", paneID, status)
	}
	return nil
}

// JumpSession focuses the session's tab through the wrapper's session jump, which
// also finds a tab outside WezTerm.
func (c *PaneClient) JumpSession(ctx context.Context, sessionID string) error {
	if c.baseURL == "" {
		return errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	status, err := c.post(ctx, "/api/1.0/sessions/"+url.PathEscape(sessionID)+"/jump", nil)
	if err != nil {
		return errors.Wrapf(ctx, err, "jump to session %s failed", sessionID)
	}
	if status == http.StatusNotFound {
		return errors.Errorf(ctx, "no terminal shows session %s", sessionID)
	}
	if status < 200 || status >= 300 {
		return errors.Errorf(ctx, "jump to session %s answered %d", sessionID, status)
	}
	return nil
}

// SendText writes text into the pane WITHOUT submitting it. Enter is sent
// separately by the carrier, once the text is drawn.
func (c *PaneClient) SendText(ctx context.Context, pane int, text string) error {
	if c.baseURL == "" {
		return errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return errors.Wrapf(ctx, err, "encode send-text into pane %d failed", pane)
	}
	status, err := c.post(ctx, "/api/1.0/panes/"+strconv.Itoa(pane)+"/text", payload)
	if err != nil {
		return errors.Wrapf(ctx, err, "send-text into pane %d failed", pane)
	}
	if status < 200 || status >= 300 {
		return errors.Errorf(ctx, "send-text into pane %d answered %d", pane, status)
	}
	return nil
}

// ReadText returns the pane's visible text, with its escapes when escapes is set.
func (c *PaneClient) ReadText(ctx context.Context, pane int, escapes bool) (string, error) {
	if c.baseURL == "" {
		return "", errors.New(ctx, "no claude-wrapper configured (ATTENTION_WRAPPER_URL unset)")
	}
	path := "/api/1.0/panes/" + strconv.Itoa(pane) + "/text"
	if escapes {
		path += "?escapes=1"
	}
	status, body, err := c.get(ctx, path)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "read pane %d failed", pane)
	}
	if status != http.StatusOK {
		return "", errors.Errorf(ctx, "read pane %d answered %d", pane, status)
	}
	var envelope struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", errors.Wrapf(ctx, err, "parse pane %d text failed", pane)
	}
	return envelope.Text, nil
}

func (c *PaneClient) get(ctx context.Context, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, nil, errors.Wrapf(ctx, err, "build request for %s failed", path)
	}
	return c.do(req)
}

func (c *PaneClient) post(ctx context.Context, path string, body []byte) (int, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, reader)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "build request for %s failed", path)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, _, err := c.do(req)
	return status, err
}

func (c *PaneClient) do(req *http.Request) (int, []byte, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, errors.Wrapf(req.Context(), err, "%s %s failed", req.Method, req.URL.Path)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, errors.Wrapf(req.Context(), err, "read response failed")
	}
	return resp.StatusCode, raw, nil
}

// Compile-time guards: the client satisfies every pane surface it serves.
var (
	_ PaneLister    = (*PaneClient)(nil)
	_ PaneActivator = (*PaneClient)(nil)
	_ SessionJumper = (*PaneClient)(nil)
)
