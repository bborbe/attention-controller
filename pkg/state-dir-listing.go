// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"sync"
	"time"
)

// stateDirListing caches one bulk scan of an attention state directory so the
// event-ingest full pass and the who-needs-me read share it instead of each
// paying a getattrlistbulk over ~9k entries (measured 0.16 s per request in the
// 2026-12-21 18:50 profile).
//
// The event-ingest full pass (every eventIngestFullPassInterval, 300 s) calls
// refresh; the who-needs-me read calls entries and reuses the listing while it
// is younger than whoNeedsMeDirCacheTTL. A failed scan is never cached.
type stateDirListing struct {
	mu   sync.Mutex
	list []dirScanEntry
	at   time.Time
}

var (
	stateDirListingsMu sync.Mutex
	stateDirListings   = map[string]*stateDirListing{}
)

// sharedStateDirListing returns the process-wide listing cache for dir. Both
// the event-ingest job and the who-needs-me reader look it up by the same state
// directory, so one scan serves both.
func sharedStateDirListing(dir string) *stateDirListing {
	stateDirListingsMu.Lock()
	defer stateDirListingsMu.Unlock()
	listing, ok := stateDirListings[dir]
	if !ok {
		listing = &stateDirListing{}
		stateDirListings[dir] = listing
	}
	return listing
}

// entries returns the cached listing and the clock reading it was taken at,
// re-scanning through scan only when the listing is missing or older than
// maxAge. A nil scan falls back to scanDirEntries.
func (l *stateDirListing) entries(
	ctx context.Context,
	dir string,
	now time.Time,
	maxAge time.Duration,
	scan func(ctx context.Context, dir string) ([]dirScanEntry, error),
) ([]dirScanEntry, time.Time, error) {
	l.mu.Lock()
	if l.list != nil && !now.Before(l.at) && now.Sub(l.at) < maxAge {
		entries := l.list
		at := l.at
		l.mu.Unlock()
		return entries, at, nil
	}
	l.mu.Unlock()
	return l.refresh(ctx, dir, now, scan)
}

// refresh re-scans dir and replaces the cache. A failed scan leaves the
// previous listing untouched and is returned so the caller can fall back.
func (l *stateDirListing) refresh(
	ctx context.Context,
	dir string,
	now time.Time,
	scan func(ctx context.Context, dir string) ([]dirScanEntry, error),
) ([]dirScanEntry, time.Time, error) {
	if scan == nil {
		scan = scanDirEntries
	}
	entries, err := scan(ctx, dir)
	if err != nil {
		return nil, time.Time{}, err
	}
	l.mu.Lock()
	l.list = entries
	l.at = now
	l.mu.Unlock()
	return entries, now, nil
}
