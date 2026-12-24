// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"time"

	libboltkv "github.com/bborbe/boltkv"
	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

var _ = Describe("ProvenanceResolver", func() {
	var ctx context.Context
	var stateDir string
	var sessionsDir string
	// sessionLedger is the supervisor's spawn ledger, as the real store the
	// resolver reads. It is backed by a real temp boltkv DB rather than a mock:
	// the whole point of the change is that the mode read goes to a real store,
	// so a mocked SessionLedgerStore would let the fixture agree with itself.
	var sessionLedger pkg.SessionLedgerStore
	var ledgerDB libkv.DB
	var paneLister *mocks.PaneLister
	var resolver pkg.ProvenanceResolver
	// clock drives the resolver's host-snapshot cache. It is frozen in
	// BeforeEach so the cache window is measured from a fixed instant rather
	// than from the wall clock, and the caching specs advance it with SetNow
	// instead of sleeping.
	var clock libtime.CurrentDateTime

	// eventLine writes one event-log line. Written as raw JSON rather than
	// marshalled from a struct, so the fixture is the *file shape* the watcher
	// actually writes and a field rename in the resolver's own struct cannot
	// make the test agree with itself.
	eventLine := func(itemID, sessionID, host, cwd, tool, pane string) string {
		return `{"item_id":"` + itemID + `","session_id":"` + sessionID + `","host":"` + host +
			`","cwd":"` + cwd + `","tool_name":"` + tool + `","pane":"` + pane + `"}` + "\n"
	}

	writeEvents := func(producerID, content string) {
		Expect(os.WriteFile(
			filepath.Join(stateDir, producerID+".events.jsonl"),
			[]byte(content),
			0o600,
		)).To(BeNil())
	}

	writeSession := func(pid, sessionID, name string) {
		Expect(os.WriteFile(
			filepath.Join(sessionsDir, pid+".json"),
			[]byte(`{"sessionId":"`+sessionID+`","name":"`+name+`"}`),
			0o600,
		)).To(BeNil())
	}

	// writeSessionWithSource is writeSession plus the registry's `nameSource`
	// key. Written as raw JSON text for the same reason writeSession is: the
	// fixture must be the file shape the registry actually holds, so a field
	// rename in the resolver's own struct cannot make the test agree with
	// itself. writeSession is deliberately left sourceless — its records are the
	// fixture for the "absence is not user" case.
	writeSessionWithSource := func(pid, sessionID, name, nameSource string) {
		Expect(os.WriteFile(
			filepath.Join(sessionsDir, pid+".json"),
			[]byte(`{"sessionId":"`+sessionID+`","name":"`+name+`","nameSource":"`+nameSource+`"}`),
			0o600,
		)).To(BeNil())
	}

	// writeSpawn posts one spawn-ledger row through the REAL store, as the
	// supervisor's own spawn path does. ⚠️ It is never built from the resolver's
	// read path: the row goes in through SessionLedgerStore.Post and comes out
	// through the resolver's own List, so the fixture cannot agree with itself.
	// It carries only the two fields the page reads; the live ledger carries
	// more.
	writeSpawn := func(sessionID, mode string) {
		Expect(sessionLedger.Post(ctx, pkg.SessionLedgerEntry{
			SessionID: sessionID,
			Mode:      mode,
			Location:  pkg.LocalSessionHeartbeatLocation,
			SpawnedAt: clock.Now(),
		})).To(Succeed())
	}

	item := func(itemID, producerID, dedupKey string) pkg.Item {
		return pkg.Item{
			ItemID:     pkg.ItemID(itemID),
			ProducerID: pkg.ProducerID(producerID),
			DedupKey:   pkg.DedupKey(dedupKey),
		}
	}

	// sessionItem is `item` plus the liveness ref, which is where the session id
	// actually lives — the item carries no session_id field of its own. The
	// heartbeat form is the store's live shape: the watcher touches one file per
	// session, so the final path segment is the session id.
	sessionItem := func(itemID, producerID, dedupKey, sessionID string) pkg.Item {
		it := item(itemID, producerID, dedupKey)
		it.LivenessRef = pkg.LivenessRef(
			"heartbeat:/w/heartbeat/" + sessionID,
		)
		return it
	}

	BeforeEach(func() {
		ctx = context.Background()
		stateDir = GinkgoT().TempDir()
		sessionsDir = GinkgoT().TempDir()
		var err error
		ledgerDB, err = libboltkv.OpenTemp(ctx)
		Expect(err).To(BeNil())
		sessionLedger = pkg.NewSessionLedgerStore(ledgerDB)
		paneLister = &mocks.PaneLister{}
		paneLister.ListReturns(map[int]pkg.Pane{}, nil)
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(clock.Now())
		// An empty vault: the specs below are about the event log, the registry
		// and the pane listing, so no task resolves and TaskName/TaskPath stay
		// empty. The vault itself is covered by the TaskIndex specs.
		resolver = pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			sessionLedger,
			paneLister,
			fixtureTaskIndex(GinkgoT().TempDir(), clock),
			clock,
		)
	})

	AfterEach(func() {
		Expect(ledgerDB.Close()).To(BeNil())
	})

	It("joins on the item's dedup key, so one producer's items do not share provenance", func() {
		// ⚠️ The correction this test locks in. A producer is a session, which
		// routinely holds several open items at once (measured live: 15 of 26
		// producers held more than one, one held six). Joining on the producer
		// would give both items below the same host and cwd, stamping one
		// session's values onto a row that belongs to a different item.
		writeEvents("producer-a",
			eventLine("key-one", "producer-a", "burn", "/w/one", "", "11")+
				eventLine("key-two", "producer-a", "burn", "/w/two", "", "22"))

		resolved := resolver.Resolve(ctx, pkg.Items{
			item("item-1", "producer-a", "key-one"),
			item("item-2", "producer-a", "key-two"),
		})

		Expect(resolved[pkg.ItemID("item-1")].Cwd).To(Equal("/w/one"))
		Expect(resolved[pkg.ItemID("item-2")].Cwd).To(Equal("/w/two"))
	})

	It("keeps the provenance-bearing line when a later close event shares the item id", func() {
		// The log is append-only and a close event carries no host, cwd or pane.
		// Letting it win would blank the provenance of every item that was ever
		// closed and re-read.
		writeEvents("producer-b",
			eventLine("key-close", "producer-b", "burn", "/w/keep", "AskUserQuestion", "33")+
				`{"item_id":"key-close","session_id":"producer-b","closed_by":"UserPromptSubmit"}`+"\n")

		resolved := resolver.Resolve(ctx, pkg.Items{item("item-3", "producer-b", "key-close")})

		Expect(resolved[pkg.ItemID("item-3")].Host).To(Equal("burn"))
		Expect(resolved[pkg.ItemID("item-3")].Cwd).To(Equal("/w/keep"))
		Expect(resolved[pkg.ItemID("item-3")].Tool).To(Equal("AskUserQuestion"))
	})

	It("shows the pane when it validates against the session's current registry name", func() {
		writeSession("111", "producer-c", "⚙ Deploy Vulnerability Fix Agent to Octopus Dev")
		writeEvents("producer-c", eventLine("key-ok", "producer-c", "burn", "/w/c", "", "928"))
		paneLister.ListReturns(map[int]pkg.Pane{
			928: {PaneID: 928, Title: "◑ Deploy Vulnerability Fix Agent to Octopus Dev"},
		}, nil)

		resolved := resolver.Resolve(ctx, pkg.Items{item("item-4", "producer-c", "key-ok")})
		provenance := resolved[pkg.ItemID("item-4")]

		Expect(provenance.PaneRecorded).To(BeTrue())
		Expect(provenance.Routable).To(BeTrue())
		Expect(provenance.Pane).To(Equal("928"))
	})

	It("withholds the pane when it exists but belongs to another session", func() {
		// § Silence 7's case: the id resolves, so an existence-only check passes,
		// but the pane is somebody else's. This is the headless worker inheriting
		// its spawner's WEZTERM_PANE.
		writeSession("111", "producer-d", "⚙ Deploy Vulnerability Fix Agent")
		writeEvents("producer-d", eventLine("key-bad", "producer-d", "burn", "/w/d", "", "928"))
		paneLister.ListReturns(map[int]pkg.Pane{
			928: {PaneID: 928, Title: "◑ Somebody Else's Session"},
		}, nil)

		resolved := resolver.Resolve(ctx, pkg.Items{item("item-5", "producer-d", "key-bad")})
		provenance := resolved[pkg.ItemID("item-5")]

		Expect(provenance.PaneRecorded).To(BeTrue())
		Expect(provenance.Routable).To(BeFalse())
		// Withheld, not substituted: the id is absent from what the page may render.
		Expect(provenance.Pane).To(BeEmpty())
		// The rest of the row still resolves — a bad pane does not blank the host.
		Expect(provenance.Host).To(Equal("burn"))
	})

	It("carries the recorded pane unvalidated when the pane listing cannot be read", func() {
		// ⚠️ AMENDED 2026-10-08 — [[A Card Loses Its Jump Button While the
		// Session's Pane Is Still Open]]. The original requirement stands: the
		// first implementation flattened this failure into an empty map, which
		// marked every row `unroutable` — asserting the pane does not resolve to
		// this session, which an unreadable listing cannot establish. The pane is
		// still neither validated nor disowned.
		//
		// What the original got wrong is the consequence. "No claim at all" is
		// indistinguishable from "the producer recorded nothing", and the page
		// rendered both as "No pane was recorded for this item" — so the board's
		// OWN failed read reached the operator as a fact about the item, and the
		// row lost its jump control with no true explanation. The claim is still
		// withheld; the recorded id is now carried separately and marked
		// unvalidated.
		writeSession("111", "producer-x", "⚙ Some Session")
		writeEvents("producer-x", eventLine("key-x", "producer-x", "burn", "/w/x", "", "928"))
		paneLister.ListReturns(nil, errors.New(ctx, "wezterm not found"))

		provenance := resolver.Resolve(
			ctx,
			pkg.Items{item("item-x", "producer-x", "key-x")},
		)[pkg.ItemID("item-x")]

		// Still neither validated nor disowned, so nothing presents this id as
		// confirmed.
		Expect(provenance.Routable).To(BeFalse())
		Expect(provenance.Pane).To(BeEmpty())
		// ⚠️ PaneRecorded is now TRUE, and that is the accurate answer: the event
		// DID record a pane. It was false only because the row had nowhere to say
		// "a pane was recorded and I could not check it".
		Expect(provenance.PaneRecorded).To(BeTrue())
		Expect(provenance.PaneListingUnreadable).To(BeTrue())
		Expect(provenance.RecordedPane).To(Equal("928"))
		// The rest of the row still resolves — an unreadable listing is not a
		// reason to drop host, cwd or tool.
		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Cwd).To(Equal("/w/x"))
	})

	It("retries the pane listing once, so a transient hiccup never reaches the row", func() {
		// ⚠️ The retry is the whole reason a transient mux hiccup does not cost a
		// card its jump control, and until this spec nothing pinned it: every other
		// unreadable-listing case uses ListReturns, which answers BOTH attempts the
		// same way, so the branch the performance argument rests on was never
		// exercised. The first attempt fails and the second succeeds — the shape the
		// retry exists for.
		writeSession("111", "producer-retry", "⚙ Session R")
		writeEvents(
			"producer-retry",
			eventLine("key-retry", "producer-retry", "burn", "/w/r", "", "928"),
		)
		paneLister.ListReturnsOnCall(0, nil, errors.New(ctx, "wezterm not found"))
		paneLister.ListReturnsOnCall(1, map[int]pkg.Pane{
			928: {PaneID: 928, Title: "◑ Session R"},
		}, nil)

		provenance := resolver.Resolve(
			ctx,
			pkg.Items{item("item-retry", "producer-retry", "key-retry")},
		)[pkg.ItemID("item-retry")]

		// The retry converted a transient failure into a VALIDATED pane, so the row
		// needs no unvalidated marker at all — which is the outcome the retry exists
		// to produce, and the opposite of the unreadable-listing case above.
		Expect(provenance.Pane).To(Equal("928"))
		Expect(provenance.Routable).To(BeTrue())
		Expect(provenance.PaneListingUnreadable).To(BeFalse())
		Expect(provenance.RecordedPane).To(BeEmpty())
		Expect(paneLister.ListCallCount()).To(Equal(2))
	})

	It(
		"makes no claim for an item whose producer wrote no event log and is not in the registry",
		func() {
			// ⚠️ The retitle is the point. This case used to stand for "no event
			// log", and it no longer does: an item with no event line now resolves
			// through the name-keyed fallback when its session is nameable. What
			// this actually covers is the *unnameable* session — the producer is in
			// neither the log nor the registry — and that is the case that must
			// still render nothing.
			resolved := resolver.Resolve(
				ctx,
				pkg.Items{item("item-6", "producer-absent", "key-absent")},
			)
			provenance := resolved[pkg.ItemID("item-6")]

			Expect(provenance.Resolved()).To(BeFalse())
			Expect(provenance.PaneRecorded).To(BeFalse())
		},
	)

	It("resolves a pane for an item whose producer wrote no line for its dedup key", func() {
		// Cause 1 of the second resolution source. The producer's log exists and
		// carries other items, but nothing for this item's dedup key — the live
		// shape, where the log postdates the push. The registry and the pane
		// listing are the only remaining route to the pane.
		writeEvents("producer-h",
			eventLine("some-other-key", ledgerSessionID("h"), "burn", "/w/other", "", "77"))
		writeSession("1", ledgerSessionID("h"), "⚙ Session H")
		paneLister.ListReturns(map[int]pkg.Pane{
			12: {PaneID: 12, Title: "✳ ⚙ Session H"},
		}, nil)

		resolved := resolver.Resolve(
			ctx,
			pkg.Items{sessionItem("item-11", "producer-h", "key-h", ledgerSessionID("h"))},
		)

		provenance := resolved[pkg.ItemID("item-11")]
		Expect(provenance.Pane).To(Equal("12"))
		Expect(provenance.PaneRecorded).To(BeTrue())
		Expect(provenance.Routable).To(BeTrue())
	})

	It("resolves a pane for a producer id carrying the session: prefix", func() {
		// Cause 2. `session:` belongs on the item's LivenessRef, never on its
		// ProducerID, but ProducerID is validated only as non-empty so a
		// producer can push the marker in the wrong field. readEvents then opens
		// `session:<id>.events.jsonl`, which cannot exist — the log is named for
		// the bare id.
		//
		// The bare log deliberately exists and carries a DIFFERENT key. That is
		// the pair that makes this test about the prefix rather than about a
		// missing log: the prefixed name is absent, the bare name is present, and
		// the item's own key is in neither — so the only route to pane 34 is the
		// session join. Writing `key-j` into the bare log instead would let the
		// event path resolve it and the prefix would never be exercised.
		writeEvents(ledgerSessionID("j"),
			eventLine("some-other-key", ledgerSessionID("j"), "burn", "/w/j", "", "88"))
		writeSession("2", ledgerSessionID("j"), "⚙ Session J")
		paneLister.ListReturns(map[int]pkg.Pane{
			34: {PaneID: 34, Title: "◐ ⚙ Session J"},
		}, nil)

		_, err := os.Stat(filepath.Join(stateDir, "session:"+ledgerSessionID("j")+".events.jsonl"))
		Expect(os.IsNotExist(err)).To(BeTrue(), "the prefixed log must not exist")
		bare, err := os.ReadFile(filepath.Join(stateDir, ledgerSessionID("j")+".events.jsonl"))
		Expect(err).To(BeNil())
		Expect(string(bare)).To(ContainSubstring("some-other-key"))
		Expect(string(bare)).NotTo(ContainSubstring("key-j"))

		resolved := resolver.Resolve(
			ctx,
			pkg.Items{
				sessionItem(
					"item-12",
					"session:"+ledgerSessionID("j"),
					"key-j",
					ledgerSessionID("j"),
				),
			},
		)

		provenance := resolved[pkg.ItemID("item-12")]
		Expect(provenance.Pane).To(Equal("34"))
		Expect(provenance.PaneRecorded).To(BeTrue())
	})

	It("makes no claim when the session is registered but owns no matching pane", func() {
		// The negative half, and the one that keeps the fallback honest: the
		// session is nameable, so OwnsPane would treat an empty name as
		// unprovable-and-therefore-owned, but there is no pane whose title
		// matches. Nothing is claimed and nothing is marked unroutable — there
		// is no recorded pane to distrust.
		writeSession("3", ledgerSessionID("k"), "⚙ Session K")
		paneLister.ListReturns(map[int]pkg.Pane{
			56: {PaneID: 56, Title: "⚙ Some Other Session"},
		}, nil)

		resolved := resolver.Resolve(
			ctx,
			pkg.Items{sessionItem("item-13", ledgerSessionID("k"), "key-k", ledgerSessionID("k"))},
		)

		provenance := resolved[pkg.ItemID("item-13")]
		Expect(provenance.Resolved()).To(BeFalse())
		Expect(provenance.PaneRecorded).To(BeFalse())
	})

	It(
		"selects only the pane whose glyph-stripped title matches, not the first pane found",
		func() {
			// Positive control (a): a fallback that returned the first pane it saw
			// would pass every other test in this file. The matching pane is
			// deliberately not the first in map order.
			writeSession("4", ledgerSessionID("l"), "⚙ Session L")
			paneLister.ListReturns(map[int]pkg.Pane{
				90: {PaneID: 90, Title: "⚙ Unrelated"},
				91: {PaneID: 91, Title: "⚙ Session L"},
				92: {PaneID: 92, Title: "⚙ Also Unrelated"},
			}, nil)

			resolved := resolver.Resolve(
				ctx,
				pkg.Items{
					sessionItem("item-14", ledgerSessionID("l"), "key-l", ledgerSessionID("l")),
				},
			)

			Expect(resolved[pkg.ItemID("item-14")].Pane).To(Equal("91"))
		},
	)

	It("makes no claim when the pane listing cannot be read", func() {
		// Same direction as build: an unreadable listing proves nothing, so the
		// row makes no pane claim at all rather than being marked unroutable.
		writeSession("5", ledgerSessionID("m"), "⚙ Session M")
		paneLister.ListReturns(nil, errors.New(ctx, "wezterm unreachable"))

		resolved := resolver.Resolve(
			ctx,
			pkg.Items{sessionItem("item-15", ledgerSessionID("m"), "key-m", ledgerSessionID("m"))},
		)

		provenance := resolved[pkg.ItemID("item-15")]
		Expect(provenance.Resolved()).To(BeFalse())
		Expect(provenance.PaneRecorded).To(BeFalse())
	})

	It("still prefers the event log when the item has a line for its dedup key", func() {
		// The regression guard: the fallback must not displace the logged path.
		// The log says pane 61 and the registry-name join would say 62; the log
		// wins, and host/cwd still come from the event.
		writeEvents(
			"producer-n",
			eventLine("key-n", ledgerSessionID("n"), "burn", "/w/n", "", "61"),
		)
		writeSession("6", ledgerSessionID("n"), "⚙ Session N")
		paneLister.ListReturns(map[int]pkg.Pane{
			61: {PaneID: 61, Title: "⚙ Session N"},
			62: {PaneID: 62, Title: "⚙ Session N"},
		}, nil)

		resolved := resolver.Resolve(ctx, pkg.Items{item("item-16", "producer-n", "key-n")})

		provenance := resolved[pkg.ItemID("item-16")]
		Expect(provenance.Pane).To(Equal("61"))
		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Cwd).To(Equal("/w/n"))
	})

	It("resolves nothing when the state directory is unavailable", func() {
		// The standalone case: a store running for k8s agents, cron jobs or
		// dark-factory runs has no Claude Code state directory at all.
		unavailable := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(filepath.Join(stateDir, "does-not-exist")),
			filepath.Join(sessionsDir, "does-not-exist"),
			sessionLedger,
			paneLister,
			fixtureTaskIndex(GinkgoT().TempDir(), clock),
			clock,
		)

		resolved := unavailable.Resolve(ctx, pkg.Items{item("item-7", "producer-e", "key-e")})

		Expect(resolved[pkg.ItemID("item-7")].Resolved()).To(BeFalse())
	})

	It("reads the pane listing once for a whole page rather than once per row", func() {
		writeEvents("producer-f", eventLine("key-f1", "producer-f", "burn", "/w/f", "", "44"))

		resolver.Resolve(ctx, pkg.Items{
			item("item-8", "producer-f", "key-f1"),
			item("item-9", "producer-f", "key-f1"),
			item("item-10", "producer-g", "key-g"),
		})

		Expect(paneLister.ListCallCount()).To(Equal(1))
	})

	// advanceClock moves the resolver's injected clock past the two-second
	// host-snapshot window, so the next Resolve re-reads the pane listing, the
	// session registry and the spawn ledger. The specs drive the clock rather
	// than sleeping, per the repo's time-injection rule.
	advanceClock := func() {
		clock.SetNow(clock.Now().Add(libtime.Duration(3 * 1e9)))
	}

	// releaseOnce returns a closer for ch that closes it exactly once, so it can be
	// called from the happy path AND deferred as a cleanup without panicking on the
	// second call. ⚠️ The defer is the point: without it, a spec that fails before
	// its own close leaks the refresher goroutine parked in the lister stub for the
	// rest of the suite. That is harmless with today's fake — mocks.PaneLister
	// releases its mutex before invoking the stub, and the fake is rebuilt per spec
	// — but the failure mode of a regression test should not depend on the fake
	// happening to be harmless after the fact.
	releaseOnce := func(ch chan struct{}) func() {
		var once sync.Once
		return func() { once.Do(func() { close(ch) }) }
	}

	It("reads the host snapshot once inside the window and again past it", func() {
		// The cache is what stops the live stream's cost scaling with the number
		// of connected clients: every store change wakes every stream, and each
		// one would otherwise re-read the pane listing (a subprocess), the
		// registry and the 1,114-file ledger.
		//
		// ⚠️ Past the window the resolve no longer reads at all: it serves the
		// snapshot already in hand and refreshes behind the request, so the fresh
		// value arrives on a LATER resolve. The stale return is asserted directly,
		// and the refresh is proven to have run by the listing count reaching 2 —
		// the count cannot express "the request path did not read", because the
		// background goroutine's call is indistinguishable from a request-path
		// one; the synchronous-return spec below is where that property is
		// pinned.
		writeSessionWithSource("1", ledgerSessionID("w"), "Before Name", "user")
		writeEvents("producer-w", eventLine("key-w", "producer-w", "burn", "/w/w", "", ""))
		items := pkg.Items{
			sessionItem("item-w", "producer-w", "key-w", ledgerSessionID("w")),
		}

		resolver.Resolve(ctx, items)
		Expect(paneLister.ListCallCount()).To(Equal(1))

		// A second resolve inside the window is served from the cache.
		resolver.Resolve(ctx, items)
		Expect(paneLister.ListCallCount()).To(Equal(1))

		advanceClock()
		writeSessionWithSource("1", ledgerSessionID("w"), "After Name", "user")

		// Past the window: the snapshot in hand is served — copied under the lock
		// before the refresh goroutine is scheduled — and the refresh starts
		// behind this request rather than in front of it.
		third := resolver.Resolve(ctx, items)[pkg.ItemID("item-w")]
		Expect(third.SessionName).To(Equal("Before Name"))

		// The background refresh is what reads the listing now, so the count
		// reaches 2 without this resolve having read anything itself.
		Eventually(paneLister.ListCallCount, "2s").Should(Equal(2))

		// A further resolve, once the refresh has published, serves the fresh
		// snapshot — with no third read.
		Eventually(func() string {
			return string(resolver.Resolve(ctx, items)[pkg.ItemID("item-w")].SessionName)
		}, "2s").Should(Equal("After Name"))
		Expect(paneLister.ListCallCount()).To(Equal(2))
	})

	It("returns without waiting for the refresh it starts past the window",
		func(_ SpecContext) {
			// ⚠️ The discriminating spec for the whole change. The pane listing is
			// held open and the clock is advanced past the window, so the resolve
			// below is a post-window caller — and it must return WHILE THE LISTING
			// IS STILL HELD. The assertion is that the call returned at all: an
			// implementation that reintroduced the synchronous read would park
			// inside the stub and hang this spec rather than pass it. Asserting
			// only that some later resolve eventually sees fresh data would pass
			// against the blocking implementation, which is exactly what this
			// exists to rule out.
			writeSessionWithSource("1", ledgerSessionID("nowait"), "Before Name", "user")
			items := pkg.Items{
				sessionItem(
					"item-nowait",
					"producer-nowait",
					"key-nowait",
					ledgerSessionID("nowait"),
				),
			}

			Expect(resolver.Resolve(ctx, items)[pkg.ItemID("item-nowait")].SessionName).
				To(Equal("Before Name"))

			advanceClock()
			writeSessionWithSource("1", ledgerSessionID("nowait"), "After Name", "user")

			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			releaseAll := releaseOnce(release)
			DeferCleanup(releaseAll)
			paneLister.ListCalls(func(context.Context) (map[int]pkg.Pane, error) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return map[int]pkg.Pane{}, nil
			})

			// No extra goroutine, no Eventually and no timeout: a plain synchronous
			// call. If the request path waits on the refresh, this never returns.
			served := resolver.Resolve(ctx, items)[pkg.ItemID("item-nowait")]
			Expect(served.SessionName).To(Equal("Before Name"))

			// The refresh is behind the request, so it is the one parked in the
			// stub — released here so the refreshed value can be observed.
			Eventually(entered, "2s").Should(Receive())
			releaseAll()

			Eventually(func() string {
				return string(resolver.Resolve(ctx, items)[pkg.ItemID("item-nowait")].SessionName)
			}, "2s").Should(Equal("After Name"))
		},
		// A regression must fail fast rather than park the suite for Go's
		// ten-minute default. ⚠️ GracePeriod(0) is load-bearing: Ginkgo's default
		// 30-second grace period would wait for the parked node to exit, and a
		// node blocked inside a synchronous Resolve never will — so the leak is
		// declared immediately and the DeferCleanup above releases the stub.
		NodeTimeout(5*time.Second),
		GracePeriod(0),
	)

	It("does not let the request's cancellation kill the background refresh",
		func() {
			// ⚠️ The boundary this change crosses, and the one thing the specs
			// above cannot catch: they all resolve with context.Background(), so a
			// refresh handed the request's plain ctx would satisfy every one of
			// them and still cancel every real refresh in production. The ctx
			// Resolve receives IS the HTTP request's and is cancelled the moment
			// the response is written — which is before a background refresh
			// finishes.
			writeSessionWithSource("1", ledgerSessionID("cancel"), "Before Name", "user")
			items := pkg.Items{
				sessionItem(
					"item-cancel",
					"producer-cancel",
					"key-cancel",
					ledgerSessionID("cancel"),
				),
			}

			Expect(resolver.Resolve(ctx, items)[pkg.ItemID("item-cancel")].SessionName).
				To(Equal("Before Name"))

			advanceClock()
			writeSessionWithSource("1", ledgerSessionID("cancel"), "After Name", "user")

			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			releaseAll := releaseOnce(release)
			DeferCleanup(releaseAll)
			paneLister.ListCalls(func(context.Context) (map[int]pkg.Pane, error) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return map[int]pkg.Pane{}, nil
			})

			// ⚠️ Cancelled BEFORE the post-window resolve, not after it returns.
			// readHostState evaluates its struct literal in source order —
			// sessionNames and sessionModes run before panes.List — so holding the
			// pane listing open gates the refresh only AFTER it has already read
			// the registry and the ledger. Cancelling afterwards would let a
			// bare-ctx implementation finish the registry read first and publish
			// the fresh name, and this spec would then pass against the very
			// implementation it exists to catch.
			requestCtx, cancel := context.WithCancel(ctx)
			cancel()
			resolver.Resolve(requestCtx, items)
			Eventually(entered, "2s").Should(Receive())

			releaseAll()

			// ⚠️ The refreshed VALUE, not merely "a snapshot was published".
			// readHostState never returns early on cancellation and refresh always
			// publishes, so a bare-ctx implementation publishes an empty-named
			// snapshot rather than no snapshot at all. Only the resolved name
			// separates the two implementations.
			Eventually(func() string {
				return string(resolver.Resolve(ctx, items)[pkg.ItemID("item-cancel")].SessionName)
			}, "2s").Should(Equal("After Name"))
		},
	)

	It(
		"serves the last good snapshot while a refresh is in flight instead of queueing behind it",
		func() {
			// ⚠️ The guard against the 2026-10-03 outage. The resolver used to hold
			// its mutex across the refresh, and the refresh runs a subprocess, so one
			// wedged `wezterm cli list` stalled every Resolve in the process: the board
			// page timed out at 25 s while /healthz and the API answered in 1 ms and
			// 20 ms, because neither of those calls Resolve. Here the listing is held
			// open on purpose, standing in for a mux that has stopped answering, and a
			// concurrent caller must be served the previous snapshot rather than block
			// behind it. The refresh itself is bounded separately, by
			// paneListingTimeout in the lister.
			// ⚠️ The assertion is on SessionName, not Pane. Pane carries the id the
			// event recorded, which is the same string in both snapshots and so cannot
			// tell a stale answer from a fresh one; the registry's name is what changes
			// underneath, and it is therefore what proves which snapshot was served.
			writeSessionWithSource("1", ledgerSessionID("block"), "Before Name", "user")
			writeSpawn(ledgerSessionID("block"), "interactive")
			items := pkg.Items{
				sessionItem("item-block", "producer-block", "key-block", ledgerSessionID("block")),
			}

			first := resolver.Resolve(ctx, items)[pkg.ItemID("item-block")]
			Expect(first.SessionName).To(Equal("Before Name"))

			// Past the window the next caller refreshes — and that refresh is held
			// open for as long as this spec needs, so the lock-free path is the only
			// way a concurrent caller can return at all.
			advanceClock()
			writeSessionWithSource("1", ledgerSessionID("block"), "After Name", "user")
			// Buffered send rather than a bare close. The single-flight contract admits
			// exactly one post-stub invocation today, so a close is correct as written —
			// but if that contract ever regresses, a second invocation would panic with
			// "close of closed channel" inside the resolver goroutine instead of failing
			// the assertion below, which is a far harder failure to read.
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			releaseAll := releaseOnce(release)
			DeferCleanup(releaseAll)
			paneLister.ListCalls(func(context.Context) (map[int]pkg.Pane, error) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return map[int]pkg.Pane{}, nil
			})

			refresher := make(chan pkg.Provenances, 1)
			go func() { refresher <- resolver.Resolve(ctx, items) }()
			// Waiting for List to be entered is what makes the race deterministic:
			// the refreshing flag is set before the call, so by here the concurrent
			// caller below is guaranteed to take the stale-snapshot path rather than
			// becoming a second refresher.
			Eventually(entered).Should(Receive())

			concurrent := make(chan pkg.Provenances, 1)
			go func() { concurrent <- resolver.Resolve(ctx, items) }()

			// A timeout here IS the regression: it means the caller queued behind the
			// in-flight subprocess instead of being served the last good snapshot.
			var stale pkg.Provenances
			Eventually(concurrent, "2s").Should(Receive(&stale))
			// ⚠️ The stale snapshot, not the refreshed one. That is what proves the
			// caller was served the last good host state rather than queueing behind
			// the in-flight subprocess and then reading the registry that changed
			// while it waited — a fresh read here would satisfy a mere "it returned".
			Expect(stale[pkg.ItemID("item-block")].SessionName).To(Equal("Before Name"))

			releaseAll()
			// ⚠️ A FURTHER resolve, not the refresher channel. Under the new
			// contract that goroutine returned the stale snapshot the moment it
			// was called — the refresh it starts runs BEHIND the request — so its
			// value is the stale one and says nothing about freshness. It is
			// drained and discarded; the refreshed snapshot arrives on the next
			// caller, once the background refresh has published.
			var discarded pkg.Provenances
			Eventually(refresher, "2s").Should(Receive(&discarded))
			Eventually(func() string {
				return string(resolver.Resolve(ctx, items)[pkg.ItemID("item-block")].SessionName)
			}, "2s").Should(Equal("After Name"))
		},
	)

	It(
		"lets concurrent callers each refresh on a cold start, where no snapshot exists to serve",
		func() {
			// ⚠️ The one branch of hostState that is NOT single-flight, pinned so it is
			// a stated contract rather than an accident. The stale-serve branch requires
			// cached != nil, so with no snapshot yet every concurrent caller falls
			// through and refreshes — and a cold start is exactly when many streams
			// wake at once. The exposure is bounded rather than unbounded: each caller
			// runs exactly one exec, itself bounded by paneListingTimeout.
			writeSessionWithSource("1", ledgerSessionID("cold"), "Cold Name", "user")
			items := pkg.Items{
				sessionItem("item-cold", "producer-cold", "key-cold", ledgerSessionID("cold")),
			}

			entries := make(chan struct{}, 4)
			release := make(chan struct{})
			releaseAll := releaseOnce(release)
			DeferCleanup(releaseAll)
			paneLister.ListCalls(func(context.Context) (map[int]pkg.Pane, error) {
				entries <- struct{}{}
				<-release
				return map[int]pkg.Pane{}, nil
			})

			first := make(chan pkg.Provenances, 1)
			second := make(chan pkg.Provenances, 1)
			go func() { first <- resolver.Resolve(ctx, items) }()
			go func() { second <- resolver.Resolve(ctx, items) }()

			// Both must reach the lister: neither can be served from a cache that has
			// never been written, so two entries is the assertion that this branch is
			// not single-flight. The call count is read while both are still blocked
			// inside the stub, so it is 2 by construction rather than by timing.
			Eventually(entries, "2s").Should(Receive())
			Eventually(entries, "2s").Should(Receive())
			Expect(paneLister.ListCallCount()).To(Equal(2))

			releaseAll()
			var got pkg.Provenances
			Eventually(first, "2s").Should(Receive(&got))
			Expect(got[pkg.ItemID("item-cold")].SessionName).To(Equal("Cold Name"))
			Eventually(second, "2s").Should(Receive(&got))
			Expect(got[pkg.ItemID("item-cold")].SessionName).To(Equal("Cold Name"))
		},
	)

	It(
		"does not clear the in-flight token for a refresh it did not start",
		func() {
			// ⚠️ The token's whole point, and the defect a bool had. Two cold callers
			// both start a refresh; with a bool the first to finish cleared the marker
			// for the second, still parked in its exec, so a third caller arriving once
			// the window had lapsed found the cache stale AND the marker clear and
			// started a third subprocess alongside it. Under a wedged mux a refresh
			// takes the full paneListingTimeout — longer than provenanceCacheWindow —
			// so that was the ordinary case there, not a race.
			writeSessionWithSource("1", ledgerSessionID("token"), "Token Name", "user")
			items := pkg.Items{
				sessionItem("item-token", "producer-token", "key-token", ledgerSessionID("token")),
			}

			// Each invocation gets its own release, so the spec can finish one
			// refresher while deliberately leaving the other parked.
			entered := make(chan chan struct{}, 4)
			paneLister.ListCalls(func(context.Context) (map[int]pkg.Pane, error) {
				release := make(chan struct{})
				entered <- release
				<-release
				return map[int]pkg.Pane{}, nil
			})

			first := make(chan pkg.Provenances, 1)
			go func() { first <- resolver.Resolve(ctx, items) }()
			// ⚠️ The second caller starts only once the first is inside the lister, so
			// the token order is deterministic rather than raced: the second is always
			// the one whose token ends up stored, and the first is always the one whose
			// deferred clear must leave it alone. Launching both at once makes the spec
			// depend on which goroutine is scheduled last — and if the first to finish
			// also happens to be the last to claim the token, clearing it is CORRECT,
			// so the spec would fail on a resolver that is behaving properly. That is
			// how this spec first failed.
			firstRelease := releaseOnce(<-entered)
			DeferCleanup(firstRelease)

			second := make(chan pkg.Provenances, 1)
			go func() { second <- resolver.Resolve(ctx, items) }()
			secondRelease := releaseOnce(<-entered)
			DeferCleanup(secondRelease)

			// Finish the first refresher. It publishes, and its deferred clear must not
			// take the second one's token with it.
			firstRelease()
			var published pkg.Provenances
			Eventually(first, "2s").Should(Receive(&published))
			Expect(published[pkg.ItemID("item-token")].SessionName).To(Equal("Token Name"))

			// Let the window lapse while the second refresher is still parked, then
			// arrive as a third caller. It must be served the published snapshot rather
			// than start a subprocess of its own — which is exactly what a bool let
			// through, and what makes the call count below read 3 instead of 2.
			advanceClock()
			third := make(chan pkg.Provenances, 1)
			go func() { third <- resolver.Resolve(ctx, items) }()
			var served pkg.Provenances
			Eventually(third, "2s").Should(Receive(&served))
			Expect(served[pkg.ItemID("item-token")].SessionName).To(Equal("Token Name"))
			Expect(paneLister.ListCallCount()).To(Equal(2))

			secondRelease()
			Eventually(second, "2s").Should(Receive(&published))
		},
	)

	It("serves the registry and the ledger from the cache inside the window", func() {
		// ⚠️ The pane-lister count alone cannot prove sessionNames and
		// sessionModes are cached. This case changes both on disk and shows the
		// change is not observed until the window lapses, which is what proves
		// those two reads are served from the same snapshot.
		writeSessionWithSource("1", ledgerSessionID("cached"), "Before Name", "user")
		writeSpawn(ledgerSessionID("cached"), "interactive")
		items := pkg.Items{
			sessionItem("item-cached", "producer-cached", "key-cached", ledgerSessionID("cached")),
		}

		first := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached")]
		Expect(first.SessionName).To(Equal("Before Name"))
		Expect(first.Headless).To(BeFalse())

		// Both files change on disk. Inside the window neither change is seen.
		writeSessionWithSource("1", ledgerSessionID("cached"), "After Name", "user")
		writeSpawn(ledgerSessionID("cached"), "headless")

		second := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached")]
		Expect(second.SessionName).To(Equal("Before Name"))
		Expect(second.Headless).To(BeFalse())

		// Past the window the resolve serves the snapshot it already holds and
		// refreshes behind the request, so the fresh registry and ledger are NOT
		// on this return — they arrive on a later resolve once the background
		// refresh has published.
		advanceClock()
		third := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached")]
		Expect(third.SessionName).To(Equal("Before Name"))
		Expect(third.Headless).To(BeFalse())

		Eventually(func() bool {
			refreshed := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached")]
			return refreshed.SessionName == "After Name" && refreshed.Headless
		}, "2s").Should(BeTrue())
	})

	It("carries a pane listing error through the cache and never serves it as success", func() {
		// The fail-closed direction requirement 5 pins: an unreadable listing
		// yields no VALIDATED pane claim, and a cached error is not later replaced
		// by a successful listing until the window lapses. ⚠️ The recorded id is
		// carried unvalidated alongside — see the amended spec above — so the row
		// can still name the read that failed instead of claiming the item never
		// had a pane.
		writeSession("111", "producer-cached-err", "⚙ Session E")
		writeEvents(
			"producer-cached-err",
			eventLine("key-cached-err", "producer-cached-err", "burn", "/w/e", "", "928"),
		)
		items := pkg.Items{item("item-cached-err", "producer-cached-err", "key-cached-err")}

		paneLister.ListReturns(nil, errors.New(ctx, "wezterm unreachable"))
		first := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached-err")]
		Expect(first.PaneRecorded).To(BeTrue())
		Expect(first.PaneListingUnreadable).To(BeTrue())
		Expect(first.RecordedPane).To(Equal("928"))
		Expect(first.Pane).To(BeEmpty())
		// The rest of the row still resolves — an unreadable listing is not a
		// reason to drop host, cwd or tool.
		Expect(first.Host).To(Equal("burn"))

		// A listing that would now succeed is not consulted inside the window:
		// the cached error stands and still makes no pane claim.
		paneLister.ListReturns(map[int]pkg.Pane{
			928: {PaneID: 928, Title: "◑ Session E"},
		}, nil)
		second := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached-err")]
		Expect(second.PaneRecorded).To(BeTrue())
		Expect(second.RecordedPane).To(Equal("928"))
		Expect(second.Pane).To(BeEmpty())

		// Past the window the resolve serves the cached error and refreshes
		// behind the request, so it still makes no pane claim. The fresh listing
		// resolves the pane on a later resolve, once the refresh has published.
		advanceClock()
		third := resolver.Resolve(ctx, items)[pkg.ItemID("item-cached-err")]
		Expect(third.PaneRecorded).To(BeTrue())
		Expect(third.RecordedPane).To(Equal("928"))
		Expect(third.Pane).To(BeEmpty())

		Eventually(func() string {
			return resolver.Resolve(ctx, items)[pkg.ItemID("item-cached-err")].Pane
		}, "2s").Should(Equal("928"))
	})

	It("does not race when many resolves share one resolver", func() {
		// ⚠️ make precommit runs with -race=false, so a data race in the cache
		// guard would not be reported here. This case exists to drive concurrent
		// Resolve calls through the same resolver — the shape the SSE stream
		// produces with many open boards — so the mutex-guarded check-and-refresh
		// is exercised under contention rather than only serially.
		writeEvents("producer-conc", eventLine("key-conc", "producer-conc", "burn", "/w/c", "", ""))
		items := pkg.Items{item("item-conc", "producer-conc", "key-conc")}

		funcs := make([]run.Func, 0, 8)
		for i := 0; i < 8; i++ {
			funcs = append(funcs, func(ctx context.Context) error {
				resolver.Resolve(ctx, items)
				return nil
			})
		}
		Expect(run.CancelOnFirstErrorWait(ctx, funcs...)).To(BeNil())
		Expect(paneLister.ListCallCount()).To(BeNumerically(">=", 1))
	})

	// withVault is the BeforeEach resolver plus a task index over vault. The
	// vault is per-spec rather than shared, so each case's fixture is the only
	// thing its index can see.
	withVault := func(vault string) pkg.ProvenanceResolver {
		return pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			sessionLedger,
			paneLister,
			fixtureTaskIndex(vault, clock),
			clock,
		)
	}

	It("resolves the vault task the item's session is anchored to", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Fix the board.md",
			"---\nclaude_session_id: "+ledgerSessionID("task")+"\nstatus: active\n---\n\nbody\n")
		writeEvents(
			"producer-task",
			eventLine("key-task", ledgerSessionID("task"), "burn", "/w/task", "", ""),
		)

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-task", "producer-task", "key-task", ledgerSessionID("task")),
		})[pkg.ItemID("item-task")]

		Expect(provenance.TaskName).To(Equal("Fix the board"))
		Expect(provenance.TaskPath).To(Equal("25 Tasks/Fix the board.md"))
		// The event-log branch still resolves everything it did before.
		Expect(provenance.Host).To(Equal("burn"))
	})

	It("resolves no task when no task file records the session", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Someone Else's Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("some-other-session")+"\n---\n")
		writeEvents(
			"producer-none",
			eventLine("key-none", ledgerSessionID("none"), "burn", "/w/n", "", ""),
		)

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-none", "producer-none", "key-none", ledgerSessionID("none")),
		})[pkg.ItemID("item-none")]

		Expect(provenance.TaskName).To(BeEmpty())
		Expect(provenance.TaskPath).To(BeEmpty())
		Expect(provenance.Host).To(Equal("burn"))
	})

	It("resolves the task for an item whose producer wrote no event log", func() {
		// ⚠️ The branch this test exists for. The producer wrote no event log at
		// all, and resolveByName reports ok=false — the session is in neither
		// the registry nor the pane listing — so the loop would otherwise store
		// no Provenance for this item at all and the task would be lost. The
		// task lookup must not depend on the pane branches.
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "No Log Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("nolog")+"\n---\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-nolog", "producer-nolog", "key-nolog", ledgerSessionID("nolog")),
		})[pkg.ItemID("item-nolog")]

		// No pane is claimed and no event-log value resolved.
		Expect(provenance.PaneRecorded).To(BeFalse())
		Expect(provenance.Pane).To(BeEmpty())
		// ⚠️ INVERTED from the previous prompt's assertion, which read
		// `Resolved() == false` while the task was carried but not drawn. The task
		// alone now makes the provenance render, and it has to: the template gates
		// the whole line on this method, so a task-carrying row reporting false
		// here would resolve the name correctly, draw it correctly, and never show
		// it. This is the exact row the change exists for — the one whose producer
		// wrote no event log, so the task is the only thing the card can say.
		Expect(provenance.Resolved()).To(BeTrue())
		// The task resolves anyway — it is an independent source.
		Expect(provenance.TaskName).To(Equal("No Log Task"))
		Expect(provenance.TaskPath).To(Equal("25 Tasks/No Log Task.md"))
	})

	It("resolves no task when no index was configured", func() {
		// The standalone host: no vault, so no index. Everything else still
		// resolves exactly as it did before the index existed.
		writeEvents(
			"producer-nil",
			eventLine("key-nil", ledgerSessionID("nil"), "burn", "/w/nil", "", ""),
		)
		nilIndex := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			sessionLedger,
			paneLister,
			nil,
			clock,
		)

		provenance := nilIndex.Resolve(ctx, pkg.Items{
			sessionItem("item-nil", "producer-nil", "key-nil", ledgerSessionID("nil")),
		})[pkg.ItemID("item-nil")]

		Expect(provenance.TaskName).To(BeEmpty())
		Expect(provenance.TaskPath).To(BeEmpty())
		Expect(provenance.Host).To(Equal("burn"))
	})

	It("resolves no task for an item that names no session", func() {
		// ProducerID is the bare `session:` marker with no id after it — the
		// one shape sessionIDFromItem reduces to "". The item names no session,
		// so there is nothing to look up and no task is guessed.
		vault := GinkgoT().TempDir()
		writeVaultTask(
			vault,
			"Orphan Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("orphan")+"\n---\n",
		)

		provenance := withVault(vault).Resolve(ctx, pkg.Items{pkg.Item{
			ItemID:     pkg.ItemID("item-orphan"),
			ProducerID: pkg.ProducerID("session:"),
			DedupKey:   pkg.DedupKey("key-orphan"),
		}})[pkg.ItemID("item-orphan")]

		Expect(provenance.TaskName).To(BeEmpty())
		Expect(provenance.TaskPath).To(BeEmpty())
	})

	It("resolves the production-touching fact from the task's own marker", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Deploy Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt")+"\n---\n\n"+
				"- [ ] ⚠️ production-touching — `make install`\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-pt", "producer-pt", "key-pt", ledgerSessionID("pt")),
		})[pkg.ItemID("item-pt")]

		// Positive control: the task resolved, so the boolean below is read from
		// a task that was actually found rather than from a miss.
		Expect(provenance.TaskName).To(Equal("Deploy Task"))
		Expect(provenance.ProductionTouching).To(BeTrue())
	})

	It("resolves not production-touching when the phrase appears only in prose", func() {
		// ⚠️ The false positive the list-item form exists to avoid. Every prose
		// shape the vault writes the phrase in is here, and none of them is the
		// marker: the phrase in a checkbox bullet that is not the marker, the
		// phrase mid-sentence in a paragraph, and the phrase in a non-checkbox
		// bullet. A substring match fires on all three and removes a control the
		// operator needs.
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Prose Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt-prose")+"\n---\n\n"+
				"# Success Criteria\n\n"+
				"- [ ] SC2: a production-touching park renders the Allow / Deny pair\n\n"+
				"# Progress\n\n"+
				"The production-touching marker is authored by the operator, so the board "+
				"reads the declaration rather than guessing from the command.\n\n"+
				"- The production-touching marker is authored by the operator\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-pt-prose", "producer-pt-prose", "key-pt-prose", ledgerSessionID("pt-prose")),
		})[pkg.ItemID("item-pt-prose")]

		Expect(provenance.TaskName).To(Equal("Prose Task"))
		Expect(provenance.ProductionTouching).To(BeFalse())
	})

	It("resolves production-touching for a marker on a checked box", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Checked Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt-checked")+"\n---\n\n"+
				"- [x] ⚠️ production-touching — `make install`\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem(
				"item-pt-checked",
				"producer-pt-checked",
				"key-pt-checked",
				ledgerSessionID("pt-checked"),
			),
		})[pkg.ItemID("item-pt-checked")]

		Expect(provenance.TaskName).To(Equal("Checked Task"))
		Expect(provenance.ProductionTouching).To(BeTrue())
	})

	It("resolves production-touching for a marker on a slash box", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Slash Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt-slash")+"\n---\n\n"+
				"- [/] ⚠️ production-touching — `make install`\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-pt-slash", "producer-pt-slash", "key-pt-slash", ledgerSessionID("pt-slash")),
		})[pkg.ItemID("item-pt-slash")]

		Expect(provenance.TaskName).To(Equal("Slash Task"))
		Expect(provenance.ProductionTouching).To(BeTrue())
	})

	It("resolves production-touching for a marker written without the warning glyph", func() {
		// ⚠️ The case the `(?:⚠️?)?` outer group exists for. The glyph is two
		// code points, so a bare `⚠️?` would still require the base glyph and
		// silently fail this spelling.
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Glyphless Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt-glyphless")+"\n---\n\n"+
				"- [ ] production-touching — `make install`\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem(
				"item-pt-glyphless",
				"producer-pt-glyphless",
				"key-pt-glyphless",
				ledgerSessionID("pt-glyphless"),
			),
		})[pkg.ItemID("item-pt-glyphless")]

		Expect(provenance.TaskName).To(Equal("Glyphless Task"))
		Expect(provenance.ProductionTouching).To(BeTrue())
	})

	It("resolves not production-touching when the session resolves no task", func() {
		// The vault holds a marker, but for a different session. The fail-open
		// direction: no task for this session leaves the fact false, and false
		// renders the pair.
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Other Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("pt-other")+"\n---\n\n"+
				"- [ ] ⚠️ production-touching — `make install`\n")
		writeEvents(
			"producer-pt-none",
			eventLine("key-pt-none", ledgerSessionID("pt-none"), "burn", "/w/pt", "", ""),
		)

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-pt-none", "producer-pt-none", "key-pt-none", ledgerSessionID("pt-none")),
		})[pkg.ItemID("item-pt-none")]

		// Positive control: the item's event-log provenance still resolved.
		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.ProductionTouching).To(BeFalse())
	})

	It("resolves the goal and the topic a task's goals list names", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(
			vault,
			"Fix the board.md",
			"---\nclaude_session_id: "+ledgerSessionID(
				"goal",
			)+"\ngoals:\n  - \"[[Fix the Board]]\"\n---\n\nbody\n",
		)
		writeVaultFile(vault, "24 Goals", "Fix the Board.md", "---\ntitle: Fix the Board\n---\n")
		writeVaultFile(vault, "23 Topics", "Attention Board Polish.md",
			"---\ntitle: Attention Board Polish\n---\n\n## Goals\n\n- [[Fix the Board]]\n")
		writeEvents(
			"producer-goal",
			eventLine("key-goal", ledgerSessionID("goal"), "burn", "/w/goal", "", ""),
		)

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-goal", "producer-goal", "key-goal", ledgerSessionID("goal")),
		})[pkg.ItemID("item-goal")]

		Expect(provenance.GoalName).To(Equal("Fix the Board"))
		Expect(provenance.GoalPath).To(Equal("24 Goals/Fix the Board.md"))
		Expect(provenance.TopicName).To(Equal("Attention Board Polish"))
		Expect(provenance.TopicPath).To(Equal("23 Topics/Attention Board Polish.md"))
		// The goal and the topic derive from the task, and a resolved task always
		// carries a non-empty name, so the gate is already true wherever a goal
		// exists — which is why Resolved needs no conjunct for either.
		Expect(provenance.TaskName).NotTo(BeEmpty())
		Expect(provenance.Resolved()).To(BeTrue())
	})

	It("resolves a goal no topic lists, and no topic", func() {
		// The dominant live case: 1,148 of 1,619 goal-carrying tasks resolve a
		// goal span with no topic span.
		vault := GinkgoT().TempDir()
		writeVaultTask(
			vault,
			"Lonely Goal Task.md",
			"---\nclaude_session_id: "+ledgerSessionID(
				"lonely",
			)+"\ngoals:\n  - \"[[Lonely Goal]]\"\n---\n",
		)
		writeVaultFile(vault, "24 Goals", "Lonely Goal.md", "---\ntitle: Lonely Goal\n---\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-lonely", "producer-lonely", "key-lonely", ledgerSessionID("lonely")),
		})[pkg.ItemID("item-lonely")]

		Expect(provenance.GoalName).To(Equal("Lonely Goal"))
		Expect(provenance.GoalPath).To(Equal("24 Goals/Lonely Goal.md"))
		Expect(provenance.TopicName).To(BeEmpty())
		Expect(provenance.TopicPath).To(BeEmpty())
	})

	It("resolves no goal and no topic for a task carrying goals: []", func() {
		vault := GinkgoT().TempDir()
		writeVaultTask(vault, "Empty Goals Task.md",
			"---\nclaude_session_id: "+ledgerSessionID("empty")+"\ngoals: []\n---\n")
		writeVaultFile(vault, "24 Goals", "Some Goal.md", "---\ntitle: Some Goal\n---\n")

		provenance := withVault(vault).Resolve(ctx, pkg.Items{
			sessionItem("item-empty", "producer-empty", "key-empty", ledgerSessionID("empty")),
		})[pkg.ItemID("item-empty")]

		// The task itself still resolves — the three spans are not one unit.
		Expect(provenance.TaskName).To(Equal("Empty Goals Task"))
		Expect(provenance.TaskPath).To(Equal("25 Tasks/Empty Goals Task.md"))
		Expect(provenance.GoalName).To(BeEmpty())
		Expect(provenance.GoalPath).To(BeEmpty())
		Expect(provenance.TopicName).To(BeEmpty())
		Expect(provenance.TopicPath).To(BeEmpty())
	})

	It("resolves no goal and no topic when no vault was configured", func() {
		writeEvents(
			"producer-novault",
			eventLine("key-novault", ledgerSessionID("novault"), "burn", "/w/nv", "", ""),
		)
		nilIndex := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			sessionLedger,
			paneLister,
			nil,
			clock,
		)

		provenance := nilIndex.Resolve(ctx, pkg.Items{
			sessionItem("item-novault", "producer-novault", "key-novault", ledgerSessionID("novault")),
		})[pkg.ItemID("item-novault")]

		Expect(provenance.GoalName).To(BeEmpty())
		Expect(provenance.GoalPath).To(BeEmpty())
		Expect(provenance.TopicName).To(BeEmpty())
		Expect(provenance.TopicPath).To(BeEmpty())
		// Everything else resolves exactly as it did before the goal rung existed.
		Expect(provenance.Host).To(Equal("burn"))
	})

	It("renders the session name the registry records with source user", func() {
		writeSessionWithSource("1", ledgerSessionID("name-user"), "Board Polish Session", "user")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-name-user", "producer-name-user", "key-name-user", ledgerSessionID("name-user")),
		})[pkg.ItemID("item-name-user")]

		Expect(provenance.SessionName).To(Equal("Board Polish Session"))
	})

	It("withholds the session name the registry records with source derived", func() {
		writeSessionWithSource("1", ledgerSessionID("name-derived"), "Generated Name", "derived")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-name-derived",
				"producer-name-derived",
				"key-name-derived",
				ledgerSessionID("name-derived"),
			),
		})[pkg.ItemID("item-name-derived")]

		Expect(provenance.SessionName).To(BeEmpty())
	})

	It("withholds the session name the registry records with source peer", func() {
		// `peer` means the name was inherited from the spawning parent, so it
		// belongs to another session and rendering it would attribute this card
		// to a name the operator never chose.
		writeSessionWithSource("1", ledgerSessionID("name-peer"), "Inherited Name", "peer")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-name-peer", "producer-name-peer", "key-name-peer", ledgerSessionID("name-peer")),
		})[pkg.ItemID("item-name-peer")]

		Expect(provenance.SessionName).To(BeEmpty())
	})

	It("withholds the session name of a record carrying no nameSource at all", func() {
		// ⚠️ The absence of the field is not `user`. A record written by
		// writeSession has no `nameSource` key, which is the shape every record
		// predating the field has — reading that absence as permission would
		// render a name whose provenance is simply unknown.
		writeSession("1", ledgerSessionID("name-absent"), "Sourceless Name")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-name-absent",
				"producer-name-absent",
				"key-name-absent",
				ledgerSessionID("name-absent"),
			),
		})[pkg.ItemID("item-name-absent")]

		Expect(provenance.SessionName).To(BeEmpty())
	})

	It("withholds the session name of a session the registry does not hold", func() {
		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-name-unknown",
				"producer-name-unknown",
				"key-name-unknown",
				ledgerSessionID("name-unknown"),
			),
		})[pkg.ItemID("item-name-unknown")]

		Expect(provenance.SessionName).To(BeEmpty())
	})

	It("withholds the session name for an item that names no session", func() {
		// ProducerID is the bare `session:` marker with no id after it — the one
		// shape sessionIDFromItem reduces to "". There is no session to look up,
		// so the registry is not consulted and no name is guessed.
		writeSessionWithSource("1", ledgerSessionID("name-other"), "Some Other Session", "user")

		provenance := resolver.Resolve(ctx, pkg.Items{pkg.Item{
			ItemID:     pkg.ItemID("item-name-nosession"),
			ProducerID: pkg.ProducerID("session:"),
			DedupKey:   pkg.DedupKey("key-name-nosession"),
		}})[pkg.ItemID("item-name-nosession")]

		Expect(provenance.SessionName).To(BeEmpty())
	})

	It("withholds every session name when the registry directory does not exist", func() {
		unavailable := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			filepath.Join(sessionsDir, "does-not-exist"),
			sessionLedger,
			paneLister,
			fixtureTaskIndex(GinkgoT().TempDir(), clock),
			clock,
		)

		resolved := unavailable.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-name-nodir",
				"producer-name-nodir",
				"key-name-nodir",
				ledgerSessionID("name-nodir"),
			),
		})

		// An unreadable registry degrades to no name, never to an error: the page
		// still returns 200 with the row it would have rendered anyway.
		Expect(resolved[pkg.ItemID("item-name-nodir")].SessionName).To(BeEmpty())
	})

	It("skips a malformed registry record and still resolves the others", func() {
		Expect(os.WriteFile(
			filepath.Join(sessionsDir, "broken.json"),
			[]byte("this is not json"),
			0o600,
		)).To(BeNil())
		writeSessionWithSource("2", ledgerSessionID("name-intact"), "Intact Name", "user")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-name-intact",
				"producer-name-intact",
				"key-name-intact",
				ledgerSessionID("name-intact"),
			),
		})[pkg.ItemID("item-name-intact")]

		Expect(provenance.SessionName).To(Equal("Intact Name"))
	})

	It("lets the lexically-last record win when two share a session id", func() {
		// os.ReadDir returns entries sorted by filename and the map write is
		// unconditional, so `b.json` is read after `a.json` and its name is the
		// one left in the map.
		writeSessionWithSource("a", ledgerSessionID("name-dup"), "First Name", "user")
		writeSessionWithSource("b", ledgerSessionID("name-dup"), "Second Name", "user")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-name-dup", "producer-name-dup", "key-name-dup", ledgerSessionID("name-dup")),
		})[pkg.ItemID("item-name-dup")]

		Expect(provenance.SessionName).To(Equal("Second Name"))
	})

	It("offers a jump by session id only when a tab outside WezTerm can exist", func() {
		// No pane is listed for any of the three. A headless worker has no tab, and
		// an unregistered session is not running.
		paneLister.ListReturns(map[int]pkg.Pane{}, nil)
		writeSessionWithSource("jump-tab", ledgerSessionID("jump-tab"), "Tab", "user")
		writeSessionWithSource("jump-headless", ledgerSessionID("jump-headless"), "Worker", "user")
		writeSpawn(ledgerSessionID("jump-headless"), "headless")

		jumpTarget := func(name string) string {
			itemID := "item-" + name
			return resolver.Resolve(ctx, pkg.Items{
				sessionItem(itemID, "producer-"+name, "key-"+name, ledgerSessionID(name)),
			})[pkg.ItemID(itemID)].JumpSessionID
		}

		Expect(jumpTarget("jump-tab")).To(Equal(ledgerSessionID("jump-tab")))
		Expect(jumpTarget("jump-headless")).To(BeEmpty())
		Expect(jumpTarget("jump-gone")).To(BeEmpty())
	})

	It("resolves headless for a session the spawn ledger records as headless", func() {
		// The spawn ledger is the only source that separates a headless worker
		// from a tab worker: nothing on the item does. A headless worker inherits
		// its spawner's WEZTERM_PANE, so its item carries the spawner's pane id.
		writeEvents(
			"producer-headless",
			eventLine("key-headless", ledgerSessionID("headless"), "burn", "/w/h", "", ""),
		)
		writeSpawn(ledgerSessionID("headless"), "headless")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-headless", "producer-headless", "key-headless", ledgerSessionID("headless")),
		})[pkg.ItemID("item-headless")]

		// Positive control: the item resolved its event-log provenance at all.
		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeTrue())
	})

	It("resolves not headless for a session the spawn ledger records as interactive", func() {
		writeEvents(
			"producer-interactive",
			eventLine("key-interactive", ledgerSessionID("interactive"), "burn", "/w/i", "", ""),
		)
		writeSpawn(ledgerSessionID("interactive"), "interactive")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem(
				"item-interactive",
				"producer-interactive",
				"key-interactive",
				ledgerSessionID("interactive"),
			),
		})[pkg.ItemID("item-interactive")]

		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeFalse())
	})

	It("resolves not headless when the spawn ledger holds no record for the session", func() {
		writeEvents(
			"producer-norecord",
			eventLine("key-norecord", ledgerSessionID("norecord"), "burn", "/w/nr", "", ""),
		)
		// A record for a *different* session: the map resolves, this item's
		// session is absent from it, and absence is not headless.
		writeSpawn(ledgerSessionID("some-other-session"), "headless")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-norecord", "producer-norecord", "key-norecord", ledgerSessionID("norecord")),
		})[pkg.ItemID("item-norecord")]

		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeFalse())
	})

	It("resolves not headless when the ledger store is nil", func() {
		// The store-shaped replacement for the retired "directory does not
		// exist" case: a host with no ledger store wired in. The resolver must
		// fail closed — a nil store resolves no mode at all, so no row renders
		// a control.
		writeEvents(
			"producer-nospawn",
			eventLine("key-nospawn", ledgerSessionID("nospawn"), "burn", "/w/ns", "", ""),
		)
		unavailable := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			nil,
			paneLister,
			fixtureTaskIndex(GinkgoT().TempDir(), clock),
			clock,
		)

		provenance := unavailable.Resolve(ctx, pkg.Items{
			sessionItem("item-nospawn", "producer-nospawn", "key-nospawn", ledgerSessionID("nospawn")),
		})[pkg.ItemID("item-nospawn")]

		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeFalse())
	})

	It("resolves not headless when the ledger store cannot be read", func() {
		// The store-shaped replacement for the retired "record does not parse"
		// case. ⚠️ A mocked SessionLedgerStore is legitimate for THIS case alone:
		// it simulates a store FAILURE, not a store's CONTENTS, and a failure is
		// the one thing a real store cannot be asked to produce on demand. Every
		// other fixture in this file posts through the real store, because a
		// fixture built from a mock's contents would agree with itself.
		//
		// ⚠️ The per-record resilience the file-shaped case asserted ("one bad
		// record must not blank the whole map") has no store-shaped equivalent:
		// List is atomic, so a read failure blanks the whole map rather than one
		// row. The fail-closed invariant is what is asserted here.
		writeEvents(
			"producer-broken",
			eventLine("key-broken", ledgerSessionID("broken"), "burn", "/w/b", "", ""),
		)
		failing := &mocks.SessionLedgerStore{}
		failing.ListReturns(nil, errors.New(ctx, "ledger unreadable"))
		unavailable := pkg.NewProvenanceResolver(
			pkg.NewEventLogReader(stateDir),
			sessionsDir,
			failing,
			paneLister,
			fixtureTaskIndex(GinkgoT().TempDir(), clock),
			clock,
		)

		provenance := unavailable.Resolve(ctx, pkg.Items{
			sessionItem("item-broken", "producer-broken", "key-broken", ledgerSessionID("broken")),
		})[pkg.ItemID("item-broken")]

		// Positive control: the item still resolved its event, so the absence
		// below is a withheld control rather than a dropped row.
		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeFalse())
	})

	It("resolves not headless when a record's mode is outside the known set", func() {
		writeEvents(
			"producer-daemon",
			eventLine("key-daemon", ledgerSessionID("daemon"), "burn", "/w/d", "", ""),
		)
		writeSpawn(ledgerSessionID("daemon"), "daemon")

		provenance := resolver.Resolve(ctx, pkg.Items{
			sessionItem("item-daemon", "producer-daemon", "key-daemon", ledgerSessionID("daemon")),
		})[pkg.ItemID("item-daemon")]

		Expect(provenance.Host).To(Equal("burn"))
		Expect(provenance.Headless).To(BeFalse())
	})

	It("keeps the headless fact out of Resolved", func() {
		// The gate the page's provenance line hangs on. A boolean draws nothing,
		// so a headless-only card must draw no line rather than an empty one.
		Expect((pkg.Provenance{Headless: true}).Resolved()).To(BeFalse())
	})

	It("reports unresolved when ProductionTouching is the only set field", func() {
		// ⚠️ The same rule as the headless case above, and the evidence that the
		// production-touching boolean stayed out of Resolved(). It is a control
		// gate, not a line fact: it draws nothing, so it must not put a
		// non-drawing value in the line's gate.
		Expect((pkg.Provenance{ProductionTouching: true}).Resolved()).To(BeFalse())
	})
})

