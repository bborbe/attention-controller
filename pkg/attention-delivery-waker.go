// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "sync"

// AttentionDeliveryWaker is the process-wide handle the HTTP routes use to wake
// the answer-delivery arm. The delivery job registers its own Wake when it is
// constructed; the retry route calls Wake so a retry runs a cycle immediately
// instead of waiting for the next sweep or backoff gate.
//
// It is a small hub rather than a direct reference because the server routes
// are built before the watcher jobs start: the route holds the hub, and the job
// fills it in when it is registered.
type AttentionDeliveryWaker struct {
	mu   sync.Mutex
	wake func()
}

// NewAttentionDeliveryWaker creates an empty waker hub.
func NewAttentionDeliveryWaker() *AttentionDeliveryWaker {
	return &AttentionDeliveryWaker{}
}

// Set installs the delivery arm's wake function. A nil wake clears it.
func (w *AttentionDeliveryWaker) Set(wake func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.wake = wake
}

// Wake asks the delivery arm to run a cycle now. It is a no-op before a job is
// registered and never blocks.
func (w *AttentionDeliveryWaker) Wake() {
	w.mu.Lock()
	wake := w.wake
	w.mu.Unlock()
	if wake != nil {
		wake()
	}
}
