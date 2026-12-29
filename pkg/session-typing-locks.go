// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "sync"

// sessionTypingLocks lets one delivery at a time type into a session.
//
// A delivery is several calls: read the composer, type the line, wait for it to
// be drawn, press Enter. Two deliveries interleaving them leave both lines
// joined in one composer, and neither recognises the result as its own, so
// neither presses Enter.
//
// The key is the session id, not the pane id: one session is reachable through
// its WezTerm pane and through its dtach socket. The zero value is ready to use.
type sessionTypingLocks struct {
	mu   sync.Mutex
	held map[string]struct{}
}

// tryAcquire takes the session's turn when it is free. It never waits: the
// delivery loops walk every session in one goroutine, so waiting for one busy
// session would hold up the deliveries of all others.
func (l *sessionTypingLocks) tryAcquire(sessionID string) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, busy := l.held[sessionID]; busy {
		return nil, false
	}
	if l.held == nil {
		l.held = map[string]struct{}{}
	}
	l.held[sessionID] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			delete(l.held, sessionID)
		})
	}, true
}