// Resolved is the gate the page's provenance line hangs on: the template renders
// that line only when it is true, so a fact that does not set it is a fact the
// page can never show however correctly it was resolved and drawn.
var _ = Describe("Provenance.Resolved", func() {
	It("is true for a provenance carrying only a task name", func() {
		// The shape an item resolves to when its producer wrote no event log but
		// its session's task file was found: no host, cwd, tool or pane, and a
		// task. Without the task in the gate this row renders no provenance line
		// at all, so the name is resolved correctly, drawn correctly, and never
		// appears.
		Expect((pkg.Provenance{TaskName: "Fix the board"}).Resolved()).To(BeTrue())
	})

	It("is true for a provenance carrying only a session name", func() {
		// The second member of the set that comes from outside the event log,
		// and the same trap as the task name: a session resolving a `user` name
		// and nothing else about its origin is what 186 of the live board's
		// 1,095 rows looked like on 2026-09-30 — and without this conjunct the
		// name is resolved correctly, drawn correctly, and never appears because
		// the line that would carry it is suppressed.
		Expect((pkg.Provenance{SessionName: "Board Polish Session"}).Resolved()).To(BeTrue())
	})

	It("is false for the zero value", func() {
		// The degradation the page must keep: an item with no provenance source
		// renders exactly what it rendered before the line existed.
		Expect((pkg.Provenance{}).Resolved()).To(BeFalse())
	})
})

// ledgerSessionID maps a readable fixture label to the well-formed lowercase
// UUID the ledger store's Validate requires.
//
// ⚠️ It exists because the fixture's session ids must be the store's own shape:
// SessionLedgerEntry.Validate refuses anything that is not a dashed lowercase
// UUID, and the store's key IS that id. The mapping is deterministic, so a
// label used in a ledger row, an item's liveness ref, an event-log line and a
// session-registry record all name the SAME session.
func ledgerSessionID(label string) string {
	sum := sha256.Sum256([]byte(label))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
