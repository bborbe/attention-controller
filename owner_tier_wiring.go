// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

// ownerTierStoreOption builds the store's target-resolver option.
//
// ⚠️ It lives here rather than in main.go because main.go sits at the
// file-length limit, and the multi-line option literal would push it over.
func ownerTierStoreOption(
	ctx context.Context,
	sessionLedger pkg.SessionLedgerStore,
	pages *vaultapi.Pages,
	tasks pkg.TaskIndex,
	sessionRecords pkg.SessionRecordStore,
) pkg.AttentionStoreOption {
	return pkg.WithOwnerTier(
		pkg.NewOwnerTier(
			sessionLedger,
			pkg.NewGoalScope(ctx, pages, tasks),
			sessionRecords,
			ownerTierFleetRegistry(),
		),
	)
}

// ownerTierFleetRegistry returns the Fleet Manager registry the store's
// absent-record fallback, the ingest sink's producer-kind resolver and the wake
// job read, or nil when home cannot be resolved. A present session record is
// the authority; the registry is consulted only when a session has no record.
//
// ⚠️ It resolves the SAME directory as the wake job
// (`~/.claude/state/worker-manager`), so the session the sink recognises as the
// fleet manager is the session the wake job routes to. A nil registry keeps the
// pre-change behaviour — no fleet card is lifted, and the card stays where the
// structural resolution put it, which is the fail-safe direction.
//
// ⚠️ It lives beside main.go rather than in it because main.go sits at the
// file-length limit.
func ownerTierFleetRegistry() pkg.FleetManagerRegistry {
	home, err := os.UserHomeDir()
	if err != nil {
		glog.Warningf("resolve home dir for fleet registry failed: %v", err)
		return nil
	}
	return pkg.NewFleetManagerRegistry(
		pkg.DefaultWorkerManagerDir(home),
		libtime.NewCurrentDateTime(),
	)
}
