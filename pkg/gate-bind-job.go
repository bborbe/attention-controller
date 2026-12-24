// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

const (
	// gateBindJobName is the `job=` value on every line this job logs.
	gateBindJobName = "gate-bind"

	// GateBindDefaultInterval is how often held permission cards are checked
	// for their park. Two seconds matches the delivery arm: the queued prompt
	// registers when the earlier park ends, and the card becomes answerable on
	// the next pass.
	GateBindDefaultInterval = libtime.Duration(2 * time.Second)
)

// GateBindStore is the slice of the attention store the gate-bind job reads and
// writes: the open cards, the bind write and the reason-carrying close.
type GateBindStore interface {
	// ReadBoard returns the open items plus the dimmed answered ones.
	ReadBoard(ctx context.Context) (Items, error)
	// BindGate stamps the wrapper request id on a held permission card.
	BindGate(ctx context.Context, itemID ItemID, requestID string) (*Item, error)
	// CloseWithReason closes a held card whose park never registered.
	CloseWithReason(ctx context.Context, itemID ItemID, reason CloseReason) (*Item, error)
}

// NewGateBindJob builds the job that binds a HELD permission card once its own
// park registers, and closes it with a reason when the park never appears
// within the card's bound.
func NewGateBindJob(
	store GateBindStore,
	prober eventIngestGateProber,
	clock libtime.CurrentDateTime,
	interval libtime.Duration,
) run.Func {
	job := &gateBindJob{
		store:    store,
		prober:   prober,
		clock:    clock,
		interval: interval,
	}
	return job.run
}

type gateBindJob struct {
	store    GateBindStore
	prober   eventIngestGateProber
	clock    libtime.CurrentDateTime
	interval libtime.Duration
}

// run is the shared in-process job loop: a ticker and ctx.Done, a failed cycle
// logged and continued rather than returned.
func (j *gateBindJob) run(ctx context.Context) error {
	if ctx.Err() == nil {
		j.cycle(ctx)
	}
	ticker := time.NewTicker(j.interval.Duration())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			j.cycle(ctx)
		}
	}
}

// gateBindOutcome is what one bind attempt established about a held card.
type gateBindOutcome int

const (
	// gateBindNoMatch means the wrapper was checked and no park is this card's:
	// the park is absent, belongs to another call, or the card has no id to match.
	gateBindNoMatch gateBindOutcome = iota
	// gateBindBound means the card was bound to its park.
	gateBindBound
	// gateBindUnchecked means the check itself could not run — the wrapper was
	// unreachable, the probe failed, or the bind write errored. It is never
	// proof that the park never registered.
	gateBindUnchecked
)

// cycle runs one pass over the board's held permission cards.
func (j *gateBindJob) cycle(ctx context.Context) {
	items, err := j.store.ReadBoard(ctx)
	if err != nil {
		glog.Errorf("job=%s action=read_board_error error=%v", gateBindJobName, err)
		return
	}
	now := j.clock.Now().Time()
	// One wrapper probe per session per cycle: several prompts of one session
	// can be queued behind the same earlier park.
	probes := map[ProducerID]gateProbeResult{}
	bound, closed := 0, 0
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		if !item.GateWaiting() {
			continue
		}
		// ⚠️ The bound is the item's own expiry — the wrapper's park timeout
		// (ask + Default.HeadlessPark()). The earlier park always ends before
		// that (its timeout is 17 m from its own registration, which predates
		// this ask), so a park not registered by the bound never will be.
		// Bind BEFORE closing at the bound: the park may have registered inside
		// the last poll interval, and a final bind attempt must win over the
		// never-registered close. Close only on a checked NO MATCH — a failed
		// probe or write error is not proof the park never registered.
		expired := !now.Before(effectiveExpiresAt(&item).Time())
		switch j.bindHeld(ctx, item, probes) {
		case gateBindBound:
			bound++
		case gateBindNoMatch:
			if expired {
				if j.closeExpired(ctx, item) {
					closed++
				}
			}
		case gateBindUnchecked:
			// The check could not run: keep the card and retry next cycle.
		}
	}
	glog.V(2).Infof(
		"job=%s action=cycle bound=%d closed=%d",
		gateBindJobName, bound, closed,
	)
}

