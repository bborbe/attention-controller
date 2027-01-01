// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
)

// recordingCrossingSink records the crossings it was asked to raise and the
// sessions it was asked to re-arm.
type recordingCrossingSink struct {
	raised  []string
	rearmed []string
}

func (s *recordingCrossingSink) Raise(
	_ context.Context,
	record pkg.ContextCrossingRecord,
) error {
	s.raised = append(s.raised, record.SessionID)
	return nil
}

func (s *recordingCrossingSink) Rearm(_ context.Context, sessionID string) error {
	s.rearmed = append(s.rearmed, sessionID)
	return nil
}

var _ = Describe("ContextCrossingJob", func() {
	var ctx context.Context
	var dir string
	var bookPath string
	var sink *recordingCrossingSink

	writeState := func(name string, sessionID string, tokens int) {
		body := fmt.Sprintf(
			`{"session_id":%q,"session_name":"n","total_input_tokens":%d}`,
			sessionID,
			tokens,
		)
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)).To(Succeed())
		stampModTime(filepath.Join(dir, name))
	}

	job := func(live bool, threshold int) pkg.ContextCrossingJob {
		return pkg.NewContextCrossingJob(
			dir,
			sink,
			&fixedLiveness{live: live},
			threshold,
			stdtime.Hour,
			bookPath,
		)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		dir, err = os.MkdirTemp("", "crossing-")
		Expect(err).NotTo(HaveOccurred())
		// The book lives in its own directory: a *.json file beside the readings
		// would be listed as one of them and decoded on every scan.
		bookPath = filepath.Join(dir, "state", "crossing-book.json")
		sink = &recordingCrossingSink{}
	})

	AfterEach(func() {
		_ = os.RemoveAll(dir)
	})

	It("raises a card for a live session over the threshold", func() {
		writeState("a.json", "sid-1", 600000)

		Expect(job(true, 500000).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(Equal([]string{"sid-1"}))
	})

	It("raises nothing below the threshold", func() {
		writeState("a.json", "sid-1", 100000)

		Expect(job(true, 500000).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(BeEmpty())
	})

	It("raises nothing for a session that is not live", func() {
		writeState("a.json", "sid-1", 600000)

		Expect(job(false, 500000).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(BeEmpty())
	})

	It("treats a zero as no measurement, not as a context of no tokens", func() {
		writeState("a.json", "sid-1", 0)

		Expect(job(true, 0).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(BeEmpty())
	})

	It("ignores a file carrying no session id", func() {
		Expect(os.WriteFile(
			filepath.Join(dir, "a.json"),
			[]byte(`{"total_input_tokens":600000}`),
			0o600,
		)).To(Succeed())

		Expect(job(true, 500000).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(BeEmpty())
	})

	It("raises once for a session that stays over the threshold across ticks", func() {
		writeState("a.json", "sid-1", 600000)
		one := job(true, 500000)

		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(one.ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(Equal([]string{"sid-1"}))
	})

	It("re-arms after a real sub-threshold reading", func() {
		one := job(true, 500000)

		writeState("a.json", "sid-1", 600000)
		Expect(one.ScanOnce(ctx)).To(Succeed())
		writeState("a.json", "sid-1", 100000)
		Expect(one.ScanOnce(ctx)).To(Succeed())
		writeState("a.json", "sid-1", 600000)
		Expect(one.ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(Equal([]string{"sid-1", "sid-1"}))
		Expect(sink.rearmed).To(Equal([]string{"sid-1"}))
	})

	It("does not re-arm on a zero reading", func() {
		one := job(true, 500000)

		writeState("a.json", "sid-1", 600000)
		Expect(one.ScanOnce(ctx)).To(Succeed())
		writeState("a.json", "sid-1", 0)
		Expect(one.ScanOnce(ctx)).To(Succeed())
		writeState("a.json", "sid-1", 600000)
		Expect(one.ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(Equal([]string{"sid-1"}))
	})

	It("does not re-raise after a restart over the same book", func() {
		writeState("a.json", "sid-1", 600000)

		Expect(job(true, 500000).ScanOnce(ctx)).To(Succeed())
		Expect(job(true, 500000).ScanOnce(ctx)).To(Succeed())

		Expect(sink.raised).To(Equal([]string{"sid-1"}))
	})

	It("does not re-raise when liveness drops and returns at an unchanged reading", func() {
		writeState("a.json", "sid-1", 600000)
		liveness := &switchableLiveness{live: true}
		one := pkg.NewContextCrossingJob(
			dir,
			sink,
			liveness,
			500000,
			stdtime.Hour,
			bookPath,
		)

		Expect(one.ScanOnce(ctx)).To(Succeed())
		liveness.live = false
		Expect(one.ScanOnce(ctx)).To(Succeed())
		liveness.live = true
		Expect(one.ScanOnce(ctx)).To(Succeed())

		// ⚠️ A liveness blip is not a crossing boundary: the entry survives it,
		// so the unchanged reading raises nothing. Clearing here was the defect
		// measured 2026-11-20 (six cards for one session at a constant count).
		Expect(sink.raised).To(Equal([]string{"sid-1"}))
	})

	It("serves an unchanged state file from the cache without re-reading it", func() {
		writeState("b.json", "sid-b", 400000)
		path := filepath.Join(dir, "b.json")
		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		one := job(true, 500000)

		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(sink.raised).To(BeEmpty())

		// Same length, different bytes, same stamp: only a cache hit returns the
		// original below-threshold reading.
		Expect(os.WriteFile(path, []byte(
			`{"session_id":"sid-b","session_name":"n","total_input_tokens":600000}`,
		), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime(), info.ModTime())).To(Succeed())
		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(sink.raised).To(BeEmpty(), "an unchanged stamp must not trigger a re-read")

		Expect(
			os.Chtimes(
				path,
				info.ModTime().Add(stdtime.Second),
				info.ModTime().Add(stdtime.Second),
			),
		).
			To(Succeed())
		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(sink.raised).To(Equal([]string{"sid-b"}),
			"a moved stamp must re-read the file")
	})

	It("re-reads a state file whose size changed at the same mtime", func() {
		writeState("c.json", "sid-c", 400000)
		path := filepath.Join(dir, "c.json")
		info, err := os.Stat(path)
		Expect(err).To(BeNil())
		one := job(true, 500000)

		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(sink.raised).To(BeEmpty())

		Expect(os.WriteFile(path, []byte(
			`{"session_id":"sid-c","session_name":"n","total_input_tokens":6000000}`,
		), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, info.ModTime(), info.ModTime())).To(Succeed())
		Expect(one.ScanOnce(ctx)).To(Succeed())
		Expect(sink.raised).To(Equal([]string{"sid-c"}),
			"a size change must re-read even when the mtime is unchanged")
	})
})

// switchableLiveness flips between live and not, so a spec can drive a
// session's death and resume within one job.
type switchableLiveness struct {
	live bool
}

func (l *switchableLiveness) IsLive(_ context.Context, _ string) bool {
	return l.live
}

func (l *switchableLiveness) Liveness(ctx context.Context, sessionID string) pkg.SessionLiveness {
	if l.IsLive(ctx, sessionID) {
		return pkg.LiveSessionLiveness
	}
	return pkg.ExitedSessionLiveness
}

var _ = Describe("AutoCompactSink", func() {
	var ctx context.Context
	var book pkg.AutoCompactBook

	BeforeEach(func() {
		ctx = context.Background()
		book = pkg.NewAutoCompactBook("")
	})

	It("enqueues the crossing session for automatic compaction and posts no card", func() {
		sink := pkg.NewAutoCompactSink(book)

		Expect(sink.Raise(ctx, pkg.ContextCrossingRecord{
			SessionID: "sid-1",
			Name:      "worker",
			Tokens:    600000,
		})).To(Succeed())

		pending, err := book.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(Equal([]string{"sid-1"}))
	})

	It("clears the pending entry on re-arm", func() {
		sink := pkg.NewAutoCompactSink(book)
		Expect(sink.Raise(ctx, pkg.ContextCrossingRecord{SessionID: "sid-1"})).To(Succeed())

		Expect(sink.Rearm(ctx, "sid-1")).To(Succeed())

		pending, err := book.Pending(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())
	})
})
