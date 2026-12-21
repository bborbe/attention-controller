// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type ingestWatcherSink struct {
	mu       sync.Mutex
	opened   []string
	attempts int
	err      error
}

func (s *ingestWatcherSink) Open(_ context.Context, record EventIngestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.err != nil {
		return s.err
	}
	s.opened = append(s.opened, record.ItemID)
	return nil
}

func (s *ingestWatcherSink) Close(_ context.Context, record EventIngestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return nil
}

func (s *ingestWatcherSink) openedItems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opened...)
}

func (s *ingestWatcherSink) openAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func (s *ingestWatcherSink) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

type fakeEventIngestWatcher struct {
	events chan string
	errs   chan error
	once   sync.Once
}

func newFakeEventIngestWatcher() *fakeEventIngestWatcher {
	return &fakeEventIngestWatcher{
		events: make(chan string, 64),
		errs:   make(chan error, 8),
	}
}

func (w *fakeEventIngestWatcher) Events() <-chan string { return w.events }

func (w *fakeEventIngestWatcher) Errors() <-chan error { return w.errs }

func (w *fakeEventIngestWatcher) Close() error {
	w.once.Do(func() {
		close(w.events)
		close(w.errs)
	})
	return nil
}

var _ = Describe("Event ingest watcher", func() {
	var ctx context.Context
	var cancel context.CancelFunc
	var stateDir string
	var sink *ingestWatcherSink
	var done chan error
	var started bool

	writeLog := func(name string, id string) {
		line := fmt.Sprintf(
			`{"item_id":%q,"session_id":"s1","type":"open","kind":"permission","ts":100}`+"\n",
			id,
		)
		Expect(
			os.WriteFile(filepath.Join(stateDir, name), []byte(line), 0o600),
		).To(Succeed())
	}

	startRun := func(interval time.Duration) {
		started = true
		job := NewEventIngestJob(stateDir, sink, nil, interval)
		go func() { done <- job.Run(ctx) }()
	}

	// useWatcherSeam overrides the build-tagged watcher usability so the watcher
	// paths are exercised on every platform, including darwin && !cgo where the
	// production build disables the watcher.
	useWatcherSeam := func(watcher taskDirWatcher, err error) {
		eventIngestWatcherAllowed = true
		newEventIngestFSWatcher = func(string) (taskDirWatcher, error) {
			return watcher, err
		}
		DeferCleanup(func() {
			eventIngestWatcherAllowed = eventIngestWatcherUsable
			newEventIngestFSWatcher = newTaskDirWatcher
		})
	}

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		stateDir = GinkgoT().TempDir()
		sink = &ingestWatcherSink{}
		done = make(chan error, 1)
		started = false
		// Shorten the hot-scan cadence so "tails the hot set on the next tick"
		// specs observe it inside their 1 s Eventually.
		eventIngestHotScanInterval = 30 * time.Millisecond
		DeferCleanup(func() { eventIngestHotScanInterval = 10 * time.Second })
	})

	AfterEach(func() {
		cancel()
		if started {
			Eventually(done, 2*time.Second).Should(Receive())
		}
	})

	It("tails hot logs every tick and ingests watcher-reported new logs", func() {
		watcher := newFakeEventIngestWatcher()
		useWatcherSeam(watcher, nil)

		writeLog("s1.events.jsonl", "a")
		startRun(20 * time.Millisecond)
		Eventually(sink.openedItems, time.Second).Should(ContainElement("a"))

		// A new file not yet in the hot set is not tailed until a watcher event
		// or the backstop full pass.
		writeLog("s2.events.jsonl", "b")
		Consistently(sink.openedItems, 150*time.Millisecond).ShouldNot(ContainElement("b"))

		watcher.events <- filepath.Join(stateDir, "s2.events.jsonl")
		Eventually(sink.openedItems, time.Second).Should(ContainElement("b"))

		// A hot log that grew is tailed on the next tick without a watcher event.
		appendLine := `{"item_id":"c","session_id":"s1","type":"open","kind":"permission","ts":101}` + "\n"
		fh, err := os.OpenFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			os.O_APPEND|os.O_WRONLY,
			0o600,
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = fh.WriteString(appendLine)
		Expect(err).NotTo(HaveOccurred())
		Expect(fh.Close()).To(Succeed())
		Eventually(sink.openedItems, time.Second).Should(ContainElement("c"))
	})

	It("tails the hot set every tick when the watcher cannot start", func() {
		useWatcherSeam(nil, stderrors.New("watch unavailable"))

		writeLog("s1.events.jsonl", "a")
		startRun(20 * time.Millisecond)
		Eventually(sink.openedItems, time.Second).Should(ContainElement("a"))

		appendLine := `{"item_id":"c","session_id":"s1","type":"open","kind":"permission","ts":101}` + "\n"
		fh, err := os.OpenFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			os.O_APPEND|os.O_WRONLY,
			0o600,
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = fh.WriteString(appendLine)
		Expect(err).NotTo(HaveOccurred())
		Expect(fh.Close()).To(Succeed())
		Eventually(sink.openedItems, time.Second).Should(ContainElement("c"))
	})

	It("skips the watcher when it is not usable and still ticks the hot set", func() {
		eventIngestWatcherAllowed = false
		DeferCleanup(func() { eventIngestWatcherAllowed = eventIngestWatcherUsable })
		var calls atomic.Int32
		newEventIngestFSWatcher = func(string) (taskDirWatcher, error) {
			calls.Add(1)
			return newFakeEventIngestWatcher(), nil
		}
		DeferCleanup(func() { newEventIngestFSWatcher = newTaskDirWatcher })

		job := &eventIngestJob{stateDir: stateDir, sink: sink, interval: time.Hour}
		Expect(job.openWatcher()).To(BeNil())
		Expect(calls.Load()).To(Equal(int32(0)))

		writeLog("s1.events.jsonl", "a")
		startRun(20 * time.Millisecond)
		Eventually(sink.openedItems, time.Second).Should(ContainElement("a"))

		appendLine := `{"item_id":"c","session_id":"s1","type":"open","kind":"permission","ts":101}` + "\n"
		fh, err := os.OpenFile(
			filepath.Join(stateDir, "s1.events.jsonl"),
			os.O_APPEND|os.O_WRONLY,
			0o600,
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = fh.WriteString(appendLine)
		Expect(err).NotTo(HaveOccurred())
		Expect(fh.Close()).To(Succeed())
		Eventually(sink.openedItems, time.Second).Should(ContainElement("c"))

		Expect(calls.Load()).To(Equal(int32(0)))
	})

	It("runs a full pass when the watcher reports an error", func() {
		watcher := newFakeEventIngestWatcher()
		useWatcherSeam(watcher, nil)

		writeLog("s1.events.jsonl", "a")
		startRun(20 * time.Millisecond)
		Eventually(sink.openedItems, time.Second).Should(ContainElement("a"))

		writeLog("s2.events.jsonl", "b")
		Consistently(sink.openedItems, 150*time.Millisecond).ShouldNot(ContainElement("b"))

		watcher.errs <- stderrors.New("dropped events")
		Eventually(sink.openedItems, time.Second).Should(ContainElement("b"))
	})

	It("retries a file whose previous pass failed without another event", func() {
		watcher := newFakeEventIngestWatcher()
		useWatcherSeam(watcher, nil)

		sink.setErr(stderrors.New("store down"))
		startRun(20 * time.Millisecond)
		writeLog("s1.events.jsonl", "a")
		watcher.events <- filepath.Join(stateDir, "s1.events.jsonl")
		Eventually(sink.openAttempts, time.Second).Should(BeNumerically(">=", 1))

		sink.setErr(nil)
		Eventually(sink.openedItems, time.Second).Should(ContainElement("a"))
	})

	It("keeps going when a watched file no longer exists", func() {
		watcher := newFakeEventIngestWatcher()
		useWatcherSeam(watcher, nil)

		startRun(20 * time.Millisecond)
		watcher.events <- filepath.Join(stateDir, "ghost.events.jsonl")
		Consistently(sink.openAttempts, 100*time.Millisecond).Should(Equal(0))

		writeLog("s2.events.jsonl", "b")
		watcher.events <- filepath.Join(stateDir, "s2.events.jsonl")
		Eventually(sink.openedItems, time.Second).Should(ContainElement("b"))
	})

	It("runs a full pass when the backstop interval has elapsed", func() {
		writeLog("s1.events.jsonl", "a")
		job := &eventIngestJob{stateDir: stateDir, sink: sink, interval: time.Hour}
		state := newEventIngestRunState()
		state.lastFull = time.Now().Add(-eventIngestFullPassInterval - time.Second)

		Expect(job.tick(ctx, state, false)).To(Succeed())

		Expect(sink.openedItems()).To(ContainElement("a"))
		Expect(state.lastFull).To(BeTemporally("~", time.Now(), time.Second))
	})

	It("does nothing on a tick with no pending names and no retry", func() {
		writeLog("s1.events.jsonl", "a")
		job := &eventIngestJob{stateDir: stateDir, sink: sink, interval: time.Hour}
		state := newEventIngestRunState()
		state.lastFull = time.Now()

		Expect(job.tick(ctx, state, false)).To(Succeed())

		Expect(sink.openedItems()).To(BeEmpty())
	})
})

