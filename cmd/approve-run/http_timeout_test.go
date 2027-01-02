// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

// This file pins the store client's request timeout.
//
// ⚠️ The defect it guards is a 5 s cap that made the helper give up on a store
// that was merely busy — not unreachable. Measured 2026-12-12: four consecutive
// posts aborted with `context deadline exceeded ... awaiting headers` while the
// same store answered a validation-error POST in 0.6 s and a GET in 0.05 s. A
// cap that low turns a slow write into a dead approval channel, because this
// helper is the fleet's only route for a classifier-refused command.
//
// ⚠️ The cap is driven through newHTTPStoreClient rather than slept past: a spec
// that waits out the real 60 s default would put a minute on every `make test`.
// The three cases below compose the guarantee — the cap is ENFORCED (a delay past
// a short cap fails), the client HONOURS the injected value (a delay inside a
// longer cap succeeds), and the SHIPPED default is far above the 5 s that broke
// it, so lowering it again fails here rather than in the fleet.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("the store client's request timeout", func() {
	// delayServer answers the card POST only after delay, with a valid item.
	delayServer := func(delay time.Duration) *httptest.Server {
		server := httptest.NewServer(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(delay)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(pkg.Item{
					ItemID: pkg.ItemID(testItemID),
					State:  pkg.OpenState,
				})
			}),
		)
		DeferCleanup(server.Close)
		return server
	}

	request := func() pkg.PushRequest {
		return buildPushRequest(
			renderPayload("true", "/tmp", "timeout spec"), "key", "session-1", realClock{},
		)
	}

	It("honours a cap longer than the store's response time", func() {
		server := delayServer(300 * time.Millisecond)
		client := newHTTPStoreClient(server.URL, "", 5*time.Second)

		item, err := client.Post(context.Background(), request())
		Expect(err).NotTo(HaveOccurred())
		Expect(item.ItemID).To(Equal(pkg.ItemID(testItemID)))
	})

	It("enforces a cap shorter than the store's response time", func() {
		server := delayServer(300 * time.Millisecond)
		client := newHTTPStoreClient(server.URL, "", 50*time.Millisecond)

		_, err := client.Post(context.Background(), request())
		Expect(err).To(HaveOccurred())
		// The timeout arm specifically, matched by identity rather than by message
		// text: a cancellation or a transport failure must not pass this spec.
		Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
	})

	It("ships a default cap far above the 5 s that broke the approval channel", func() {
		Expect(httpTimeout).To(BeNumerically(">=", 30*time.Second))
	})
})