// closeExpired closes a held card whose park never appeared within its bound.
func (j *gateBindJob) closeExpired(ctx context.Context, item Item) bool {
	closed, err := j.store.CloseWithReason(
		ctx, item.ItemID, GateNeverRegisteredCloseReason,
	)
	if err != nil {
		glog.Errorf(
			"job=%s action=close_error item=%s error=%v",
			gateBindJobName, item.ItemID, err,
		)
		return false
	}
	if closed == nil {
		// A nil item is the store's compare-and-set no-op: the card already left
		// the held state, so this pass closed nothing.
		return false
	}
	glog.V(2).Infof(
		"job=%s action=close item=%s reason=%s",
		gateBindJobName, item.ItemID, GateNeverRegisteredCloseReason,
	)
	return true
}

// bindHeld tries to bind one held card when the wrapper's park is provably its
// own, and reports whether a park was ruled out or the check could not run.
func (j *gateBindJob) bindHeld(
	ctx context.Context,
	item Item,
	probes map[ProducerID]gateProbeResult,
) gateBindOutcome {
	if j.prober == nil {
		return gateBindUnchecked
	}
	if item.QuestionID == "" {
		// No id can match any park, so the card has no possible match.
		return gateBindNoMatch
	}
	result := j.probeSession(ctx, item.ProducerID, probes)
	if result.state == WrapperProbeNone {
		return gateBindNoMatch
	}
	if result.state != WrapperProbeOK || result.session == nil {
		return gateBindUnchecked
	}
	if result.session.QuestionUnreadable {
		return gateBindUnchecked
	}
	if result.session.Question == nil {
		return gateBindNoMatch
	}
	question := result.session.Question
	if question.RequestID == "" || question.ToolUseID == "" {
		return gateBindNoMatch
	}
	// ⚠️ Exact id both sides carry: the card's question_id must equal the
	// park's tool_use_id. No time window and no command similarity decides
	// a later bind.
	if question.ToolUseID != item.QuestionID {
		return gateBindNoMatch
	}
	// And the park must be provably the call the card's stored detail
	// describes, in full: by its stored detail, or by the event id's hash when
	// that detail was cut.
	if !gateHeldCardMatches(item, question) {
		glog.V(2).Infof(
			"job=%s action=skip_input_mismatch item=%s session=%s",
			gateBindJobName, item.ItemID, shortID(string(item.ProducerID)),
		)
		return gateBindNoMatch
	}
	bound, err := j.store.BindGate(ctx, item.ItemID, question.RequestID)
	if err != nil {
		glog.Errorf(
			"job=%s action=bind_error item=%s error=%v",
			gateBindJobName, item.ItemID, err,
		)
		return gateBindUnchecked
	}
	if bound == nil {
		// A nil item is the store's compare-and-set no-op: the card was bound or
		// closed by another writer between the board read and this write.
		return gateBindNoMatch
	}
	glog.V(2).Infof(
		"job=%s action=bind item=%s session=%s question_id=%s",
		gateBindJobName, item.ItemID, shortID(string(item.ProducerID)), item.QuestionID,
	)
	return gateBindBound
}

// gateProbeResult is one wrapper probe's state and session, cached per cycle.
type gateProbeResult struct {
	state   WrapperProbeState
	session *WrapperSession
}

// probeSession probes the wrapper once per session per cycle.
func (j *gateBindJob) probeSession(
	ctx context.Context,
	producerID ProducerID,
	probes map[ProducerID]gateProbeResult,
) gateProbeResult {
	if result, ok := probes[producerID]; ok {
		return result
	}
	var result gateProbeResult
	if state, probed := j.prober.Probe(ctx, string(producerID)); state == WrapperProbeOK {
		result = gateProbeResult{state: state, session: probed}
	} else {
		result = gateProbeResult{state: state}
	}
	probes[producerID] = result
	return result
}
