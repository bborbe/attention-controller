// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/errors"
)

// sweepGateDaemonTimeout bounds one call to the daemon's verdict route.
//
// ⚠️ It is seconds, not the tick's ten minutes: the daemon answers from a file it
// already wrote, so a call that takes longer than this is a daemon that is gone,
// not a gate that is thinking. Waiting the tick's timeout here would stall the
// whole pass behind one unreachable subject.
const sweepGateDaemonTimeout = 30 * time.Second

// sweepGateDaemonBaseURL is the claude-wrapper daemon that owns the sweep gate.
//
// It is loopback because the daemon runs on the same host as this service; a
// remote host would need its own URL, and guessing one would be a silent wrong
// answer rather than a loud failure.
const sweepGateDaemonBaseURL = "http://localhost:18090"

// SweepGateVerdict is one subject's answer from the daemon's verdict route.
type SweepGateVerdict struct {
	// Subject is the subject the answer is about.
	Subject string `json:"subject"`
	// Digest is the digest the daemon's last tick recorded — the same value
	// `-sweep-gate-mode tick` compares to decide a change-wake.
	Digest string `json:"digest"`
	// RecordedAt is when the daemon last classified the subject.
	RecordedAt string `json:"recorded_at"`
}

// NewSweepGateDaemonSubjectLister lists the subjects the DAEMON ticks.
//
// ⚠️ The daemon owns the subject set: it ticks its configured subjects plus every
// subject a live manager has armed. The controller reading the same list is what
// keeps the two from classifying different sets — the duplicate work this port
// removes was 169 subjects here against 7 there.
//
// vault is the vault path the daemon resolves those subjects under, and is what
// every subject it returns is reported with: the route answers names, because the
// daemon already knows the vault and a second copy could disagree.
func NewSweepGateDaemonSubjectLister(baseURL string, vault string) SweepGateSubjectLister {
	return &sweepGateDaemonSubjectLister{baseURL: baseURL, vault: vault}
}

type sweepGateDaemonSubjectLister struct {
	baseURL string
	vault   string
}

// List reads the daemon's subject list once.
//
// ⚠️ A failure is an ERROR, never an empty list: an empty pass would read as
// "nothing is tracked" and silence every alert, which is the failure direction
// that hides a whole fleet.
func (l *sweepGateDaemonSubjectLister) List(ctx context.Context) ([]SweepGateSubject, error) {
	var body struct {
		Subjects []string `json:"subjects"`
	}
	if err := sweepGateDaemonGet(ctx, l.baseURL, "/api/1.0/sweep/subjects", &body); err != nil {
		return nil, err
	}
	subjects := make([]SweepGateSubject, 0, len(body.Subjects))
	for _, name := range body.Subjects {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrapf(ctx, err, "subject enumeration abandoned")
		}
		if name == "" {
			continue
		}
		subjects = append(subjects, SweepGateSubject{Name: name, Vault: l.vault})
	}
	return subjects, nil
}

// NewSweepGateDaemonGate builds the gate over the daemon's verdict route.
//
// The verdict is the daemon's own digest compared against the last one this job
// saw, so "changed" means the same thing here as `-sweep-gate-mode tick`'s exit
// 10 — the gate is not re-derived a second time, which is the CPU this port
// removes.
func NewSweepGateDaemonGate(baseURL string) SweepGateGate {
	return &sweepGateDaemonGate{baseURL: baseURL}
}

type sweepGateDaemonGate struct {
	baseURL string
}

// Tick reads the subject's verdict and reports a change-wake when its digest
// moved since the last tick this job recorded.
//
// ⚠️ A daemon answer that is not a verdict — 503 with no cache yet, an
// unreachable daemon — is a FAILED tick (exit 127), never a quiet one: folding it
// into EMPTY would report a healthy subject at the exact moment nothing is being
// classified.
func (g *sweepGateDaemonGate) Tick(
	ctx context.Context,
	subject string,
	vault string,
	stateDir string,
) (SweepGateTickResult, error) {
	verdict, err := sweepGateDaemonVerdict(ctx, g.baseURL, subject)
	if err != nil {
		return SweepGateTickResult{}, err
	}
	changed, err := sweepGateRecordDigest(ctx, stateDir, subject, verdict.Digest)
	if err != nil {
		return SweepGateTickResult{}, err
	}
	if changed {
		return SweepGateTickResult{
			ExitCode: sweepGateTickChangeWakeCode,
			Output: fmt.Sprintf(
				"VERDICT change (digest differs)\nrecorded_at=%s\n",
				verdict.RecordedAt,
			),
		}, nil
	}
	return SweepGateTickResult{
		ExitCode: sweepGateTickEmptyCode,
		Output:   "recorded_at=" + verdict.RecordedAt + "\n",
	}, nil
}

