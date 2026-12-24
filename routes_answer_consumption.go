// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"net/http"

	libtime "github.com/bborbe/time"
	"github.com/gorilla/mux"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/factory"
)

// registerAnswerDeliveryRoutes wires the answer-delivery routes: retry
// delivery, the producer's claim-answer and the consume-answer that records
// the durable consumption receipt and settles the card.
//
// The claim-answer/consume-answer pair is the producer's claim on the item's
// current answer generation; it is distinct from the permission hook's
// live-invocation claim at /claim, which is unchanged.
func registerAnswerDeliveryRoutes(router *mux.Router, store pkg.AttentionStore, wake func()) {
	// Retry delivery re-evaluates the session and resets the retry schedule for
	// the current answer generation; it never re-posts the answer. The store
	// write notifies the delivery arm, so the retry takes effect without a tick.
	router.Path("/api/1.0/attention/{itemID}/retry-delivery").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionRetryDeliveryHandler(store, wake, libtime.NewCurrentDateTime()))
	router.Path("/api/1.0/attention/{itemID}/claim-answer").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionClaimAnswerHandler(store))
	router.Path("/api/1.0/attention/{itemID}/consume-answer").
		Methods(http.MethodPost).
		Handler(factory.CreateAttentionConsumeAnswerHandler(store))
}
