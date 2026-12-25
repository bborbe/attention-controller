// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// dirScanEntry is one direct child of a directory, as reported by a directory
// scan: name, type, size and modification time.
type dirScanEntry struct {
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
	// Symlink is true when the entry is a symbolic link. Size and ModTime are
	// then the LINK's own (lstat) values, not the target's, so a caller that
	// needs the target's size must stat through the link.
	Symlink bool
	// sizeKnown is false when the platform bulk scan returned no size for the
	// entry (e.g. a symlink); the darwin scan fills those few entries with a
	// single lstat so the result matches a per-entry stat.
	sizeKnown bool
}

// errDirScanBulkUnsupported reports that this platform has no bulk directory
// scan; scanDirEntries then falls back to per-entry stat.
var errDirScanBulkUnsupported = stderrors.New("bulk directory scan unsupported")

// bulkScanDir is a variable so a spec can force the per-entry stat fallback.
var bulkScanDir = bulkScanDirPlatform

// scanDirEntries lists dir's direct children with size and modification time.
//
// On darwin the metadata is read in bulk with getattrlistbulk (one syscall per
// buffer-full instead of one lstat per file); elsewhere, or on ANY bulk
// failure, it falls back to a per-entry stat for this pass. A bulk failure is
// fail-soft and never fails the pass on its own.
func scanDirEntries(ctx context.Context, dir string) ([]dirScanEntry, error) {
	entries, err := bulkScanDir(ctx, dir)
	if err == nil {
		return entries, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		// Normalise so callers' os.IsNotExist checks keep working across the
		// platform implementations.
		return nil, os.ErrNotExist
	}
	if !errors.Is(err, errDirScanBulkUnsupported) {
		glog.V(2).Infof(
			"bulk scan of %s failed, falling back to per-entry stat: %v",
			dir,
			err,
		)
	}
	return statDirEntries(ctx, dir)
}

// statDirEntries is the fallback directory scan: one lstat per entry via
// os.ReadDir and DirEntry.Info. It tolerates entries that vanish between the
// listing and the stat.
func statDirEntries(ctx context.Context, dir string) ([]dirScanEntry, error) {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	entries := make([]dirScanEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := entry.Info()
		if err != nil {
			if !os.IsNotExist(err) {
				glog.Warningf("stat %s failed: %v", filepath.Join(dir, entry.Name()), err)
			}
			continue
		}
		entries = append(entries, dirScanEntry{
			Name:      entry.Name(),
			IsDir:     entry.IsDir(),
			Size:      info.Size(),
			ModTime:   info.ModTime(),
			Symlink:   entry.Type()&os.ModeSymlink != 0,
			sizeKnown: true,
		})
	}
	return entries, nil
}