// NewSweepGateDaemonChecker builds the verdict-only gate over the same route.
//
// The miss guard asks "does the gate still say CHANGE after an EMPTY tick". Both
// sides now read one digest from one source, so the check cannot disagree with
// the tick by construction — and it does not need to re-resolve the subject,
// which is what made the subprocess version cost ~9 s per check.
func NewSweepGateDaemonChecker(baseURL string) SweepGateChecker {
	return &sweepGateDaemonChecker{baseURL: baseURL}
}

type sweepGateDaemonChecker struct {
	baseURL string
}

// Check reads the subject's verdict without recording it, so it answers the same
// question the tick just answered rather than consuming the change.
func (c *sweepGateDaemonChecker) Check(
	ctx context.Context,
	subject string,
	vault string,
	stateDir string,
) (SweepGateCheckResult, error) {
	verdict, err := sweepGateDaemonVerdict(ctx, c.baseURL, subject)
	if err != nil {
		return SweepGateCheckResult{}, err
	}
	changed, err := sweepGateDigestChanged(ctx, stateDir, subject, verdict.Digest)
	if err != nil {
		return SweepGateCheckResult{}, err
	}
	if changed {
		return SweepGateCheckResult{
			ExitCode: sweepGateTickChangeWakeCode,
			Output:   verdict.Digest,
		}, nil
	}
	return SweepGateCheckResult{ExitCode: sweepGateTickEmptyCode, Output: verdict.Digest}, nil
}

// sweepGateDaemonVerdict reads one subject's verdict from the daemon.
func sweepGateDaemonVerdict(
	ctx context.Context,
	baseURL string,
	subject string,
) (SweepGateVerdict, error) {
	var verdict SweepGateVerdict
	target := "/api/1.0/sweep/verdict?subject=" + url.QueryEscape(subject)
	if err := sweepGateDaemonGet(ctx, baseURL, target, &verdict); err != nil {
		return SweepGateVerdict{}, err
	}
	return verdict, nil
}

// sweepGateDaemonGet performs one GET against the daemon and decodes its JSON.
//
// ⚠️ A non-200 is an ERROR carrying the daemon's own message: the route answers
// 503 with the reason (no cache yet, rows too old), and folding that into an
// empty body would report a subject as unchanged exactly when the daemon says it
// cannot tell.
func sweepGateDaemonGet(ctx context.Context, baseURL string, path string, into any) error {
	callCtx, cancel := context.WithTimeout(ctx, sweepGateDaemonTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(
		callCtx,
		http.MethodGet,
		strings.TrimRight(baseURL, "/")+path,
		nil,
	)
	if err != nil {
		return errors.Wrapf(ctx, err, "build daemon request %s failed", path)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.Wrapf(ctx, err, "call daemon %s failed", path)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, sweepGateDaemonBodyLimit))
	if err != nil {
		return errors.Wrapf(ctx, err, "read daemon response %s failed", path)
	}
	// The outcome of every boundary call is logged: the job's effects are files
	// and a remote notification no in-process assertion can read back, so the
	// call line is what binds a pass to what the daemon actually answered.
	sweepGateNotifyInfof(
		"job=%s action=daemon_call path=%s status=%d bytes=%d",
		sweepGateNotifyJobName,
		path,
		resp.StatusCode,
		len(body),
	)
	if resp.StatusCode != http.StatusOK {
		return errors.Errorf(
			ctx,
			"daemon answered %d for %s: %s",
			resp.StatusCode,
			path,
			sweepGateCollapse(string(body), ";", sweepGateNotifyOutputLimit),
		)
	}
	if err := json.Unmarshal(body, into); err != nil {
		return errors.Wrapf(ctx, err, "decode daemon response %s failed", path)
	}
	return nil
}

// sweepGateDaemonBodyLimit bounds how much of a daemon response is read.
const sweepGateDaemonBodyLimit = 1 << 20

