// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	stdtime "time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// fleetManagerBranch is the `branch` value a Fleet Manager registration carries.
// It is the same constant the Python filter's `FLEET_BRANCH` holds.
const fleetManagerBranch = "fleet"

// fleetManagerRegistryTTL bounds how stale a cached registration list may be.
//
// ⚠️ The wake pass asks for the registrations on EVERY pass, and the wake loop
// runs far faster than its 10 s tick when change signals arrive — 66 passes in
// 30 s at the after4 profile, where Registrations (a ReadDir plus one ReadFile
// per registration) measured 0.12 s (1.5 % of samples). Registrations change
// rarely, and a 10 s TTL is no staler than the tick that resolves the manager in
// the first place.
const fleetManagerRegistryTTL = 10 * stdtime.Second

// FleetManagerRegistration is one `branch: fleet` record from the worker-manager
// state directory.
//
// ⚠️ The file's BASE NAME is the session id — the record itself does not repeat
// it. Reading the id from the JSON would resolve every registration as "" and
// make the whole fleet look unregistered.
type FleetManagerRegistration struct {
	// SessionID is the registering session's own id.
	SessionID string
	// ResolvedAt is the registration's own timestamp. Newest wins, and it is a
	// string because the writer's format is an RFC3339 literal whose ordering is
	// already lexicographic.
	ResolvedAt string
}

// FleetManagerRegistry lists the Fleet Manager registrations the fleet wrote.
//
// ⚠️ An unreadable directory returns an EMPTY slice, not an error: a host with no
// worker-manager state has no Fleet Manager, and the caller keeps the gate. The
// distinction that matters is "readable and empty" vs "unreadable", and both
// answer "no destination" here because the fallback is to keep, never to drop.
type FleetManagerRegistry interface {
	Registrations(ctx context.Context) []FleetManagerRegistration
}

// NewFleetManagerRegistry reads `<workerManagerDir>/*.json`.
func NewFleetManagerRegistry(
	workerManagerDir string,
	currentDateTimeGetter libtime.CurrentDateTimeGetter,
) FleetManagerRegistry {
	return &fleetManagerRegistry{
		dir:                   workerManagerDir,
		currentDateTimeGetter: currentDateTimeGetter,
	}
}

// DefaultWorkerManagerDir is where the manager registrations live.
//
// ⚠️ It is a SIBLING of the attention state dir (`~/.claude/state/attention`),
// never a child of it. Joining `worker-manager` onto the attention state dir
// names a directory that does not exist, and an empty registry makes the unowned
// routing a DROP rather than a route — silently, with every test still green.
// Exported so the wiring and its test agree on one spelling.
func DefaultWorkerManagerDir(home string) string {
	return filepath.Join(home, ".claude", "state", "worker-manager")
}

type fleetManagerRegistry struct {
	dir                   string
	currentDateTimeGetter libtime.CurrentDateTimeGetter
	mu                    sync.Mutex
	// cached is the last read of the directory, reused while cachedAt is within
	// fleetManagerRegistryTTL. loaded distinguishes an empty read from no read.
	cached   []FleetManagerRegistration
	cachedAt libtime.DateTime
	loaded   bool
}

// Registrations implements FleetManagerRegistry. The lock is held across the
// directory read so concurrent callers share one refresh rather than each
// re-reading the directory. The returned slice is shared and read-only.
func (r *fleetManagerRegistry) Registrations(ctx context.Context) []FleetManagerRegistration {
	if r.dir == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.currentDateTimeGetter.Now()
	age := now.Sub(r.cachedAt)
	if r.loaded && age >= 0 && age < libtime.Duration(fleetManagerRegistryTTL) {
		return r.cached
	}
	registrations := r.readRegistrations(ctx)
	r.cached = registrations
	r.cachedAt = now
	r.loaded = true
	return registrations
}

// readRegistrations scans the directory once, reading every *.json record.
func (r *fleetManagerRegistry) readRegistrations(
	_ context.Context,
) []FleetManagerRegistration {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		glog.V(2).Infof("fleet registry: read %s failed: %v", r.dir, err)
		return nil
	}
	registrations := make([]FleetManagerRegistration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.dir, entry.Name()))
		if err != nil {
			continue
		}
		var record struct {
			Branch     string `json:"branch"`
			ResolvedAt string `json:"resolved_at"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			continue
		}
		if record.Branch != fleetManagerBranch {
			continue
		}
		registrations = append(registrations, FleetManagerRegistration{
			SessionID:  strings.TrimSuffix(entry.Name(), ".json"),
			ResolvedAt: record.ResolvedAt,
		})
	}
	return registrations
}
