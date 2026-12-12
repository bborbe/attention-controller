// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package gateguard bounds the GATEWAY_SECRET gate-on window on a launchd job.
//
// The gate is a security toggle: while the key is set on the job's plist, every
// unauthenticated client of the service gets 401. It has no expiry and no owner,
// so a window nobody reverts stays open — measured 2026-12-11, eight gate-on
// windows in one day, six of them unowned, the longest two running 34 and 31
// minutes.
//
// ⚠️ This package never reads, prints or logs the secret's value. Its only fact
// is presence: `plutil -extract … raw -o /dev/null` discards the value and its
// exit code answers "present?". Removal needs no value either.
//
// The one exception is the backup RemoveKey takes before it removes the key: a
// byte-for-byte copy of the plist, so it carries the value at rest exactly as
// the original does, at 0600. That is deliberate — it is the recovery path the
// hand procedure used — but it is storage, and backups are never pruned. Say
// "never reads or prints", never "never stores".
package gateguard

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg/deploy"
)

// envKeyPath is the plist key path the gate lives at.
const envKeyPath = "EnvironmentVariables.GATEWAY_SECRET"

// plistMode is the permission a written plist keeps. A plist can carry other
// credentials besides this one, so it is never widened.
const plistMode = 0o600

// KeyPresent reports whether the plist carries the GATEWAY_SECRET key.
//
// The value is extracted to os.DevNull: only the exit code is read, so the
// secret never reaches this process's stdout, its log, or an error message.
//
// ⚠️ Only plutil's own "No value at that key path" answer means absent. Every
// other non-zero exit — a malformed plist, an unreadable one, a missing plutil —
// is a real error. Reading those as "absent" would fail open: the tick would
// clear the recorded window and report the gate off while it is blind to a gate
// that is actually on.
func KeyPresent(ctx context.Context, run deploy.CommandRunner, plist string) (bool, error) {
	if _, err := os.Stat(plist); err != nil {
		return false, errors.Wrapf(ctx, err, "stat plist %s failed", plist)
	}
	out, err := run(ctx, "plutil", "-extract", envKeyPath, "raw", "-o", os.DevNull, plist)
	if err == nil {
		return true, nil
	}
	if isAbsentAnswer(out) {
		return false, nil
	}
	return false, errors.Wrapf(
		ctx, err, "probe %s failed: %s", plist, strings.TrimSpace(string(out)),
	)
}

// absentAnswer is plutil's own message for a key path with no value.
const absentAnswer = "No value at that key path"

// isAbsentAnswer reports whether plutil's output is its absent-key answer.
func isAbsentAnswer(out []byte) bool {
	return strings.Contains(string(out), absentAnswer)
}

// RemoveKey backs the plist up and then removes the GATEWAY_SECRET key.
//
// The backup keeps the `…plist.bak-<ts>` convention the hand recovery already
// used, so the manual path stays available for one more cycle. The value is
// never read: removal needs only the key path.
//
// It returns the backup path it wrote, which the caller records as the evidence
// that a removal happened.
func RemoveKey(
	ctx context.Context,
	run deploy.CommandRunner,
	plist string,
	now time.Time,
) (string, error) {
	backup := fmt.Sprintf("%s.bak-%s", plist, now.Format("20060102-150405"))
	if err := copyFile(plist, backup); err != nil {
		return "", errors.Wrapf(ctx, err, "back up %s failed", plist)
	}
	out, err := run(ctx, "plutil", "-remove", envKeyPath, plist)
	if err != nil {
		// Two removals racing between probe and remove is not a failure: the
		// caller's contract is "the key is gone afterwards", and a key another
		// removal already took satisfies it. Symmetric with KeyPresent.
		if isAbsentAnswer(out) {
			return backup, nil
		}
		return backup, errors.Wrapf(
			ctx, err, "remove %s from %s failed: %s",
			envKeyPath, plist, strings.TrimSpace(string(out)),
		)
	}
	return backup, nil
}

// PlistModTime reports when the plist was last written — which is when the key
// was put there.
//
// It is the honest start of a gate-on window. The tick's own clock is not: the
// guard may not have been running when the enable happened (a sleeping laptop,
// a stopped job), so "the first tick that saw it" can be hours after the write,
// and a ceiling measured from it is hours late. Measured against the windows
// this exists for — 34 and 31 minutes — that error is the same order as the
// thing being bounded.
func PlistModTime(ctx context.Context, plist string) (time.Time, error) {
	info, err := os.Stat(plist)
	if err != nil {
		return time.Time{}, errors.Wrapf(ctx, err, "stat plist %s failed", plist)
	}
	return info.ModTime(), nil
}

// defaultRunner runs a command and returns its combined output.
func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// copyFile copies src to dst with plistMode, replacing dst if it exists.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, plistMode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
