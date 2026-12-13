// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"sync"
	stdtime "time"

	"github.com/bborbe/log"
)

// DefaultSessionRefusalSamplerFactory logs a session's refusal at most once per
// 30 seconds, with a glog `-v 4` escape hatch that logs every one.
//
// ⚠️ The interval is 30 seconds rather than log.DefaultSamplerFactory's 10: a
// refused writer retries continuously, and the flood this replaces ran at ~1,400
// lines/minute. Ten seconds would still leave ~1,400 lines/day per stuck
// session; 30 is the point where a stuck session stays visible without owning
// the log.
var DefaultSessionRefusalSamplerFactory log.SamplerFactory = log.SamplerFactoryFunc(
	func() log.Sampler {
		return log.SamplerList{
			log.NewSampleTime(30 * stdtime.Second),
			log.NewSamplerGlogLevel(4),
		}
	},
)

// SessionRefusalSamplers caps the "write refused" log line to one per session
// per sampler interval, holding one sampler per session so a noisy session
// cannot silence a quiet one.
//
// ⚠️ The per-session map is the whole point, and it is easy to get wrong:
// `log.Sampler.IsSample()` takes no key, and `NewSampleTime` keeps its last
// timestamp inside the returned value, so a sampler built at the call site
// resets on every request and therefore samples every request. One instance per
// session id is what turns "log each refusal" into "log this session's refusals
// at most once per interval".
//
// The factory is injected rather than the sampler so a spec can substitute a
// counting implementation, and so a caller can pick a different interval
// without this package knowing about durations.
type SessionRefusalSamplers struct {
	mu       sync.Mutex
	factory  log.SamplerFactory
	samplers map[string]log.Sampler
	// lastSeen is what makes the map bounded. The session id is caller-supplied
	// — any party that can reach the listener can name one — so a map with no
	// eviction is a memory-exhaustion vector reachable without a credential.
	lastSeen map[string]stdtime.Time
}

const (
	// maxTrackedRefusalSessions caps the per-session map. A live fleet is two
	// orders of magnitude below this; the cap only ever binds on abuse.
	maxTrackedRefusalSessions = 1024
	// staleRefusalSessionAfter is how long a session may go unrefused before its
	// sampler is dropped. A session that stopped retrying has no line left to
	// cap, and its entry is dead weight.
	staleRefusalSessionAfter = 10 * stdtime.Minute
)

// NewSessionRefusalSamplers creates an empty per-session sampler set. A nil
// factory falls back to log.DefaultSamplerFactory.
func NewSessionRefusalSamplers(factory log.SamplerFactory) *SessionRefusalSamplers {
	if factory == nil {
		factory = DefaultSessionRefusalSamplerFactory
	}
	return &SessionRefusalSamplers{
		factory:  factory,
		samplers: make(map[string]log.Sampler),
		lastSeen: make(map[string]stdtime.Time),
	}
}

// ShouldLog reports whether this session's refusal should be logged now.
//
// It returns true when the set is nil, so a handler built without one keeps
// logging rather than going silent: a missing sampler must degrade to the old
// behaviour, never to no logging at all.
func (s *SessionRefusalSamplers) ShouldLog(sessionID string) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	sampler, ok := s.samplers[sessionID]
	if !ok {
		sampler = s.factory.Sampler()
		s.samplers[sessionID] = sampler
	}
	s.lastSeen[sessionID] = stdtime.Now()
	if len(s.samplers) > maxTrackedRefusalSessions {
		s.evictLocked()
	}
	s.mu.Unlock()
	return sampler.IsSample()
}

// evictLocked bounds the map. Entries silent for longer than
// staleRefusalSessionAfter are dropped first; if the map is still over the cap,
// the least recently seen are dropped until it fits. The caller holds mu.
func (s *SessionRefusalSamplers) evictLocked() {
	now := stdtime.Now()
	for sessionID, seen := range s.lastSeen {
		if now.Sub(seen) > staleRefusalSessionAfter {
			delete(s.samplers, sessionID)
			delete(s.lastSeen, sessionID)
		}
	}
	for len(s.samplers) > maxTrackedRefusalSessions {
		oldest := ""
		var oldestAt stdtime.Time
		for sessionID, seen := range s.lastSeen {
			if oldest == "" || seen.Before(oldestAt) {
				oldest, oldestAt = sessionID, seen
			}
		}
		if oldest == "" {
			return
		}
		delete(s.samplers, oldest)
		delete(s.lastSeen, oldest)
	}
}

// Tracked reports how many sessions currently hold a sampler. It exists so the
// bound is observable rather than inferred: the session id is caller-supplied,
// so the cap is a security property, not a tuning knob.
func (s *SessionRefusalSamplers) Tracked() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.samplers)
}

// Forget drops a session's sampler so the map does not grow one entry per
// session for the life of the process. It belongs beside the token's Forget:
// both are keyed by the same session id and both exist to release a session
// that is known gone.
func (s *SessionRefusalSamplers) Forget(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.samplers, sessionID)
	delete(s.lastSeen, sessionID)
}
