// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writeSessionRegistry writes one session registry entry under a temporary
// HOME and points HOME at it, so the real writer's SessionTTYLookup reads it.
func writeSessionRegistry(sessionID string, pid int) {
	home := GinkgoT().TempDir()
	GinkgoT().Setenv("HOME", home)
	dir := filepath.Join(home, ".claude", "sessions")
	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	body := `{"sessionId":"` + sessionID + `","pid":` +
		strconv.Itoa(pid) + `,"entrypoint":"cli","cwd":"/tmp"}`
	Expect(os.WriteFile(
		filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(body), 0o600,
	)).To(Succeed())
}

var _ = Describe("SessionTTYLookup", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("reports a failed lookup when ps errors on a live process", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				return "", errors.New("ps failed")
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYLookupFailed))
		Expect(tty).To(BeEmpty())
	})

	It("reports a failed lookup when a slow ps times out", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		var psErr error
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(ctx context.Context, _ int) (string, error) {
				<-ctx.Done()
				psErr = ctx.Err()
				return "", psErr
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYLookupFailed))
		Expect(tty).To(BeEmpty())
		Expect(psErr).To(MatchError(context.DeadlineExceeded))
	})

	It("reports a found tty when ps answers", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				return "ttys088", nil
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(tty).To(Equal("/dev/ttys088"))
	})

	It("reports no terminal when a live process has no tty", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				return "??", nil
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYNoTerminal))
		Expect(tty).To(BeEmpty())
	})

	It("reports no terminal for a dead pid without running ps", func() {
		writeSessionRegistry(sessionID, 999999)
		called := false
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				called = true
				return "ttys088", nil
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYNoTerminal))
		Expect(tty).To(BeEmpty())
		Expect(called).To(BeFalse())
	})

	It("reports no terminal when the registry has no record", func() {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		Expect(os.MkdirAll(filepath.Join(home, ".claude", "sessions"), 0o755)).To(Succeed())
		writer := &wrapperPaneTextWriter{psTimeout: 50 * time.Millisecond}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYNoTerminal))
		Expect(tty).To(BeEmpty())
	})

	It("reports a failed lookup for a half-written registry entry", func() {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "sessions")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, "4242.json"),
			[]byte(`{"sessionId":"`+sessionID+`","pid":`),
			0o600,
		)).To(Succeed())
		writer := &wrapperPaneTextWriter{psTimeout: 50 * time.Millisecond}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYLookupFailed))
		Expect(tty).To(BeEmpty())
	})

	It("finds the session record despite an unrelated corrupt entry", func() {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "sessions")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, "0000.json"),
			[]byte(`{"sessionId":"corrupt"`),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(dir, strconv.Itoa(os.Getpid())+".json"),
			[]byte(`{"sessionId":"`+sessionID+`","pid":`+
				strconv.Itoa(os.Getpid())+`,"entrypoint":"cli","cwd":"/tmp"}`),
			0o600,
		)).To(Succeed())
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				return "ttys088", nil
			},
		}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(tty).To(Equal("/dev/ttys088"))
	})

	It("reports a failed lookup for an unreadable registry entry", func() {
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("HOME", home)
		dir := filepath.Join(home, ".claude", "sessions")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		entry := filepath.Join(dir, "4242.json")
		Expect(os.WriteFile(entry, []byte(`{"sessionId":"`+sessionID+`"}`), 0o600)).To(Succeed())
		Expect(os.Chmod(entry, 0o000)).To(Succeed())
		writer := &wrapperPaneTextWriter{psTimeout: 50 * time.Millisecond}
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYLookupFailed))
		Expect(tty).To(BeEmpty())
	})
})