var _ = Describe("eventLogNameFromPath", func() {
	DescribeTable("maps watcher paths to event-log names",
		func(stateDir, eventPath, want string, wantOK bool) {
			got, ok := eventLogNameFromPath(stateDir, eventPath)
			Expect(ok).To(Equal(wantOK))
			Expect(got).To(Equal(want))
		},
		Entry("absolute path under state dir",
			"/tmp/state", "/tmp/state/a.events.jsonl", "a.events.jsonl", true),
		Entry("relative path under relative state dir",
			"state", "state/a.events.jsonl", "a.events.jsonl", true),
		Entry("non event-log file is ignored",
			"/tmp/state", "/tmp/state/notes.txt", "", false),
		Entry("nested file is ignored",
			"/tmp/state", "/tmp/state/sub/a.events.jsonl", "", false),
	)

	It("maps a real FSEvents path back to the symlinked state dir", func() {
		base, err := filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		realDir := filepath.Join(base, "real")
		Expect(os.Mkdir(realDir, 0o755)).To(Succeed())
		linkDir := filepath.Join(base, "link")
		Expect(os.Symlink(realDir, linkDir)).To(Succeed())

		got, ok := eventLogNameFromPath(linkDir, filepath.Join(realDir, "a.events.jsonl"))
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal("a.events.jsonl"))
	})
})
