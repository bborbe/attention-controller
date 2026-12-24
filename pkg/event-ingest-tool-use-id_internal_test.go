// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// toolUseIDStore records the requests the sink pushes.
type toolUseIDStore struct {
	requests []PushRequest
}

func (s *toolUseIDStore) Push(_ context.Context, request PushRequest) (*Item, error) {
	s.requests = append(s.requests, request)
	return &Item{ItemID: ItemID("store-1")}, nil
}

func (s *toolUseIDStore) ReadBoard(_ context.Context) (Items, error) { return nil, nil }

func (s *toolUseIDStore) Close(
	_ context.Context,
	itemID ItemID,
	_ string,
	_ *AnsweredClient,
) (*Item, error) {
	return &Item{ItemID: itemID}, nil
}

func (s *toolUseIDStore) CloseUndeliveredQuestionEnded(
	_ context.Context,
	itemID ItemID,
	_ CloseReason,
	_ *libtime.DateTime,
) (*Item, error) {
	return &Item{ItemID: itemID}, nil
}

func (s *toolUseIDStore) MarkSessionEnded(
	_ context.Context,
	itemID ItemID,
	_ *libtime.DateTime,
) (*Item, error) {
	return &Item{ItemID: itemID}, nil
}

func (s *toolUseIDStore) CloseWithReason(
	_ context.Context,
	itemID ItemID,
	_ CloseReason,
) (*Item, error) {
	return &Item{ItemID: itemID}, nil
}

// toolUseIDProber reports a scripted wrapper session.
type toolUseIDProber struct {
	session *WrapperSession
}

func (p toolUseIDProber) Probe(
	_ context.Context,
	_ string,
) (WrapperProbeState, *WrapperSession) {
	return WrapperProbeOK, p.session
}

var _ = Describe("permission card identity for concurrent parks", func() {
	// askUnix is the instant both calls in these specs were asked.
	const askUnix = 1700000000

	// event renders one `open` permission record as the hook writes it.
	event := func(itemID, command string) EventIngestRecord {
		ts := float64(askUnix)
		return EventIngestRecord{
			ItemID:    itemID,
			SessionID: "sid-1",
			Kind:      "permission",
			TS:        &ts,
			Open:      true,
			Detail:    "Bash: " + command,
			Raw:       json.RawMessage(`{}`),
		}
	}

	// park renders the wrapper's pending question for one call.
	park := func(requestID, command string, offset time.Duration) *WrapperSession {
		input, err := json.Marshal(map[string]string{"command": command})
		Expect(err).NotTo(HaveOccurred())
		return &WrapperSession{Question: &WrapperQuestion{
			RequestID:   requestID,
			ToolName:    "Bash",
			RequestedAt: time.Unix(askUnix, 0).Add(offset),
			Input:       input,
		}}
	}

	open := func(store *toolUseIDStore, session *WrapperSession, rec EventIngestRecord) {
		sink := NewStoreEventSink(
			store, nil,
			WithEventIngestGateProber(toolUseIDProber{session: session}),
		)
		Expect(sink.Open(context.Background(), rec)).To(Succeed())
	}

	It("keeps two concurrent parks of one session on their own commands", func() {
		// The wrapper reports one pending question per session, so the card for
		// call A is bound while call B occupies the slot. Binding A to B is the
		// mis-delivery: the card would display A's command and its answer would
		// release B.
		store := &toolUseIDStore{}
		open(store, park("perm-B", "for v in mkdir cp; do echo \"$v\"; done", time.Second),
			event("iid-A", "grep -F \"touch\" /tmp/allow-rules.txt"))

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].Payload).
			To(Equal(Payload("Bash: grep -F \"touch\" /tmp/allow-rules.txt")))
		Expect(store.requests[0].RequestID).To(BeEmpty(),
			"a card must never name a park asking about a different command — its "+
				"answer would release a call it does not display")
	})

	It("binds when the park asks about the same command", func() {
		store := &toolUseIDStore{}
		open(store, park("perm-A", "grep -F \"touch\" /tmp/allow-rules.txt", time.Second),
			event("iid-A", "grep -F \"touch\" /tmp/allow-rules.txt"))

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("perm-A"))
	})

	It("does not treat two commands sharing a long prefix as the same call", func() {
		// Every reported instance had this shape: both commands open with the
		// same `set +e` / `echo "=== …"` stanza and differ only later.
		const stanza = "set +e\necho \"=== allow rules\"\n"
		store := &toolUseIDStore{}
		open(store, park("perm-B", stanza+"for v in mkdir cp; do echo \"$v\"; done", time.Second),
			event("iid-A", stanza+"grep -cF \"Bash(touch:\" /tmp/allow-rules.txt"))

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(BeEmpty())
	})

	It("binds a credential-bearing command whose stored detail is scrubbed", func() {
		// The detail is scrubbed before it is stored; the park carries the raw
		// command. Comparing them unscrubbed leaves the card unbound and
		// undeliverable, which is a regression for every command holding a secret.
		store := &toolUseIDStore{}
		open(store, park("perm-A", "export TOKEN=abc123", time.Second),
			event("iid-A", "export TOKEN=<redacted>"))

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(Equal("perm-A"),
			"a scrubbed detail and its raw command are the same call")
	})

	It("leaves a truncated detail unbound rather than binding on a prefix", func() {
		// A detail the record truncated cannot prove identity. Binding on a prefix
		// is the defect; unbound is the fail-closed direction.
		const stanza = "set +e\necho \"=== allow rules\"\n"
		store := &toolUseIDStore{}
		open(
			store,
			park("perm-A", stanza+"grep -cF \"Bash(touch:\" /tmp/allow-rules.txt", time.Second),
			event("iid-A", stanza),
		)

		Expect(store.requests).To(HaveLen(1))
		Expect(store.requests[0].RequestID).To(BeEmpty())
	})
})
