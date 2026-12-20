// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stdtime "time"

	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

// wakePruneInterval bounds how often the wake pass walks the wake-event bucket.
// The prune's key walk measured 0.10 s (1.85 % of samples) in the after8 profile
// (80 passes in 30 s) against a 48 h retention (WakeEventRetention = 2 ×
// WakeBudgetWindow), so pruning every 30 s is far inside the window the
// retention leaves. The first pass prunes immediately.
const wakePruneInterval = 30 * stdtime.Second

// pruneWakeEvents runs PruneWakeEvents when the last prune is at least
// wakePruneInterval old. ⚠️ Fail-open: an unpruned bucket costs disk, a failed
// pass costs a wake.
func (j *managerWakeJob) pruneWakeEvents(ctx context.Context) {
	now := j.currentDateTimeGetter.Now()
	age := now.Sub(j.lastWakePrune)
	if !j.lastWakePrune.Time().IsZero() && age >= 0 &&
		age < libtime.Duration(wakePruneInterval) {
		return
	}
	j.lastWakePrune = now
	if pruned, err := j.store.PruneWakeEvents(ctx, now); err != nil {
		glog.Warningf("job=manager-wake action=wake_prune_failed error=%v", err)
	} else if pruned > 0 {
		glog.V(2).Infof("job=manager-wake action=wake_prune pruned=%d", pruned)
	}
}
