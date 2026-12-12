// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gateguard

import (
	"context"
	"fmt"
	"time"

	"github.com/bborbe/errors"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/deploy"
)

const (
	// DefaultTTL is how long a window may run before it becomes loud.
	DefaultTTL = 30 * time.Minute
	// DefaultCeiling is how long a window may run before it removes itself.
	// It sits above DefaultTTL so the card has a full window to be seen first.
	DefaultCeiling = 60 * time.Minute

	// producerID is the producer these cards belong to. Stable, because the
	// store dedupes on producer id plus dedup key.
	producerID pkg.ProducerID = "gate-guard"
)

// Outcome kinds.
const (
	// OutcomeOff is the gate being off.
	OutcomeOff = "off"
	// OutcomeWithin is the gate on, inside its deadline.
	OutcomeWithin = "within"
	// OutcomeOverdue is the gate on past its deadline, card posted.
	OutcomeOverdue = "overdue"
	// OutcomeHealed is the gate removed by the ceiling.
	OutcomeHealed = "healed"
)

// CardPoster pushes one attention card. deploy.HTTPCardPoster satisfies it.
type CardPoster interface {
	Post(ctx context.Context, request pkg.PushRequest) error
}

// Outcome is what one tick found and did.
type Outcome struct {
	// Kind is one of the Outcome* constants.
	Kind string
	// Window is the recorded window, when one exists.
	Window *State
	// Age is how long the window has been open.
	Age time.Duration
	// Backup is the plist backup a self-heal wrote.
	Backup string
}

// Guard bounds one launchd job's gate-on window.
type Guard struct {
	// Plist is the job's plist path.
	Plist string
	// Label is the launchd job label.
	Label string
	// UID is the user's uid; the job lives in gui/<uid>.
	UID int
	// TTL is the deadline after the window opens. Defaults to DefaultTTL.
	TTL time.Duration
	// Ceiling is the hard limit after which the key is removed. Defaults to
	// DefaultCeiling.
	Ceiling time.Duration
	// Now reads the clock. Defaults to time.Now.
	Now func() time.Time
	// Store persists the window.
	Store Store
	// Cards posts the overdue and healed cards.
	Cards CardPoster
	// Run executes launchctl and plutil. Defaults to exec.CommandContext.
	Run deploy.CommandRunner
	// Logf logs one line. Defaults to a no-op.
	Logf func(format string, args ...any)
}

