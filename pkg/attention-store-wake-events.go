// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	stdtime "time"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// WakeBudgetCap is the named constant: the most wakes one open card may send to
// one target inside WakeBudgetWindow, across both carriers and across restarts.
//
// ⚠️ It bounds the hourly re-emit and the repeated store drain, not the first
// wake. A card that climbs goal → topic → fleet is owed a first wake at each
// tier, and each tier has its own budget, so the per-item total a day is at most
// this constant times the targets on the card's path. The value is deliberately
// below both baselines measured 2026-12-03 (a typed wake repeats at most twice a
// day; the store drain returned one item up to 29 times).
const WakeBudgetCap = 3

// WakeBudgetWindow is the rolling window the cap is counted over.
const WakeBudgetWindow = 24 * stdtime.Hour

// WakeEventRetention is how long a wake event is kept before the prune removes
// it.
//
// ⚠️ It is 2 × WakeBudgetWindow, not one window. 24 h is the widest span any
// reader asks about — wakeAllowanceUsed's cutoff — and the second day covers an
// attempt left open across a restart: WakeReplayLine answers for the last
// attempt however old it is, so pruning inside that window would lose the line
// the replay guard exists to return.
const WakeEventRetention = 2 * WakeBudgetWindow

// WakeEventKind names one event in the wake record.
type WakeEventKind string

const (
	// WakeReserved is an allowance taken before a send. It counts toward the cap
	// from the moment it is written.
	WakeReserved WakeEventKind = "reserved"
	// WakeAttempted is the exact line about to be typed, written before the text
	// goes into the pane. It does NOT count toward the cap — the reservation
	// already did — and it exists so a crash between the send and its outcome
	// leaves the line on record: the next attempt can then prove whether that
	// line already landed instead of typing it a second time.
	WakeAttempted WakeEventKind = "attempted"
	// WakeReleased returns an allowance the carrier proved was never typed.
	WakeReleased WakeEventKind = "released"
	// WakeDelivered is an emission the carrier (or the store drain) proved.
	WakeDelivered WakeEventKind = "delivered"
	// WakeUncertain is a send that may or may not have reached the manager. Its
	// reservation stays spent — never refunded, never retyped as if unsent.
	WakeUncertain WakeEventKind = "uncertain"
)

// WakeCarrier names the arm that emitted.
const (
	// WakeCarrierTypedLine is the in-process pass that types into a pane.
	WakeCarrierTypedLine = "typed_line"
	// WakeCarrierStoreDrain is the turn-boundary drain of the pending record.
	WakeCarrierStoreDrain = "store_drain"
)

// WakeEvent is one timestamped event in the append-only wake record.
//
// ⚠️ Raw events first, aggregates second. Every count of wakes is derived from
// this record, never from the item's own timestamps: a reopen rewrites those,
// and a count rebuilt from them would disagree with what was actually sent.
type WakeEvent struct {
	// ItemID is the card the event is about.
	ItemID ItemID `json:"item_id"`
	// ManagerSession is the target the wake was addressed to.
	ManagerSession string `json:"manager_session"`
	// Carrier is the arm that emitted: typed_line or store_drain.
	Carrier string `json:"carrier"`
	// Kind is reserved, released, delivered or uncertain.
	Kind WakeEventKind `json:"kind"`
	// StateAtEmission is the card's state when the event was written: open,
	// answered-and-held or closed. It is what makes "a wake for a card that was
	// not open" a countable fact.
	StateAtEmission string `json:"state_at_emission,omitempty"`
	// Line is the exact text an attempt put into the pane, or "".
	//
	// ⚠️ It is what makes a replay PROVABLE rather than merely unlikely. Without
	// it the next attempt rebuilds a fresh delivery with no pending marker, a bare
	// send skips the transcript check when the marker is absent, and a wake that
	// already reached the manager is typed again on the next allowance.
	Line string `json:"line,omitempty"`
	// At is the clock reading the event was written at.
	At libtime.DateTime `json:"at"`
}

// wakeEventBucketName is the append-only wake record.
var wakeEventBucketName = libkv.NewBucketName("attention-wake-events")

// wakeStateAtEmission names a card's state for the wake record. A held card is
// open with an answer recorded, so it reads as its own class rather than as
// open: the count of wakes for a card that was not open is the point.
func wakeStateAtEmission(item Item) string {
	switch {
	case item.State == OpenState && item.AnsweredAt != nil:
		return "answered-and-held"
	case item.State == OpenState:
		return "open"
	default:
		return string(item.State)
	}
}

