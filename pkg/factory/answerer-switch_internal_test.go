// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package factory

import (
	"testing"
)

// TestAnswererObservationEnabled pins the switch's safe default.
//
// The switch exists to turn request-path work OFF, so every unreadable or
// unexpected value must read as off. A default that read as on would make an
// unset environment silently start observing on a build that never intended to.
func TestAnswererObservationEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"off", false},
		{"no", false},
		{"garbage", false},
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{"on", true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			t.Setenv("ATTENTION_ENFORCE_ANSWERER", tc.value)
			if got := answererObservationEnabled(); got != tc.want {
				t.Fatalf(
					"answererObservationEnabled() with %q = %v, want %v",
					tc.value,
					got,
					tc.want,
				)
			}
		})
	}
}
