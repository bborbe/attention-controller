// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
)

// pageStamps caches each vault page's `claude_session_id` stamp, so a caller
// re-reads only the pages whose bytes changed.
//
// ⚠️ It exists because the per-call directory scan is the controller's largest
// allocation driver outside the transcript reads. Measured 2026-12-10 on
// v0.137.1 (pid 38816, window 09:49:32 → 10:00:02): `os.ReadFile` 5.95 GB, of
// which `SessionPageIndex.collect` 4.37 GB and `goalScope.goalOf` 1.31 GB —
// both `os.ReadFile`-ing every page on every call. `24 Goals/` holds 458 files
// totalling 14 MB and `23 Topics/` 27 files totalling 2.3 MB, so one board read
// allocated 16 MB, and the board polls every few seconds.
//
// ⚠️ It is keyed on (modTime, size), never on a TTL. `NewGoalScope`'s earlier
// comment rejected a cache because it "would go stale exactly when a new
// manager opens". That objection is to a TTL and it is right: a stamped page's
// mtime moves the instant the stamp is written, so this cache is stale for
// exactly as long as the file on disk is. A rewrite that preserves both mtime
// and size is not detected — the accepted cost of not reading the bytes.
//
// ⚠️ The per-directory map is replaced wholesale on every call, so a deleted
// page drops out and a new one is read. Two callers may read the same page
// concurrently; both produce the same result from the same bytes, and the last
// writer wins.
type pageStamps struct {
	mu   sync.Mutex
	dirs map[string]map[string]pageStamp
}

type pageStamp struct {
	modTime time.Time
	size    int64
	session string
}

// defaultPageStamps is the process-wide cache both readers share.
//
// ⚠️ It is a package variable rather than an injected dependency because its two
// callers are built on different lifecycles — `SessionPageIndex` once per board
// read, `goalScope` once at start-up — and a shared cache is the only shape that
// serves both without threading a new parameter through every constructor and
// test.
var defaultPageStamps = newPageStamps()

// pageStampsOnDenied reports a page read that failed because access was denied.
//
// ⚠️ **It lives here, not on goalScope, because the reads do.** Both readers go
// through this cache, so hooking the cache is what makes a denial visible no
// matter which caller hit it. Only a permission failure counts: a missing page
// is a legal empty answer, not evidence that the grant is gone.
var pageStampsOnDenied func(error)

// reportPageStampsDenied hands a denied page read to the recovery watcher.
func reportPageStampsDenied(err error) {
	if pageStampsOnDenied == nil || err == nil {
		return
	}
	if errors.Is(err, os.ErrPermission) {
		pageStampsOnDenied(err)
	}
}

func newPageStamps() *pageStamps {
	return &pageStamps{dirs: map[string]map[string]pageStamp{}}
}

// stamps returns page name → normalised session id for every page in dir whose
// frontmatter carries a non-empty stamp.
//
// An unreadable directory yields nil — the same degradation the callers already
// apply: a card loses a link, and nothing invents one.
func (p *pageStamps) stamps(dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		glog.V(2).Infof("page stamps: read %s failed: %v", dir, err)
		reportPageStampsDenied(err)
		p.mu.Lock()
		delete(p.dirs, dir)
		p.mu.Unlock()
		return nil
	}

	p.mu.Lock()
	previous := p.dirs[dir]
	p.mu.Unlock()

	next := make(map[string]pageStamp, len(entries))
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			glog.V(2).Infof("page stamps: stat %s/%s failed: %v", dir, entry.Name(), err)
			reportPageStampsDenied(err)
			continue
		}
		name := entry.Name()
		if cached, ok := previous[name]; ok &&
			cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
			next[name] = cached
			if cached.session != "" {
				out[name] = cached.session
			}
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			glog.V(2).Infof("page stamps: read %s/%s failed: %v", dir, name, err)
			reportPageStampsDenied(err)
			continue
		}
		// ⚠️ Normalised through sweepGateOwnerID, never compared raw: the vault
		// writes both `claude_session_id: abc` and `claude_session_id: "abc"`,
		// and a raw comparison under-fires on the quoted form — silently.
		stamp := pageStamp{
			modTime: info.ModTime(),
			size:    info.Size(),
			session: sweepGateOwnerID(frontmatterValue(content, taskSessionKey)),
		}
		next[name] = stamp
		if stamp.session != "" {
			out[name] = stamp.session
		}
	}

	p.mu.Lock()
	p.dirs[dir] = next
	p.mu.Unlock()
	return out
}