var _ = Describe("terminal lookup retry in the pane carrier", func() {
	const (
		sessionID = "11111111-2222-3333-4444-555555555555"
		tty       = "/dev/ttys004"
		storeID   = "abcdef0123456789"
	)

	var (
		ctx        context.Context
		writer     *fakePaneWriter
		transcript *fakeTranscriptReader
		carrier    *paneCarrier
		delivery   *PaneDelivery
	)

	BeforeEach(func() {
		ctx = context.Background()
		writer = &fakePaneWriter{
			sessionTTY: map[string]string{sessionID: tty},
			entries: map[string]SessionEntry{
				sessionID: {SessionID: sessionID, PID: 4242, Entrypoint: "cli", CWD: "/tmp/ws"},
			},
			panes: map[int]Pane{
				7: {PaneID: 7, TTYName: tty},
			},
			composer:     map[int]ComposerState{7: ComposerEmpty},
			composerLine: map[int]string{},
		}
		transcript = &fakeTranscriptReader{
			offsets:   map[string]int64{sessionID: 100},
			holds:     map[string]bool{sessionID: true},
			holdsAny:  map[string]bool{},
			turnEnded: map[string]bool{},
		}
		carrier = &paneCarrier{
			writer:             writer,
			transcripts:        transcript,
			submitPollInterval: 0,
			submitWaitPolls:    3,
			submitAttempts:     2,
			ttyLookupSyncWait:  100 * time.Millisecond,
			ttyLookupBound:     time.Second,
		}
		delivery = &PaneDelivery{SessionID: sessionID, Pane: 7, StoreItemID: storeID}
	})

	It("returns a retryable verdict for a failed lookup, never no-terminal", func() {
		writer.sessionTTYLookupFn = func(_ string, _ int) (string, SessionTTYState) {
			return "", SessionTTYLookupFailed
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Expect(reason).To(ContainSubstring("terminal lookup failed"))
		Expect(reason).NotTo(ContainSubstring("has no live process with a tty"))
	})

	It("retries and delivers once the lookup succeeds", func() {
		release := make(chan struct{})
		writer.sessionTTYLookupFn = func(_ string, call int) (string, SessionTTYState) {
			if call == 1 {
				return "", SessionTTYLookupFailed
			}
			<-release
			return tty, SessionTTYFound
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry), "reason: "+reason)
		close(release)
		Eventually(func() DeliveryVerdict {
			v, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
			return v
		}, 2*time.Second, 10*time.Millisecond).Should(Equal(DeliveryOK))
		Expect(writer.ttyLookupCalls(sessionID)).To(BeNumerically(">=", 2))
		Expect(writer.sent).NotTo(BeEmpty())
	})

	It("bounds the retry to three attempts and stays retryable", func() {
		writer.sessionTTYLookupFn = func(_ string, _ int) (string, SessionTTYState) {
			return "", SessionTTYLookupFailed
		}
		verdict, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRetry))
		Eventually(func() int {
			return writer.ttyLookupCalls(sessionID)
		}, 2*time.Second, 10*time.Millisecond).Should(Equal(ttyLookupAttempts))
		Consistently(func() int {
			return writer.ttyLookupCalls(sessionID)
		}, 200*time.Millisecond, 10*time.Millisecond).Should(Equal(ttyLookupAttempts))
	})

	It("still refuses a genuinely tty-less session as no-terminal", func() {
		writer.sessionTTYLookupFn = func(_ string, _ int) (string, SessionTTYState) {
			return "", SessionTTYNoTerminal
		}
		verdict, reason := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdict).To(Equal(DeliveryRefuse))
		Expect(reason).To(ContainSubstring("has no live process with a tty"))
	})

	It("does not hold up another card while a lookup is retrying", func() {
		const otherSession = "22222222-3333-4444-5555-666666666666"
		const otherTTY = "/dev/ttys005"
		writer.sessionTTY[otherSession] = otherTTY
		writer.entries[otherSession] = SessionEntry{
			SessionID: otherSession, PID: 4243, Entrypoint: "cli", CWD: "/tmp/ws",
		}
		writer.panes[8] = Pane{PaneID: 8, TTYName: otherTTY}
		writer.composer[8] = ComposerEmpty
		transcript.holds[otherSession] = true
		transcript.offsets[otherSession] = 100
		writer.sessionTTYLookupFn = func(session string, _ int) (string, SessionTTYState) {
			if session == sessionID {
				select {
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
				}
				return "", SessionTTYLookupFailed
			}
			return otherTTY, SessionTTYFound
		}
		carrier.ttyLookupSyncWait = 50 * time.Millisecond

		start := time.Now()
		verdictA, _ := carrier.TypeIntoPane(ctx, delivery, "allow", false)
		Expect(verdictA).To(Equal(DeliveryRetry))
		other := &PaneDelivery{SessionID: otherSession, Pane: 8, StoreItemID: "1111111111111111"}
		verdictB, reasonB := carrier.TypeIntoPane(ctx, other, "allow", false)
		Expect(verdictB).To(Equal(DeliveryOK), "reason: "+reasonB)
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
	})
})

