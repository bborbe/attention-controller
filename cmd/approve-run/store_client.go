// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	berrors "github.com/bborbe/errors"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// httpStoreClient is the loopback HTTP implementation of storeClient.
type httpStoreClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// newHTTPStoreClient creates the store client. timeout is a parameter rather
// than the package constant so a spec can drive the cap instead of sleeping past
// the real one.
func newHTTPStoreClient(baseURL, token string, timeout time.Duration) storeClient {
	return &httpStoreClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: timeout},
	}
}

// headers returns the request headers, adding the bearer token when set.
func (c *httpStoreClient) headers() map[string]string {
	headers := map[string]string{"Accept": "application/json"}
	if c.token != "" {
		headers["Authorization"] = "Bearer " + c.token
	}
	return headers
}

// Post pushes one card and returns the stored item.
func (c *httpStoreClient) Post(ctx context.Context, request pkg.PushRequest) (pkg.Item, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return pkg.Item{}, berrors.Wrap(ctx, err, "encode push request failed")
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/1.0/attention",
		strings.NewReader(string(payload)),
	)
	if err != nil {
		return pkg.Item{}, berrors.Wrap(ctx, err, "build push request failed")
	}
	for key, value := range c.headers() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		glog.V(2).Infof("attention store POST failed: %v", err)
		return pkg.Item{}, berrors.Wrap(ctx, err, "push to attention store failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pkg.Item{}, berrors.Wrapf(
			ctx,
			errors.New("unexpected status"),
			"push returned %d",
			resp.StatusCode,
		)
	}
	var item pkg.Item
	if err := decode(ctx, resp.Body, &item); err != nil {
		return pkg.Item{}, berrors.Wrap(ctx, err, "decode pushed item failed")
	}
	return item, nil
}

// Get reads one item by id. A 404 returns pkg.ErrItemNotFound unwrapped, so a
// caller's errors.Is is exact.
func (c *httpStoreClient) Get(ctx context.Context, itemID pkg.ItemID) (*pkg.Item, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+"/api/1.0/attention/"+url.PathEscape(itemID.String()),
		nil,
	)
	if err != nil {
		return nil, berrors.Wrap(ctx, err, "build get request failed")
	}
	for key, value := range c.headers() {
		req.Header.Set(key, value)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		glog.V(2).Infof("attention store GET failed: %v", err)
		return nil, berrors.Wrap(ctx, err, "get from attention store failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, pkg.ErrItemNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, berrors.Wrapf(
			ctx,
			errors.New("unexpected status"),
			"get returned %d",
			resp.StatusCode,
		)
	}
	var item pkg.Item
	if err := decode(ctx, resp.Body, &item); err != nil {
		return nil, berrors.Wrap(ctx, err, "decode item failed")
	}
	return &item, nil
}

// Delivery reads the card's derived delivery report from the attempt route.
func (c *httpStoreClient) Delivery(
	ctx context.Context,
	itemID pkg.ItemID,
) (*pkg.DeliveryReport, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+"/api/1.0/attention/"+url.PathEscape(itemID.String())+"/attempt",
		nil,
	)
	if err != nil {
		return nil, berrors.Wrap(ctx, err, "build delivery request failed")
	}
	for key, value := range c.headers() {
		req.Header.Set(key, value)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		glog.V(2).Infof("attention store DELIVERY failed: %v", err)
		return nil, berrors.Wrap(ctx, err, "read delivery report failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, berrors.Wrapf(
			ctx,
			errors.New("unexpected status"),
			"delivery returned %d",
			resp.StatusCode,
		)
	}
	var report pkg.DeliveryReport
	if err := decode(ctx, resp.Body, &report); err != nil {
		return nil, berrors.Wrap(ctx, err, "decode delivery report failed")
	}
	return &report, nil
}

// List reads the store's open items (answered ones included) from the read
// route.
func (c *httpStoreClient) List(ctx context.Context) ([]pkg.Item, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+"/api/1.0/attention",
		nil,
	)
	if err != nil {
		return nil, berrors.Wrap(ctx, err, "build list request failed")
	}
	for key, value := range c.headers() {
		req.Header.Set(key, value)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		glog.V(2).Infof("attention store LIST failed: %v", err)
		return nil, berrors.Wrap(ctx, err, "list from attention store failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, berrors.Wrapf(
			ctx,
			errors.New("unexpected status"),
			"list returned %d",
			resp.StatusCode,
		)
	}
	var items []pkg.Item
	if err := decode(ctx, resp.Body, &items); err != nil {
		return nil, berrors.Wrap(ctx, err, "decode item list failed")
	}
	glog.V(2).Infof("attention store LIST ok: %d items", len(items))
	return items, nil
}

// RecordAttempt posts this client's delivery observation to the attempt route.
//
// ⚠️ The route rejects an empty carrier and an unknown outcome, so a caller
// learns its write was refused from the response rather than from a record it
// cannot read back. A non-2xx is returned as an error so the caller can log it
// and continue: the command has already been committed to, and a missing
// record only costs the duplicate-delivery guard, never the run itself.
func (c *httpStoreClient) RecordAttempt(
	ctx context.Context,
	itemID pkg.ItemID,
	carrier string,
	outcome pkg.DeliveryOutcome,
	reason string,
	targetSession string,
	executedBy string,
	expectedAnsweredAt *libtime.DateTime,
) error {
	payload, err := json.Marshal(struct {
		Carrier            string              `json:"carrier"`
		Outcome            pkg.DeliveryOutcome `json:"outcome"`
		Reason             string              `json:"reason"`
		TargetSession      string              `json:"target_session"`
		ExecutedBy         string              `json:"executed_by"`
		ExpectedAnsweredAt *libtime.DateTime   `json:"expected_answered_at,omitempty"`
	}{carrier, outcome, reason, targetSession, executedBy, expectedAnsweredAt})
	if err != nil {
		return berrors.Wrap(ctx, err, "encode attempt request failed")
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/1.0/attention/"+url.PathEscape(itemID.String())+"/attempt",
		strings.NewReader(string(payload)),
	)
	if err != nil {
		return berrors.Wrap(ctx, err, "build attempt request failed")
	}
	for key, value := range c.headers() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return berrors.Wrap(ctx, err, "record attempt failed")
	}
	defer resp.Body.Close()
	// ⚠️ 409 is ErrAnswerSuperseded: the card was reopened since this approval was
	// read, so the receipt must not settle it and the caller must not run the
	// command. It is not a transient — retrying would post the same stale receipt.
	if resp.StatusCode == http.StatusConflict {
		return errAnswerSuperseded
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return berrors.Wrapf(
			ctx,
			errors.New("unexpected status"),
			"attempt returned %d",
			resp.StatusCode,
		)
	}
	// ⚠️ A conditional receipt must be CONFIRMED by the board. An older board
	// ignores expected_answered_at and returns a plain 200 without this header;
	// treating that as success would let it settle a reopened card by item ID.
	if expectedAnsweredAt != nil &&
		resp.Header.Get(pkg.ConditionalReceiptHeader) != pkg.ConditionalReceiptHonored {
		return errConditionalUnconfirmed
	}
	return nil
}

// decode reads a bounded response body into target.
func decode(ctx context.Context, body io.Reader, target any) error {
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return berrors.Wrap(ctx, err, "read body failed")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return berrors.Wrap(ctx, err, "unmarshal body failed")
	}
	return nil
}