// sweepGateRecordDigest stores the digest and reports whether it differs from the
// one already stored.
func sweepGateRecordDigest(
	ctx context.Context,
	stateDir string,
	subject string,
	digest string,
) (bool, error) {
	changed, err := sweepGateDigestChanged(ctx, stateDir, subject, digest)
	if err != nil {
		return false, err
	}
	path, err := sweepGateDigestPath(ctx, stateDir, subject)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, errors.Wrapf(ctx, err, "create digest dir failed")
	}
	if err := os.WriteFile(path, []byte(digest), 0o600); err != nil {
		return false, errors.Wrapf(ctx, err, "write digest for %s failed", subject)
	}
	return changed, nil
}

// sweepGateDigestChanged reports whether digest differs from the stored one.
//
// ⚠️ A MISSING file reads as CHANGED, matching the gate: a subject with no
// recorded digest has never been reported, and a baseline tick that stayed quiet
// would leave the operator never told about a subject that was already off.
func sweepGateDigestChanged(
	ctx context.Context,
	stateDir string,
	subject string,
	digest string,
) (bool, error) {
	path, err := sweepGateDigestPath(ctx, stateDir, subject)
	if err != nil {
		return false, err
	}
	stored, err := os.ReadFile(path) //nolint:gosec // path is derived from a sanitized subject
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, errors.Wrapf(ctx, err, "read digest for %s failed", subject)
	}
	return string(stored) != digest, nil
}

// sweepGateDigestPath is where one subject's last-seen digest lives.
//
// The name is sanitized rather than used verbatim: a subject is a page title and
// may carry slashes, so a raw join would write outside the state dir.
func sweepGateDigestPath(ctx context.Context, stateDir string, subject string) (string, error) {
	if stateDir == "" {
		return "", errors.Errorf(ctx, "digest state dir is required")
	}
	if subject == "" {
		return "", errors.Errorf(ctx, "digest subject is required")
	}
	return filepath.Join(stateDir, "digest-"+sweepGateDigestSlug(subject)+".txt"), nil
}

// sweepGateDigestSlug reduces a subject to a filesystem-safe stem.
func sweepGateDigestSlug(subject string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(subject) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "subject"
	}
	return slug
}

// NewSweepGateDaemonWaker builds the manager-wake emitter over the daemon's wake
// route.
//
// ⚠️ It replaces the exec of `python3 scripts/manager-wake.py` — a script
// claude-supervisor deleted on 2026-12-12 (v0.474.0) — with the daemon's own Go
// wake (`sweepgate.Config.Wake` → `pkg.NewWakeFunc` → `pkg.RunWake`), the same
// function the daemon's sweep gate tick runs. The daemon owns the WezTerm panes
// and the wake wiring, so the wake decision stays in one place, and the caller
// only records the wake's one-line result.
func NewSweepGateDaemonWaker(baseURL string) SweepGateWaker {
	return &sweepGateDaemonWaker{baseURL: baseURL}
}

type sweepGateDaemonWaker struct {
	baseURL string
}

// Wake runs the daemon's wake for one subject and returns its one-line result.
//
// The bound is the wake's own (60 s): a pane wake types one prompt and returns,
// and the daemon's route clears the server write deadline for it.
func (w *sweepGateDaemonWaker) Wake(
	ctx context.Context,
	subject string,
	vault string,
) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, sweepGateWakeTimeout)
	defer cancel()
	payload, err := json.Marshal(struct {
		Subject string `json:"subject"`
		Vault   string `json:"vault"`
	}{Subject: subject, Vault: vault})
	if err != nil {
		return "", errors.Wrapf(ctx, err, "encode wake request failed")
	}
	const path = "/api/1.0/sweep/wake"
	req, err := http.NewRequestWithContext(
		callCtx,
		http.MethodPost,
		strings.TrimRight(w.baseURL, "/")+path,
		bytes.NewReader(payload),
	)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "build wake request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "call daemon %s failed", path)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, sweepGateDaemonBodyLimit))
	if err != nil {
		return "", errors.Wrapf(ctx, err, "read daemon response %s failed", path)
	}
	sweepGateNotifyInfof(
		"job=%s action=daemon_call path=%s status=%d bytes=%d",
		sweepGateNotifyJobName,
		path,
		resp.StatusCode,
		len(body),
	)
	if resp.StatusCode != http.StatusOK {
		return "", errors.Errorf(
			ctx,
			"daemon answered %d for %s: %s",
			resp.StatusCode,
			path,
			sweepGateCollapse(string(body), ";", sweepGateNotifyOutputLimit),
		)
	}
	var answer struct {
		Line string `json:"line"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return "", errors.Wrapf(ctx, err, "decode daemon response %s failed", path)
	}
	return answer.Line, nil
}