var _ = Describe("session registry cache", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("re-reads no registry file on an unchanged lookup and re-reads a changed one", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		dir := filepath.Join(os.Getenv("HOME"), ".claude", "sessions")
		reads := 0
		originalRead := sessionRegistryReadFile
		sessionRegistryReadFile = func(name string) ([]byte, error) {
			reads++
			return originalRead(name)
		}
		DeferCleanup(func() { sessionRegistryReadFile = originalRead })

		psCalls := 0
		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				psCalls++
				return "ttys077", nil
			},
		}

		entry, ok := writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue())
		Expect(entry.PID).To(Equal(os.Getpid()))
		Expect(reads).To(Equal(1), "the first lookup reads the registry file")

		// An unchanged tick performs zero re-reads of the registry file.
		_, ok = writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue())
		Expect(reads).To(Equal(1), "an unchanged registry file was re-read")

		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(tty).To(Equal("/dev/ttys077"))
		Expect(reads).To(Equal(1), "the tty lookup re-read the unchanged registry")
		Expect(psCalls).To(Equal(1))

		// The tty answer is cached per (session, pid): a second lookup runs no ps.
		tty, state = writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(tty).To(Equal("/dev/ttys077"))
		Expect(psCalls).To(Equal(1), "an unchanged session re-ran ps")

		// A changed input (the registry file rewritten with a new pid) is
		// reflected on the next lookup exactly as before: re-read and re-resolved.
		body := `{"sessionId":"` + sessionID + `","pid":` +
			strconv.Itoa(os.Getppid()) + `,"entrypoint":"cli","cwd":"/tmp/ws-longer"}`
		Expect(os.WriteFile(
			filepath.Join(dir, strconv.Itoa(os.Getpid())+".json"), []byte(body), 0o600,
		)).To(Succeed())

		entry, ok = writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue())
		Expect(entry.PID).To(Equal(os.Getppid()))
		Expect(reads).To(Equal(2), "a changed registry file was not re-read")

		_, state = writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(psCalls).To(Equal(2), "a new pid must run ps again")
	})
})

var _ = Describe("session registry cache error handling", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("retries a transient registry read failure on the next lookup", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		reads := 0
		originalRead := sessionRegistryReadFile
		sessionRegistryReadFile = func(name string) ([]byte, error) {
			reads++
			if reads == 1 {
				return nil, errors.New("transient read failure")
			}
			return originalRead(name)
		}
		DeferCleanup(func() { sessionRegistryReadFile = originalRead })

		writer := &wrapperPaneTextWriter{
			psTimeout: 50 * time.Millisecond,
			psFunc: func(_ context.Context, _ int) (string, error) {
				return "ttys077", nil
			},
		}

		_, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYLookupFailed))

		// The failure must not be cached against the unchanged stamp: the next
		// lookup retries the read and finds the record.
		tty, state := writer.SessionTTYLookup(context.Background(), sessionID)
		Expect(state).To(Equal(SessionTTYFound))
		Expect(tty).To(Equal("/dev/ttys077"))
		Expect(reads).To(Equal(2))
	})
})
