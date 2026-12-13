// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// NewLiveSessionIDProvider joins the two stores that know whether a session is
// still alive — the session registry (a directory of one file per live session)
// and the heartbeat store — into the set the ledger list's window keeps a row
// by.
//
// ⚠️ **Why a join rather than one source.** The registry answers "is this
// session registered", the heartbeat answers "has it said anything recently",
// and neither is a superset of the other: a session that has just registered
// has no heartbeat yet, and a session on another host has a heartbeat but no
// local registry file. The window must keep a row that EITHER source reports,
// which is why this is a union and not a preference.
//
// ⚠️ **It degrades, it does not fail.** A registry or heartbeat read that fails
// leaves that half out of the set and logs; returning an error would turn a
// degraded join into a 500 on the list endpoint, which is the read the fleet
// polls two to three times a second. The degradation is in the safe direction
// for the window: a missing half can only drop rows the window would drop
// anyway, never keep a row it should not.
func NewLiveSessionIDProvider(
	heartbeat SessionHeartbeatStore,
	sessionsDir string,
	clock libtime.CurrentDateTimeGetter,
	window libtime.Duration,
) LiveSessionIDProvider {
	return &liveSessionIDProvider{
		heartbeat:   heartbeat,
		sessionsDir: sessionsDir,
		clock:       clock,
		window:      window,
		readNames:   readSessionNamesWithError,
	}
}

type liveSessionIDProvider struct {
	heartbeat   SessionHeartbeatStore
	sessionsDir string
	// clock and window are what make a heartbeat row a LIVENESS answer rather
	// than a mere presence answer: the store keeps rows for 168h, so "has a
	// row" would count a session that last spoke six days ago as alive.
	clock  libtime.CurrentDateTimeGetter
	window libtime.Duration
	// readNames is injected rather than called directly so the provider's
	// dependency on the registry reader is visible at construction, and so a
	// test can supply a failing reader without a filesystem.
	readNames func(ctx context.Context, sessionsDir string) (map[string]sessionName, error)
}

func (p *liveSessionIDProvider) LiveSessionIDs(ctx context.Context) (SessionIDSet, error) {
	ids := p.heartbeatIDs(ctx)
	p.addRegistryIDs(ctx, ids)
	return ids, nil
}

// heartbeatIDs is the freshness-checked half of the union.
//
// ⚠️ Freshness, not presence: the store retains a row for 168h, so a row's
// existence says nothing about the session being alive — only `IsFresh` against
// the configured window does.
func (p *liveSessionIDProvider) heartbeatIDs(ctx context.Context) SessionIDSet {
	ids := SessionIDSet{}
	if p.heartbeat == nil || p.clock == nil {
		return ids
	}
	beats, err := p.heartbeat.List(ctx)
	if err != nil {
		glog.Warningf("live session ids: heartbeat read failed, using registry only: %v", err)
		return ids
	}
	now := p.clock.Now()
	for _, beat := range beats {
		if ctx.Err() != nil {
			return ids
		}
		if beat.SessionID != "" && beat.IsFresh(now, p.window) {
			ids[beat.SessionID] = struct{}{}
		}
	}
	return ids
}

// addRegistryIDs unions the registry half in place.
func (p *liveSessionIDProvider) addRegistryIDs(ctx context.Context, ids SessionIDSet) {
	if p.sessionsDir == "" || p.readNames == nil {
		return
	}
	names, err := p.readNames(ctx, p.sessionsDir)
	if err != nil {
		glog.Warningf("live session ids: registry read failed, using heartbeat only: %v", err)
	}
	for sessionID := range names {
		if ctx.Err() != nil {
			return
		}
		if sessionID != "" {
			ids[sessionID] = struct{}{}
		}
	}
}