// wakeEventSeq disambiguates two events written inside the same nanosecond —
// which a spec with a fixed clock does on every reservation.
var wakeEventSeq uint64

// wakeEventKey orders by item, then target, then time. The counter sits after
// the timestamp so keys stay chronological and two events at one instant never
// overwrite each other.
func wakeEventKey(event WakeEvent) string {
	return fmt.Sprintf(
		"%s/%s/%019d/%012d/%s",
		event.ItemID,
		event.ManagerSession,
		stdtime.Time(event.At).UnixNano(),
		atomic.AddUint64(&wakeEventSeq, 1),
		event.Kind,
	)
}

// wakeEventsInPrefix visits only the events whose key starts with prefix.
//
// ⚠️ It replaces a Map over the whole bucket. Map decodes every value in the
// bucket before the caller's prefix filter runs, so one delivery check paid for
// every event the daemon had ever written. wakeEventKey orders by item, then
// target, then time, so one item's record is a single contiguous run: Seek lands
// on the first key at or after the prefix and the walk stops at the first key
// that leaves it.
func (a *attentionStore) wakeEventsInPrefix(
	ctx context.Context,
	tx libkv.Tx,
	prefix string,
	visit func(ctx context.Context, event WakeEvent) error,
) error {
	bucket, err := tx.Bucket(ctx, wakeEventBucketName)
	if err != nil {
		if errors.Is(err, libkv.BucketNotFoundError) {
			return nil
		}
		return errors.Wrapf(ctx, err, "get bucket failed")
	}
	it := bucket.Iterator()
	defer it.Close()
	for it.Seek([]byte(prefix)); it.Valid(); it.Next() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		key := string(it.Item().Key())
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		var event WakeEvent
		if err := it.Item().Value(func(value []byte) error {
			return json.Unmarshal(value, &event)
		}); err != nil {
			return errors.Wrapf(ctx, err, "unmarshal %s failed", key)
		}
		if err := visit(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

// AppendWakeEvent writes one event to the append-only record.
func (a *attentionStore) AppendWakeEvent(ctx context.Context, event WakeEvent) error {
	if event.ItemID == "" {
		return errors.Errorf(ctx, "wake event item id is empty")
	}
	if strings.TrimSpace(event.ManagerSession) == "" {
		return errors.Wrapf(
			ctx, ErrManagerSessionRequired, "item %s: manager session is empty", event.ItemID,
		)
	}
	return a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.wakeEvents.Add(ctx, tx, wakeEventKey(event), event)
	})
}

// PruneWakeEvents deletes the events older than WakeEventRetention and returns
// how many it removed.
//
// ⚠️ It reads the timestamp out of the KEY, not the value: wakeEventKey carries
// the same nanosecond stamp as WakeEvent.At, so the prune decodes nothing. Keys
// are ordered by item first, so there is no global chronological cursor to stop
// at — the walk visits every key, which is why the wake pass calls it once and
// no delivery check ever does.
//
// ⚠️ A read-only check runs FIRST and the write transaction is opened only when
// something is actually expired. The wake pass calls this on every pass, and a
// bbolt Update commits (an fsync of the whole DB file) even when it deletes
// nothing — measured 2026-12-16 in the after4 profile: PruneWakeEvents 0.62 s
// (7.75 % of samples) for 66 passes with nothing expired, against 0.07 s for the
// key walk itself.
func (a *attentionStore) PruneWakeEvents(
	ctx context.Context,
	now libtime.DateTime,
) (int, error) {
	cutoff := now.Add(libtime.Duration(-WakeEventRetention))
	hasExpired, err := a.hasExpiredWakeEvents(ctx, cutoff)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "prune wake events failed")
	}
	if !hasExpired {
		return 0, nil
	}
	pruned := 0
	err = a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		bucket, err := tx.Bucket(ctx, wakeEventBucketName)
		if err != nil {
			if errors.Is(err, libkv.BucketNotFoundError) {
				return nil
			}
			return errors.Wrapf(ctx, err, "get bucket failed")
		}
		expired, err := expiredWakeEventKeys(ctx, bucket, cutoff)
		if err != nil {
			return err
		}
		for _, key := range expired {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			if err := bucket.Delete(ctx, key); err != nil {
				return errors.Wrapf(ctx, err, "delete %s failed", string(key))
			}
			pruned++
		}
		return nil
	})
	if err != nil {
		return 0, errors.Wrap(ctx, err, "prune wake events failed")
	}
	return pruned, nil
}

