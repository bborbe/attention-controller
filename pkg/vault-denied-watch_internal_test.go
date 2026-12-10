// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestWatch(
	t *testing.T,
	dir string,
	now time.Time,
	exits *int,
	posts *int,
) VaultDeniedWatch {
	t.Helper()
	return NewVaultDeniedWatch(
		context.Background(), dir,
		func() time.Time { return now },
		func() { *exits++ },
		func(ctx context.Context, err error) { *posts++ },
	)
}

// Three denials inside the window exit once; the first two do not.
func TestVaultDeniedWatch_ExitsOnThirdDenial(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var exits, posts int
	w := newTestWatch(t, dir, now, &exits, &posts)

	w.Denied(context.Background(), os.ErrPermission)
	w.Denied(context.Background(), os.ErrPermission)
	if exits != 0 {
		t.Fatalf("exited after %d denials, want 0", exits)
	}
	w.Denied(context.Background(), os.ErrPermission)
	if exits != 1 {
		t.Fatalf("exits = %d, want 1", exits)
	}
	if posts != 0 {
		t.Fatalf("posts = %d, want 0", posts)
	}
}

// The exit count is durable: a fresh watcher from the same directory sees it and
// accumulates rather than restarting the count at zero.
func TestVaultDeniedWatch_ExitCountSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var exitsA, postsA int
	a := newTestWatch(t, dir, now, &exitsA, &postsA)
	a.Denied(context.Background(), os.ErrPermission)
	a.Denied(context.Background(), os.ErrPermission)
	a.Denied(context.Background(), os.ErrPermission)
	if exitsA != 1 {
		t.Fatalf("watcher A exits = %d, want 1", exitsA)
	}

	var exitsB, postsB int
	b := newTestWatch(t, dir, now.Add(time.Minute), &exitsB, &postsB)
	b.Denied(context.Background(), os.ErrPermission)
	b.Denied(context.Background(), os.ErrPermission)
	b.Denied(context.Background(), os.ErrPermission)
	if exitsB != 1 {
		t.Fatalf("watcher B exits = %d, want 1 (second exit, count carried over)", exitsB)
	}
	if postsB != 0 {
		t.Fatalf("watcher B posts = %d, want 0 before the threshold", postsB)
	}

	// A third process makes the third exit, then the guard posts instead of a
	// fourth.
	var exitsC, postsC int
	c := newTestWatch(t, dir, now.Add(2*time.Minute), &exitsC, &postsC)
	for i := 0; i < 3; i++ {
		c.Denied(context.Background(), os.ErrPermission)
	}
	if exitsC != 1 {
		t.Fatalf("watcher C exits = %d, want 1 (the third and last exit)", exitsC)
	}
	if postsC != 0 {
		t.Fatalf("watcher C posts = %d, want 0 (it makes the third exit, not a post)", postsC)
	}

	// A fourth process must not exit at all.
	var exitsD, postsD int
	d := newTestWatch(t, dir, now.Add(3*time.Minute), &exitsD, &postsD)
	for i := 0; i < 3; i++ {
		d.Denied(context.Background(), os.ErrPermission)
	}
	if exitsD != 0 {
		t.Fatalf("watcher D exits = %d, want 0 (no fourth exit)", exitsD)
	}
	if postsD != 1 {
		t.Fatalf("watcher D posts = %d, want 1", postsD)
	}
}

// Once the threshold of exits is reached inside the window, the guard posts and
// never exits again.
func TestVaultDeniedWatch_LoopGuardPostsInsteadOfExiting(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Seed three exits inside the window.
	if err := os.WriteFile(
		dir+"/"+vaultDeniedStateFile,
		[]byte(`["2026-12-10T11:51:00Z","2026-12-10T11:52:00Z","2026-12-10T11:53:00Z"]`),
		0o600,
	); err != nil {
		t.Fatalf("seed exits: %v", err)
	}

	var exits, posts int
	w := newTestWatch(t, dir, now, &exits, &posts)
	for i := 0; i < 3; i++ {
		w.Denied(context.Background(), os.ErrPermission)
	}
	if exits != 0 {
		t.Fatalf("exits = %d, want 0 (guard must stop exiting)", exits)
	}
	if posts != 1 {
		t.Fatalf("posts = %d, want 1", posts)
	}
}

// A burst from ONE process records exactly one exit, however many denials land
// past the threshold.
//
// ⚠️ Without this the guard is not atomic with the exit it records: denials
// arrive concurrently, every one past the third would append another exit before
// os.Exit lands, and the successor would read a full threshold and post instead
// of restarting — stopping the loop after a single restart.
func TestVaultDeniedWatch_OneBurstRecordsOneExit(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var exits, posts int
	w := newTestWatch(t, dir, now, &exits, &posts)
	for i := 0; i < 9; i++ {
		w.Denied(context.Background(), os.ErrPermission)
	}
	if exits != 1 {
		t.Fatalf("exits = %d, want 1 (one burst, one exit)", exits)
	}
	if posts != 0 {
		t.Fatalf("posts = %d, want 0", posts)
	}

	raw, err := os.ReadFile(dir + "/" + vaultDeniedStateFile)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	var stamps []string
	if err := json.Unmarshal(raw, &stamps); err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if len(stamps) != 1 {
		t.Fatalf("persisted exits = %d, want 1", len(stamps))
	}
}

