// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
)

// sessionRecordStreamEvent is what a change is sent as: a change signal naming
// the record, never the record itself.
//
// ⚠️ The shape is the contract's, not the attention stream's: the key is
// `session_id` rather than `item_id`, and the two fields are `type` and
// `session_id` only. A consumer that needs the fields reads them back by id when
// the event arrives — the event names a record, it is not the record.
type sessionRecordStreamEvent struct {
	// Type is `upsert` for a record that appeared or changed and `remove` for
	// one that left.
	Type string `json:"type"`
	// SessionID is the record this event is about.
	SessionID string `json:"session_id"`
}

// NewSessionRecordStreamHandler serves the record's live channel: a
// `text/event-stream` response that pushes a record when the store changes.
//
// ⚠️ Like the attention stream it is deliberately NOT wrapped in
// libhttp.NewJSONErrorHandler: that wrapper buffers the whole body and writes it
// once, which is fatal for a stream that must Flush() each event as it happens.
//
// The channel is server-to-client only. Observed writes keep going over the POST
// route, so nothing is ever read from this connection.
func NewSessionRecordStreamHandler(
	store pkg.SessionRecordStore,
	notifier pkg.AttentionChangeNotifier,
) http.Handler {
	return &sessionRecordStreamHandler{store: store, notifier: notifier}
}

type sessionRecordStreamHandler struct {
	store    pkg.SessionRecordStore
	notifier pkg.AttentionChangeNotifier
}

// ServeHTTP streams record changes until the client goes away.
func (h *sessionRecordStreamHandler) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	flusher, ok := resp.(http.Flusher)
	if !ok {
		http.Error(resp, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	changes, unsubscribe := h.notifier.Subscribe()
	defer unsubscribe()

	// ⚠️ libhttp's NewServer sets a 30-second WriteTimeout, and a write deadline is
	// fatal to a stream: once it passes the connection is killed mid-response,
	// EventSource silently reconnects, and the channel looks like it worked while
	// actually dropping and re-establishing every 30 seconds. Cleared for THIS
	// response rather than by raising the server's shared WriteTimeout.
	if err := http.NewResponseController(resp).SetWriteDeadline(time.Time{}); err != nil {
		glog.V(2).Infof("session-record stream write deadline not cleared: %v", err)
	}

	// Baseline BEFORE the headers go out, so a client that has received a
	// response is guaranteed to be attached and baselined. Flushing first would
	// leave a window in which a write is neither in the baseline nor delivered.
	baseline, err := h.fingerprints(ctx)
	if err != nil {
		glog.V(2).Infof("session-record stream baseline failed: %v", err)
		return
	}

	resp.Header().Set("Content-Type", "text/event-stream")
	resp.Header().Set("Cache-Control", "no-cache")
	resp.Header().Set("Connection", "keep-alive")
	resp.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-changes:
			if !open {
				return
			}
			next, err := h.fingerprints(ctx)
			if err != nil {
				glog.V(2).Infof("session-record stream push failed: %v", err)
				return
			}
			if err := pushSessionRecordDiff(ctx, resp, flusher, baseline, next); err != nil {
				glog.V(2).Infof("session-record stream push failed: %v", err)
				return
			}
			baseline = next
		}
	}
}

// fingerprints reads every record and returns its serialised form, keyed by
// session id.
//
// ⚠️ The fingerprint is the STORED record, not its projected view. The projection
// carries `age_seconds`, which rises with the wall clock, so fingerprinting the
// projection would make every tick look like a change and turn a quiet store into
// a stream that never stops talking. Every accepted write restamps `observed_at`,
// so the stored form changes exactly once per accepted write — which is the
// contract's "one event per changing write".
func (h *sessionRecordStreamHandler) fingerprints(
	ctx context.Context,
) (map[string]string, error) {
	records, err := h.store.List(ctx)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "list session records failed")
	}
	prints := make(map[string]string, len(records))
	for _, record := range records {
		payload, err := json.Marshal(record)
		if err != nil {
			return nil, errors.Wrapf(
				ctx, err, "marshal session record for '%s' failed", record.SessionID,
			)
		}
		prints[record.SessionID] = string(payload)
	}
	return prints, nil
}

// pushSessionRecordDiff sends what differs from the last set this stream
// applied, and adopts the new one.
func pushSessionRecordDiff(
	ctx context.Context,
	resp http.ResponseWriter,
	flusher http.Flusher,
	previous map[string]string,
	next map[string]string,
) error {
	for sessionID, fingerprint := range next {
		if prior, seen := previous[sessionID]; seen && prior == fingerprint {
			continue
		}
		if err := writeSessionRecordEvent(ctx, resp, flusher, sessionRecordStreamEvent{
			Type:      "upsert",
			SessionID: sessionID,
		}); err != nil {
			return errors.Wrapf(ctx, err, "write upsert for %s failed", sessionID)
		}
	}
	for sessionID := range previous {
		if _, still := next[sessionID]; still {
			continue
		}
		if err := writeSessionRecordEvent(ctx, resp, flusher, sessionRecordStreamEvent{
			Type:      "remove",
			SessionID: sessionID,
		}); err != nil {
			return errors.Wrapf(ctx, err, "write remove for %s failed", sessionID)
		}
	}
	return nil
}

// writeSessionRecordEvent frames one change as a server-sent event and flushes
// it, so a consumer sees it now rather than when a buffer fills.
//
// No keep-alive comment is sent on an idle channel: this service is bound to the
// loopback interface with no proxy in front of it, and an idle stream is required
// to be silent — a heartbeat would be a message on a channel whose whole claim is
// that nothing is sent until the store changes.
func writeSessionRecordEvent(
	ctx context.Context,
	resp http.ResponseWriter,
	flusher http.Flusher,
	event sessionRecordStreamEvent,
) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return errors.Wrap(ctx, err, "marshal event failed")
	}
	if _, err := resp.Write([]byte("data: ")); err != nil {
		return errors.Wrap(ctx, err, "write event failed")
	}
	if _, err := resp.Write(payload); err != nil {
		return errors.Wrap(ctx, err, "write event failed")
	}
	if _, err := resp.Write([]byte("\n\n")); err != nil {
		return errors.Wrap(ctx, err, "write event failed")
	}
	flusher.Flush()
	return nil
}
