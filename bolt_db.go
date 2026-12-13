// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"time"

	libboltkv "github.com/bborbe/boltkv"
	libkv "github.com/bborbe/kv"
	"github.com/golang/glog"
	bolt "go.etcd.io/bbolt"
)

// boltOpenLockTimeout bounds how long a fresh process waits for the BoltDB file
// lock before failing the open.
//
// ⚠️ bbolt's DefaultOptions carries `Timeout: 0`, which waits FOREVER for the
// lock and ignores ctx. When a second process holds the file — a probe opened
// against the datadir, or a predecessor that has not finished exiting — the new
// instance parks in bbolt's 50 ms `flock` retry loop: it logs `application
// started`, never binds the listener, never logs an error, and launchd restarts
// it into the same hang. Proven 2026-11-16 by a copy-based reproduction; the
// SIGQUIT goroutine dump showed `main.(*application).Run → boltkv.OpenDir →
// OpenFile → bbolt.Open → bbolt.flock → time.Sleep(50ms)`. A bounded timeout
// turns that silent, unbounded hang into a logged `open db failed` error that
// KeepAlive can retry, instead of a process that looks alive and serves nothing.
const boltOpenLockTimeout = 15 * time.Second

// boltOpenOptions returns the BoltDB open options that bound the lock wait.
func boltOpenOptions() libboltkv.ChangeOptions {
	return func(opts *bolt.Options) {
		opts.Timeout = boltOpenLockTimeout
	}
}

// dbCloseTimeout bounds how long Run waits for the db to close on shutdown.
const dbCloseTimeout = 1500 * time.Millisecond

// closeDBBounded closes db, giving up after timeout.
//
// ⚠️ bbolt's Close waits for every open transaction, and a handler the drain
// could not stop may still hold one. Waiting without a bound turned a stuck
// handler into a process that ignored SIGTERM until launchd killed it, so the
// wait is bounded: on timeout the process exits anyway and the OS releases the
// file lock. A committed transaction is already on disk, so nothing that was
// acknowledged is lost.
func closeDBBounded(db libkv.DB, timeout time.Duration) {
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-closed:
		if err != nil {
			glog.Warningf("close db failed: %v", err)
		}
	case <-timer.C:
		glog.Warningf("close db did not finish within %s; exiting without it", timeout)
	}
}