// hasExpiredWakeEvents reports whether any wake event is older than cutoff,
// using a read-only transaction so an empty prune never pays for a bbolt commit.
func (a *attentionStore) hasExpiredWakeEvents(
	ctx context.Context,
	cutoff libtime.DateTime,
) (bool, error) {
	hasExpired := false
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		bucket, err := tx.Bucket(ctx, wakeEventBucketName)
		if err != nil {
			if errors.Is(err, libkv.BucketNotFoundError) {
				return nil
			}
			return errors.Wrapf(ctx, err, "get bucket failed")
		}
		expired, err := expiredWakeEventKeys(ctx, bucket, cutoff)
		if err != nil {
			return err
		}
		hasExpired = len(expired) > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return hasExpired, nil
}

// expiredWakeEventKeys collects the keys whose stamped event is older than
// cutoff. It collects rather than deletes because a bolt cursor may not be
// mutated while it is walking.
func expiredWakeEventKeys(
	ctx context.Context,
	bucket libkv.Bucket,
	cutoff libtime.DateTime,
) ([][]byte, error) {
	var expired [][]byte
	it := bucket.Iterator()
	defer it.Close()
	for it.Rewind(); it.Valid(); it.Next() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		key := it.Item().Key()
		at, ok := wakeEventAtFromKey(string(key))
		if !ok || !at.Before(cutoff) {
			continue
		}
		expired = append(expired, append([]byte(nil), key...))
	}
	return expired, nil
}

// wakeEventAtFromKey reads the timestamp out of a wake-event key.
//
// ⚠️ The stamp is the third field from the right — `<item>/<target>/<nanos>/<seq>/<kind>`
// — and it is located from the END, so an item id or a target containing a slash
// cannot shift it.
func wakeEventAtFromKey(key string) (libtime.DateTime, bool) {
	rest := key
	for i := 0; i < 2; i++ {
		slash := strings.LastIndex(rest, "/")
		if slash < 0 {
			return libtime.DateTime(stdtime.Time{}), false
		}
		rest = rest[:slash]
	}
	slash := strings.LastIndex(rest, "/")
	if slash < 0 {
		return libtime.DateTime(stdtime.Time{}), false
	}
	nanos, err := strconv.ParseInt(rest[slash+1:], 10, 64)
	if err != nil {
		return libtime.DateTime(stdtime.Time{}), false
	}
	return libtime.DateTime(stdtime.Unix(0, nanos)), true
}

// WakeEvents returns one item's record, oldest first.
func (a *attentionStore) WakeEvents(ctx context.Context, itemID ItemID) ([]WakeEvent, error) {
	var events []WakeEvent
	prefix := itemID.String() + "/"
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.wakeEventsInPrefix(
			ctx, tx, prefix,
			func(ctx context.Context, event WakeEvent) error {
				events = append(events, event)
				return nil
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "read wake events failed")
	}
	sort.Slice(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	return events, nil
}

// WakeDeliveredSince reports whether the record shows a delivery for this card
// and target at or after since.
//
// ⚠️ It is what stops the in-memory batch writing a pending record the drain has
// already delivered: a drained wake is a delivered wake, and re-persisting it
// would return the same item at the next turn boundary.
func (a *attentionStore) WakeDeliveredSince(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
	since libtime.DateTime,
) (bool, error) {
	delivered := false
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		var err error
		delivered, err = a.wakeDeliveredSinceTx(ctx, tx, itemID, managerSession, since)
		return err
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "read wake deliveries failed")
	}
	return delivered, nil
}

// wakeDeliveredSinceTx answers the delivery question inside the caller's
// transaction.
//
// ⚠️ The in-transaction form exists so a write that must not resurrect a
// delivered wake can check and write atomically: a separate read would leave the
// window a drain slips through.
func (a *attentionStore) wakeDeliveredSinceTx(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	managerSession string,
	since libtime.DateTime,
) (bool, error) {
	delivered := false
	prefix := itemID.String() + "/" + managerSession + "/"
	err := a.wakeEventsInPrefix(
		ctx, tx, prefix,
		func(ctx context.Context, event WakeEvent) error {
			if event.Kind == WakeDelivered && !event.At.Before(since) {
				delivered = true
			}
			return nil
		},
	)
	if err != nil {
		return false, errors.Wrap(ctx, err, "read wake deliveries failed")
	}
	return delivered, nil
}

