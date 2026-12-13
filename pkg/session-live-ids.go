// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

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
) LiveSessionIDProvider {
	return &liveSessionIDProvider{
		heartbeat:   heartbeat,
		sessionsDir: sessionsDir,
		readNames:   readSessionNamesWithError,
	}
}

type liveSessionIDProvider struct {
	heartbeat   SessionHeartbeatStore
	sessionsDir string
	// readNames is injected rather than called directly so the provider's
	// dependency on the registry reader is visible at construction, and so a
	// test can supply a failing reader without a filesystem.
	readNames func(ctx context.Context, sessionsDir string) (map[string]sessionName, error)
}

func (p *liveSessionIDProvider) LiveSessionIDs(ctx context.Context) (SessionIDSet, error) {
	ids := SessionIDSet{}

	if p.heartbeat != nil {
		beats, err := p.heartbeat.List(ctx)
		if err != nil {
			glog.Warningf("live session ids: heartbeat read failed, using registry only: %v", err)
		} else {
			for _, beat := range beats {
				if ctx.Err() != nil {
					return ids, nil
				}
				if beat.SessionID != "" {
					ids[beat.SessionID] = struct{}{}
				}
			}
		}
	}

	if p.sessionsDir != "" && p.readNames != nil {
		names, err := p.readNames(ctx, p.sessionsDir)
		if err != nil {
			glog.Warningf("live session ids: registry read failed, using heartbeat only: %v", err)
		}
		for sessionID := range names {
			if ctx.Err() != nil {
				return ids, nil
			}
			if sessionID != "" {
				ids[sessionID] = struct{}{}
			}
		}
	}

	return ids, nil
}