// Tick reads the plist, records a window it finds unclaimed, and acts on a
// window that has outlived its deadline or its ceiling.
//
// Detection is the load-bearing half. A window recorded only by a cooperative
// enable verb would miss exactly the leaks that motivated this package: the
// enabler died, or never claimed the window at all. The tick therefore bounds a
// window it *finds*, with owner "unknown", rather than trusting a claim.
func (g *Guard) Tick(ctx context.Context) (Outcome, error) {
	now := g.now()
	present, err := KeyPresent(ctx, g.run(), g.Plist)
	if err != nil {
		return Outcome{}, err
	}
	window, err := g.Store.Load(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if !present {
		return g.settleOff(ctx, window)
	}
	if window == nil {
		enabledAt := g.windowStart(ctx, now)
		window = &State{
			Owner:     "unknown",
			EnabledAt: enabledAt,
			Deadline:  enabledAt.Add(g.ttl()),
			Ceiling:   enabledAt.Add(g.ceiling()),
		}
		if err := g.Store.Save(ctx, *window); err != nil {
			return Outcome{}, err
		}
		g.logf(
			"detected unclaimed gate-on — recorded owner=unknown deadline=%s ceiling=%s",
			window.Deadline.Format(time.RFC3339), window.Ceiling.Format(time.RFC3339),
		)
	}
	age := now.Sub(window.EnabledAt)
	if !now.Before(window.Ceiling) {
		return g.heal(ctx, *window, age)
	}
	if !now.Before(window.Deadline) {
		if err := g.postOverdue(ctx, *window, age); err != nil {
			return Outcome{}, err
		}
		g.logf("gate overdue — owner=%s age=%s", window.Owner, age.Round(time.Second))
		return Outcome{Kind: OutcomeOverdue, Window: window, Age: age}, nil
	}
	return Outcome{Kind: OutcomeWithin, Window: window, Age: age}, nil
}

// settleOff handles the gate being off: retry a reload a previous heal could not
// finish, then clear the window.
func (g *Guard) settleOff(ctx context.Context, window *State) (Outcome, error) {
	if window == nil {
		return Outcome{Kind: OutcomeOff}, nil
	}
	if window.ReloadPending {
		// A previous heal removed the key but never reloaded the job, so the
		// running process still carries the gate. Retry before reporting it off.
		if err := g.reload(ctx); err != nil {
			return Outcome{}, errors.Wrapf(ctx, err, "retry reload of %s failed", g.Label)
		}
		g.logf("reload completed after an earlier failure")
	}
	if err := g.Store.Clear(ctx); err != nil {
		return Outcome{}, err
	}
	g.logf("gate off — cleared window owned by %s", window.Owner)
	return Outcome{Kind: OutcomeOff}, nil
}

// Record records a window a cooperative enabler claimed. It refuses when the
// gate is not actually on, so a record can never describe a window that does
// not exist.
func (g *Guard) Record(ctx context.Context, owner string) (Outcome, error) {
	now := g.now()
	present, err := KeyPresent(ctx, g.run(), g.Plist)
	if err != nil {
		return Outcome{}, err
	}
	if !present {
		return Outcome{}, errors.Errorf(
			ctx,
			"gate is not on — set GATEWAY_SECRET on %s first",
			g.Plist,
		)
	}
	window := State{
		Owner:     owner,
		EnabledAt: now,
		Deadline:  now.Add(g.ttl()),
		Ceiling:   now.Add(g.ceiling()),
	}
	if err := g.Store.Save(ctx, window); err != nil {
		return Outcome{}, err
	}
	g.logf(
		"recorded window owner=%s deadline=%s ceiling=%s",
		owner, window.Deadline.Format(time.RFC3339), window.Ceiling.Format(time.RFC3339),
	)
	return Outcome{Kind: OutcomeWithin, Window: &window}, nil
}

// Remove removes the key, reloads the job and clears the window. It is the one
// verb the manual three-step recovery collapses into.
func (g *Guard) Remove(ctx context.Context) (Outcome, error) {
	now := g.now()
	present, err := KeyPresent(ctx, g.run(), g.Plist)
	if err != nil {
		return Outcome{}, err
	}
	window, err := g.Store.Load(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if !present {
		// The key is already gone, but a window marked ReloadPending means the
		// running job may still carry it. settleOff retries the reload before
		// reporting the gate off — claiming "off" here would be a success the
		// daemon never honours, and clearing the window would destroy the only
		// record that a reload is still owed.
		return g.settleOff(ctx, window)
	}
	backup, err := RemoveKey(ctx, g.run(), g.Plist, now)
	if err != nil {
		return Outcome{}, err
	}
	if err := g.reload(ctx); err != nil {
		// ⚠️ The key is gone from the plist but the running job still carries it
		// in its environment — the gate is still on until the reload succeeds.
		// Keep a window marked pending so the next tick retries, and say so on
		// the board; returning here silently would report a heal that did not
		// happen.
		pending := State{
			Owner:         "unknown",
			EnabledAt:     now,
			Deadline:      now.Add(g.ttl()),
			Ceiling:       now.Add(g.ceiling()),
			ReloadPending: true,
		}
		if window != nil {
			pending = *window
			pending.ReloadPending = true
		}
		if saveErr := g.Store.Save(ctx, pending); saveErr != nil {
			return Outcome{}, errors.Wrapf(ctx, saveErr, "record pending reload failed")
		}
		if postErr := g.postReloadFailed(ctx, pending, err); postErr != nil {
			return Outcome{}, errors.Wrapf(ctx, postErr, "post reload-failed card failed")
		}
		return Outcome{}, errors.Wrapf(ctx, err, "reload %s after removing the key failed", g.Label)
	}
	if err := g.Store.Clear(ctx); err != nil {
		return Outcome{}, err
	}
	outcome := Outcome{Kind: OutcomeHealed, Backup: backup}
	if window != nil {
		outcome.Window = window
		outcome.Age = now.Sub(window.EnabledAt)
	}
	g.logf("removed GATEWAY_SECRET from %s, reloaded %s, backup %s", g.Plist, g.Label, backup)
	return outcome, nil
}

// heal is Remove plus the card that records why it happened.
func (g *Guard) heal(ctx context.Context, window State, age time.Duration) (Outcome, error) {
	outcome, err := g.Remove(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if outcome.Kind != OutcomeHealed {
		// The key vanished between the probe and the removal — someone else
		// reverted it. There is nothing to announce: a "healed" card would name
		// a removal this guard did not perform and an empty backup path.
		return outcome, nil
	}
	if err := g.postHealed(ctx, window, age, outcome.Backup); err != nil {
		return Outcome{}, err
	}
	return outcome, nil
}

// reload boots the job out and back in.
func (g *Guard) reload(ctx context.Context) error {
	supervisor := &deploy.LaunchctlSupervisor{
		Label: g.Label,
		Plist: g.Plist,
		UID:   g.UID,
		Run:   g.run(),
	}
	if err := supervisor.Stop(ctx); err != nil {
		return err
	}
	return supervisor.Bootstrap(ctx)
}

// postOverdue pushes the card a window past its deadline raises.
func (g *Guard) postOverdue(ctx context.Context, window State, age time.Duration) error {
	now := g.now()
	return g.Cards.Post(ctx, pkg.PushRequest{
		ProducerID:      producerID,
		ProducerKind:    pkg.CronProducerKind,
		ProvenanceClass: pkg.ExplicitProvenanceClass,
		LivenessRef:     pkg.LivenessRef("heartbeat:" + g.Plist),
		DedupKey: pkg.DedupKey(
			fmt.Sprintf("gate-overdue-%s-%s", window.Owner, now.Format("20060102T15")),
		),
		InterruptClass: pkg.PickInterruptClass,
		Risk:           pkg.ElevatedRisk,
		Payload: pkg.Payload(fmt.Sprintf(
			"The vault-api GATEWAY_SECRET gate has been on for %s, past its %s deadline. Owner: %s.",
			age.Round(time.Second),
			g.ttl(),
			window.Owner,
		)),
		Context: pkg.ItemContext(fmt.Sprintf(
			"While the gate is on, every unauthenticated client of the vault-api gets 401. "+
				"It removes itself at %s. The deadline was %s. Plist: %s.",
			window.Ceiling.Format(time.RFC3339), window.Deadline.Format(time.RFC3339), g.Plist,
		)),
		AnswerMechanism: pkg.AckAnswerMechanism,
	})
}

// postHealed pushes the card a self-heal raises.
func (g *Guard) postHealed(
	ctx context.Context,
	window State,
	age time.Duration,
	backup string,
) error {
	now := g.now()
	return g.Cards.Post(ctx, pkg.PushRequest{
		ProducerID:      producerID,
		ProducerKind:    pkg.CronProducerKind,
		ProvenanceClass: pkg.ExplicitProvenanceClass,
		LivenessRef:     pkg.LivenessRef("heartbeat:" + g.Plist),
		DedupKey: pkg.DedupKey(
			fmt.Sprintf("gate-healed-%s-%s", window.Owner, now.Format("20060102T15")),
		),
		InterruptClass: pkg.PickInterruptClass,
		Risk:           pkg.ElevatedRisk,
		Payload: pkg.Payload(fmt.Sprintf(
			"The vault-api GATEWAY_SECRET gate was removed automatically after %s (owner %s).",
			age.Round(time.Second), window.Owner,
		)),
		Context: pkg.ItemContext(fmt.Sprintf(
			"The window passed its hard ceiling, so the key was removed and the job reloaded. "+
				"Plist backup: %s. Plist: %s.",
			backup, g.Plist,
		)),
		AnswerMechanism: pkg.AckAnswerMechanism,
	})
}

// postReloadFailed pushes the card a failed reload raises: the key is gone but
// the running job still carries it, so the gate is still on.
func (g *Guard) postReloadFailed(ctx context.Context, window State, cause error) error {
	now := g.now()
	return g.Cards.Post(ctx, pkg.PushRequest{
		ProducerID:      producerID,
		ProducerKind:    pkg.CronProducerKind,
		ProvenanceClass: pkg.ExplicitProvenanceClass,
		LivenessRef:     pkg.LivenessRef("heartbeat:" + g.Plist),
		DedupKey: pkg.DedupKey(
			fmt.Sprintf("gate-reload-failed-%s-%s", window.Owner, now.Format("20060102T15")),
		),
		InterruptClass: pkg.PickInterruptClass,
		Risk:           pkg.ElevatedRisk,
		Payload: pkg.Payload(fmt.Sprintf(
			"The vault-api GATEWAY_SECRET key was removed but the job did not reload, so the gate is still on. Owner: %s.",
			window.Owner,
		)),
		Context: pkg.ItemContext(fmt.Sprintf(
			"launchd did not reload %s: %s. The next tick retries; the window stays recorded until a reload succeeds. Plist: %s.",
			g.Label,
			cause,
			g.Plist,
		)),
		AnswerMechanism: pkg.AckAnswerMechanism,
	})
}

// now reads the clock.
func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// ttl returns the configured deadline, or the default.
func (g *Guard) ttl() time.Duration {
	if g.TTL > 0 {
		return g.TTL
	}
	return DefaultTTL
}

// ceiling returns the configured ceiling, or the default.
func (g *Guard) ceiling() time.Duration {
	if g.Ceiling > 0 {
		return g.Ceiling
	}
	return DefaultCeiling
}

// windowStart is when the gate went on: the plist's own write time when it is
// readable and not in the future, else the tick's clock. See PlistModTime.
func (g *Guard) windowStart(ctx context.Context, now time.Time) time.Time {
	written, err := PlistModTime(ctx, g.Plist)
	if err != nil || written.After(now) {
		return now
	}
	return written
}

// run returns the configured command runner, or the real one.
func (g *Guard) run() deploy.CommandRunner {
	if g.Run != nil {
		return g.Run
	}
	return defaultRunner
}

// Runner returns the command runner the guard uses. A caller that probes the
// plist without a Guard (the `status` verb) must use this rather than passing
// nil: a nil runner has no fallback and panics on first use.
func (g *Guard) Runner() deploy.CommandRunner {
	return g.run()
}

// logf logs one line, or does nothing.
func (g *Guard) logf(format string, args ...any) {
	if g.Logf != nil {
		g.Logf(format, args...)
	}
}