// WakeReplayLine returns the line the most recent attempt put into the pane for
// this card and target, when that attempt has no recorded outcome.
//
// ⚠️ It is the replay guard, and it answers only for an attempt that is still
// open — the last event is `attempted` (a crash between the send and its outcome)
// or `uncertain` (typed, but the submit was never proven). A last event of
// `delivered` or `released` means the question is settled, so there is nothing to
// re-prove and no line is returned.
//
// ⚠️ The caller rebuilds the delivery's PendingLine from it, which is what makes
// the carrier's at-most-once check run for a BARE send: a bare send with no
// marker skips the transcript check entirely, so the rebuilt marker is the only
// thing standing between a restart and a duplicate wake.
func (a *attentionStore) WakeReplayLine(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
) (string, bool, error) {
	prefix := itemID.String() + "/" + managerSession + "/"
	// ⚠️ The walk tracks the last ATTEMPT, never simply the last event. The next
	// attempt's own reservation is written before it asks this question, and it
	// carries no line — reading "the last event" would answer with that empty
	// reservation and lose the line it exists to return.
	line := ""
	err := a.db.View(ctx, func(ctx context.Context, tx libkv.Tx) error {
		return a.wakeEventsInPrefix(
			ctx, tx, prefix,
			func(ctx context.Context, event WakeEvent) error {
				switch event.Kind {
				case WakeAttempted, WakeUncertain:
					line = event.Line
				case WakeDelivered, WakeReleased:
					// A settled attempt is not replayed: there is nothing left to
					// prove, whatever an older attempt recorded.
					line = ""
				}
				return nil
			},
		)
	})
	if err != nil {
		return "", false, errors.Wrap(ctx, err, "read wake replay line failed")
	}
	return line, line != "", nil
}

// ReserveWake takes one allowance for a card and target, or refuses at the cap.
//
// ⚠️ The reservation is ATOMIC with the count: the read and the write share one
// transaction, so of a typed send and a store drain racing at the last allowance
// exactly one is granted. Counting after the send would let both read "one left"
// and both spend it.
//
// ⚠️ Reserved BEFORE the send, never counted after it: a crash between send and
// record then leaves a reservation with no outcome, which stays spent. The bound
// is "at most the cap", never "at least".
func (a *attentionStore) ReserveWake(
	ctx context.Context,
	itemID ItemID,
	managerSession string,
	carrier string,
	stateAtEmission string,
	now libtime.DateTime,
) (bool, error) {
	if strings.TrimSpace(managerSession) == "" {
		return false, errors.Wrapf(
			ctx, ErrManagerSessionRequired, "item %s: manager session is empty", itemID,
		)
	}
	granted := false
	err := a.db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
		// ⚠️ The card is validated against the LIVE item inside this transaction,
		// never against the pass's snapshot. An answer or a close committed after
		// the snapshot and before the reservation would otherwise still be woken,
		// recorded as `open`. The drain does the same check on its own read.
		item, err := a.loadPendingItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if item == nil || item.State != OpenState || heldCard(*item) {
			return nil
		}
		count, err := a.wakeAllowanceUsed(ctx, tx, itemID, managerSession, now)
		if err != nil {
			return err
		}
		if count >= WakeBudgetCap {
			return nil
		}
		granted = true
		// The recorded state is the live one, so the record can never claim a
		// card was open at emission when it had already been answered.
		stateAtEmission = wakeStateAtEmission(*item)
		return a.wakeEvents.Add(ctx, tx, wakeEventKey(WakeEvent{
			ItemID:          itemID,
			ManagerSession:  managerSession,
			Carrier:         carrier,
			Kind:            WakeReserved,
			StateAtEmission: stateAtEmission,
			At:              now,
		}), WakeEvent{
			ItemID:          itemID,
			ManagerSession:  managerSession,
			Carrier:         carrier,
			Kind:            WakeReserved,
			StateAtEmission: stateAtEmission,
			At:              now,
		})
	})
	if err != nil {
		return false, errors.Wrap(ctx, err, "reserve wake failed")
	}
	return granted, nil
}

// wakeAllowanceUsed counts the reservations still spent inside the window:
// reserved minus released.
func (a *attentionStore) wakeAllowanceUsed(
	ctx context.Context,
	tx libkv.Tx,
	itemID ItemID,
	managerSession string,
	now libtime.DateTime,
) (int, error) {
	used := 0
	prefix := itemID.String() + "/" + managerSession + "/"
	cutoff := now.Add(libtime.Duration(-WakeBudgetWindow))
	err := a.wakeEventsInPrefix(
		ctx, tx, prefix,
		func(ctx context.Context, event WakeEvent) error {
			if event.At.Before(cutoff) {
				return nil
			}
			switch event.Kind {
			case WakeReserved:
				used++
			case WakeReleased:
				used--
			}
			return nil
		},
	)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "count wake allowances failed")
	}
	return used, nil
}
