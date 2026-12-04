// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import "time"

// Tier escalation windows: how long an unanswered item may sit at each tier
// before its target climbs one rung.
//
// ⚠️ These are ANSWER latencies, not loop cadences. The manager round's measured
// median (1029 s) is how often a manager's loop runs; the gate feed fires on
// `hst:` within seconds, so a manager normally answers long before its window
// closes. Escalating early is the safe direction — the card is still open and
// the tier above can act on it.
//
// ⚠️ They live in their own file, OUTSIDE tygo's include_files, because a
// `time.Duration` constant has no TypeScript rendering: tygo emits
// `120 * any /* time.Second */`, which is not valid TS and broke the frontend
// build. The tier windows are server-side only; the board never needs them.
const (
	// GoalTierWindow is a goal manager's answer window.
	GoalTierWindow = 120 * time.Second
	// TopicTierWindow is a topic manager's answer window.
	TopicTierWindow = 300 * time.Second
	// FleetTierWindow is the fleet manager's answer window.
	FleetTierWindow = 600 * time.Second
)
