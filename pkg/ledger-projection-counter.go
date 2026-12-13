// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// LedgerProjectionCounter records requests served on the spawn ledger's identity
// projection route.
//
// ⚠️ It exists so a cache on the read path is visible rather than silent. The
// projection is only worth its own fragment cache if it is actually requested,
// and a client that memoises the answer makes this counter fall below the number
// of census runs — the one reading a code-shape grep cannot produce, because the
// ledger is reached through an interface any decorator can satisfy.
//
// It is a narrow port rather than a method on the board's metrics value so the
// handler depends on exactly one increment and a spec can count it without
// constructing the whole render surface.
//
//counterfeiter:generate -o ../mocks/ledger-projection-counter.go --fake-name LedgerProjectionCounter . LedgerProjectionCounter
type LedgerProjectionCounter interface {
	LedgerProjectionRequestsTotalCounterInc()
}
