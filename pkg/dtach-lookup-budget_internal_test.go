// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("dtach socket lookup budget", func() {
	const sessionID = "11111111-2222-3333-4444-555555555555"

	It("pins the whole-lookup budget at 750 ms (SC1)", func() {
		Expect(dtachLookupTimeout).To(Equal(750 * time.Millisecond))
	})

	It(
		"returns lookup-failed inside the 750 ms budget when the registry read and ps are blocked (SC1)",
		func() {
			writeSessionRegistry(sessionID, os.Getpid())
			release := make(chan struct{})
			originalRead := sessionRegistryReadFile
			sessionRegistryReadFile = func(name string) ([]byte, error) {
				select {
				case <-release:
				case <-time.After(3 * time.Second):
				}
				return originalRead(name)
			}
			DeferCleanup(func() {
				close(release)
				sessionRegistryReadFile = originalRead
			})
			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(ctx context.Context, _ int) (dtachProcRow, error) {
					<-ctx.Done()
					return dtachProcRow{}, ctx.Err()
				},
			}
			start := time.Now()
			socket, state := writer.DtachSocketLookup(context.Background(), sessionID)
			elapsed := time.Since(start)
			Expect(state).To(Equal(DtachSocketLookupFailed))
			Expect(socket).To(BeEmpty())
			Expect(elapsed).To(BeNumerically("<", time.Second),
				"a blocked registry read must return inside the 750 ms budget")
		},
	)

	It(
		"reads only the target session's registry file when N changed files exist (SC2)",
		func() {
			const n = 12
			home := GinkgoT().TempDir()
			GinkgoT().Setenv("HOME", home)
			dir := filepath.Join(home, ".claude", "sessions")
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			targetName := ""
			for i := 0; i < n; i++ {
				pid := 900000 + i
				id := fmt.Sprintf("22222222-3333-4444-5555-%012d", i)
				if i == n-1 {
					id = sessionID
					targetName = strconv.Itoa(pid) + ".json"
				}
				body := `{"sessionId":"` + id + `","pid":` + strconv.Itoa(pid) +
					`,"entrypoint":"cli","cwd":"/tmp"}`
				Expect(os.WriteFile(
					filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(body), 0o600,
				)).To(Succeed())
			}
			// The target session's registry file sorts last among the N files.
			Expect(filepath.Base(targetName)).To(Equal("900011.json"))

			reads := map[string]int{}
			originalRead := sessionRegistryReadFile
			sessionRegistryReadFile = func(name string) ([]byte, error) {
				reads[filepath.Base(name)]++
				return originalRead(name)
			}
			DeferCleanup(func() { sessionRegistryReadFile = originalRead })

			writer := &wrapperPaneTextWriter{
				dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
					return dtachProcRow{PID: pid, PPID: 1, Started: time.Now().UTC()}, nil
				},
			}

			// The first lookup learns which registry file holds the session.
			_, state := writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketNotWrapped))

			// Rewrite every registry file so all N stamps move.
			for i := 0; i < n; i++ {
				name := filepath.Join(dir, strconv.Itoa(900000+i)+".json")
				raw, err := os.ReadFile(name)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(name, append(raw, ' '), 0o600)).To(Succeed())
			}

			reads = map[string]int{}
			_, state = writer.DtachSocketLookup(context.Background(), sessionID)
			Expect(state).To(Equal(DtachSocketNotWrapped))
			Expect(reads[targetName]).To(Equal(1),
				"the target's registry file is re-read once")
			Expect(reads).To(HaveLen(1),
				"no other changed registry file is read for a known session")
		},
	)

	It("drops the index when the target file now names another session", func() {
		writeSessionRegistry(sessionID, os.Getpid())
		writer := &wrapperPaneTextWriter{
			dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
				return dtachProcRow{PID: pid, PPID: 1, Started: time.Now().UTC()}, nil
			},
		}
		entry, ok := writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue())
		Expect(entry.PID).To(Equal(os.Getpid()))

		home := os.Getenv("HOME")
		dir := filepath.Join(home, ".claude", "sessions")
		const otherSession = "22222222-3333-4444-5555-666666666666"
		body := `{"sessionId":"` + otherSession + `","pid":` +
			strconv.Itoa(os.Getpid()) + `,"entrypoint":"cli","cwd":"/tmp/ws-longer"}`
		Expect(os.WriteFile(
			filepath.Join(dir, strconv.Itoa(os.Getpid())+".json"), []byte(body), 0o600,
		)).To(Succeed())

		_, ok = writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeFalse(), "the old session no longer resolves from the reused pid file")
		entry, ok = writer.SessionEntry(context.Background(), otherSession)
		Expect(ok).To(BeTrue())
		Expect(entry.SessionID).To(Equal(otherSession))
	})

	It("finds a resumed session whose indexed pid file was replaced by a new pid file", func() {
		writeSessionRegistry(sessionID, 900100)
		writer := &wrapperPaneTextWriter{
			dtachProcFunc: func(_ context.Context, pid int) (dtachProcRow, error) {
				return dtachProcRow{PID: pid, PPID: 1, Started: time.Now().UTC()}, nil
			},
		}
		entry, ok := writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue())
		Expect(entry.PID).To(Equal(900100))

		// The session resumes on a new pid: the old registry file is gone and a
		// new pid file carries the same sessionID.
		home := os.Getenv("HOME")
		dir := filepath.Join(home, ".claude", "sessions")
		Expect(os.Remove(filepath.Join(dir, "900100.json"))).To(Succeed())
		body := `{"sessionId":"` + sessionID + `","pid":900200,"entrypoint":"cli","cwd":"/tmp"}`
		Expect(os.WriteFile(
			filepath.Join(dir, "900200.json"), []byte(body), 0o600,
		)).To(Succeed())

		entry, ok = writer.SessionEntry(context.Background(), sessionID)
		Expect(ok).To(BeTrue(),
			"a resumed session's new pid file must be found via the directory scan")
		Expect(entry.PID).To(Equal(900200))
	})
})