// Concurrent denials must not race on the watcher's own state.
//
// ⚠️ Denied() drops the mutex before it logs, so the denial count has to be
// captured while the lock is still held. Reading len(w.denials) after the
// Unlock races a concurrent append — a defect that only `-race` shows, which is
// why this test drives the guard from many goroutines rather than asserting a
// count.
func TestVaultDeniedWatch_ConcurrentDenials(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// ⚠️ Seed three exits, or the guard branch never runs: with a fresh state
	// every denial past the first returns early on `exited`, and the racy read
	// stays unreached — a test that passes with the bug present.
	if err := os.WriteFile(
		dir+"/"+vaultDeniedStateFile,
		[]byte(`["2026-12-10T11:51:00Z","2026-12-10T11:52:00Z","2026-12-10T11:53:00Z"]`),
		0o600,
	); err != nil {
		t.Fatalf("seed exits: %v", err)
	}

	var exits, posts int
	w := newTestWatch(t, dir, now, &exits, &posts)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Denied(context.Background(), os.ErrPermission)
		}()
	}
	wg.Wait()
}

// The process that records the threshold-crossing exit must EXIT, not post.
//
// ⚠️ The guard branch and the per-process `exited` check are one line apart and
// their order is load-bearing. Reversed, the third-exiting process falls through
// to the guard on its own next concurrent denial: it has just written the third
// exit, so `len(exits) >= threshold` is true, and it posts a restart-storm card
// for a storm that has not happened — while also exiting. Only a LATER process,
// one that starts and finds the threshold already spent, may post.
func TestVaultDeniedWatch_ThirdExitExitsAndDoesNotPost(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Two exits already spent: the next one is the threshold-crossing third.
	if err := os.WriteFile(
		dir+"/"+vaultDeniedStateFile,
		[]byte(`["2026-12-10T11:51:00Z","2026-12-10T11:52:00Z"]`),
		0o600,
	); err != nil {
		t.Fatalf("seed exits: %v", err)
	}

	var exits, posts int
	w := newTestWatch(t, dir, now, &exits, &posts)
	// ⚠️ FOUR denials, not three. The third is the one that crosses the threshold
	// and exits; the fourth is the concurrent-in-the-same-process case that must
	// return on `exited` rather than fall into the guard. A three-denial loop
	// passes with the bug present, because the guard is never reached.
	for i := 0; i < 4; i++ {
		w.Denied(context.Background(), os.ErrPermission)
	}
	if exits != 1 {
		t.Fatalf("exits = %d, want 1 (this process records the third exit)", exits)
	}
	if posts != 0 {
		t.Fatalf("posts = %d, want 0 (the third-exiting process must not post)", posts)
	}
}

// A nil post is legal: the guard logs and does not panic.
func TestVaultDeniedWatch_NilPostDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if err := os.WriteFile(
		dir+"/"+vaultDeniedStateFile,
		[]byte(`["2026-12-10T11:51:00Z","2026-12-10T11:52:00Z","2026-12-10T11:53:00Z"]`),
		0o600,
	); err != nil {
		t.Fatalf("seed exits: %v", err)
	}
	w := NewVaultDeniedWatch(
		context.Background(),
		dir,
		func() time.Time { return now },
		func() {},
		nil,
	)
	for i := 0; i < 3; i++ {
		w.Denied(context.Background(), os.ErrPermission)
	}
}

// Only a permission failure reaches the handler; a missing path does not.
//
// ⚠️ The hook lives on the shared page-stamp cache, not on goalScope, because
// master moved the reads there — see pageStampsOnDenied.
func TestPageStampsReportDenied_OnlyPermissionCounts(t *testing.T) {
	previous := pageStampsOnDenied
	defer func() { pageStampsOnDenied = previous }()

	var got int
	pageStampsOnDenied = func(error) { got++ }

	reportPageStampsDenied(os.ErrNotExist)
	reportPageStampsDenied(errors.New("boom"))
	if got != 0 {
		t.Fatalf("handler called %d times for non-permission errors, want 0", got)
	}
	reportPageStampsDenied(os.ErrPermission)
	if got != 1 {
		t.Fatalf("handler called %d times for a permission error, want 1", got)
	}
}

// A watcher built without the hook behaves exactly as before.
func TestNewGoalScope_NoHookIsSilent(t *testing.T) {
	s := NewGoalScope("/nonexistent", nil)
	if s == nil {
		t.Fatal("NewGoalScope returned nil")
	}
}

// TopicOf's OWN read of `23 Topics` must reach the hook, not only the shared
// page-stamp cache.
//
// ⚠️ This is the case spec 027 exists for. A denied `23 Topics` makes TopicOf
// answer ok=false, nextTarget climbs goal→fleet, and the card silently skips the
// topic rung. Hooking only pageStamps leaves this path silent — the defect the
// #494 review caught — so the assertion is on the handler firing, not merely on
// TopicOf degrading gracefully.
func TestNewGoalScope_TopicOfReportsDenied(t *testing.T) {
	previous := pageStampsOnDenied
	defer func() { pageStampsOnDenied = previous }()

	root := t.TempDir()
	topics := filepath.Join(root, topicDirName)
	if err := os.Mkdir(topics, 0o000); err != nil {
		t.Fatalf("mkdir %s: %v", topics, err)
	}
	t.Cleanup(func() { _ = os.Chmod(topics, 0o755) })

	var got int
	scope := NewGoalScope(root, nil, WithDeniedHandler(func(error) { got++ }))

	if _, ok := scope.TopicOf("Any Goal"); ok {
		t.Fatalf("TopicOf ok = true over an unreadable %s", topicDirName)
	}
	if got == 0 {
		t.Fatalf("denied handler not called for TopicOf's unreadable %s", topicDirName)
	}
}
