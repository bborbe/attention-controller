// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	stdtime "time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

// The SC8 parity contract: the endpoint's section answer must name the same rows
// the raw `who-needs-me.py --section <name>` output names on the same frozen
// fixture datadir. The raw output is a real capture of the script (see
// testdata/who-needs-me-parity/*/raw/COMMAND.md) and the sha256 beside it pins it.
var _ = Describe("WhoNeedsMeReader parity fixtures", func() {
	var ctx context.Context

	// rowRE matches one rendered row line: "  [  40] 8999h09m  name-sess-dddd  ..."
	rowRE := regexp.MustCompile(`^\s+\[\s*([^\]]+?)\]\s+\S+\s+(\S+)`)
	// countRE matches a section's header count, e.g. "Reapable (1)" or
	// "Idle, turn ended: 1" — the idle section prints a count and no rows.
	countRE := regexp.MustCompile(`(?:\((\d+)\)|:\s+(\d+))`)

	// rawRows parses the script's section output into (pane, session-id) pairs.
	rawRows := func(path string) []string {
		content, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		out := []string{}
		for _, line := range strings.Split(string(content), "\n") {
			m := rowRE.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			pane := strings.TrimSpace(m[1])
			sid := strings.TrimPrefix(m[2], "name-")
			out = append(out, pane+"|"+sid)
		}
		sort.Strings(out)
		return out
	}

	// rawCount reads a section's header count — the idle section prints only
	// "Idle, turn ended: N" and no rows.
	rawCount := func(path string) int {
		content, err := os.ReadFile(path)
		Expect(err).To(BeNil())
		m := countRE.FindStringSubmatch(string(content))
		Expect(m).NotTo(BeNil(), "no count in %s", path)
		if m[1] != "" {
			n, err := strconv.Atoi(m[1])
			Expect(err).To(BeNil())
			return n
		}
		n, err := strconv.Atoi(m[2])
		Expect(err).To(BeNil())
		return n
	}

	// mappingOf loads the checked-in JSON mapping beside the raw output. It is the
	// machine-readable form of the raw capture and must agree with it.
	mappingOf := func(fixture string) map[string]struct {
		Rows []struct {
			Pane      string `json:"pane"`
			SessionID string `json:"session_id"`
		} `json:"rows"`
		Count *int `json:"count"`
	} {
		raw, err := os.ReadFile(
			filepath.Join("testdata", "who-needs-me-parity", fixture, "mapping.json"),
		)
		Expect(err).To(BeNil())
		var m map[string]struct {
			Rows []struct {
				Pane      string `json:"pane"`
				SessionID string `json:"session_id"`
			} `json:"rows"`
			Count *int `json:"count"`
		}
		Expect(json.Unmarshal(raw, &m)).To(Succeed())
		return m
	}

	feedRows := func(rows []pkg.WhoNeedsMeSectionRow) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Pane+"|"+r.SessionID)
		}
		sort.Strings(out)
		return out
	}

	run := func(fixture string) pkg.WhoNeedsMeFeed {
		dir := filepath.Join("testdata", "who-needs-me-parity", fixture)
		GinkgoT().Setenv("OBSIDIAN", filepath.Join(dir, "Documents", "Obsidian"))

		store := &mocks.AttentionStore{}
		raw, err := os.ReadFile(filepath.Join(dir, "store.json"))
		Expect(err).To(BeNil())
		var items pkg.Items
		Expect(json.Unmarshal(raw, &items)).To(Succeed())
		store.ReadReturns(items, nil)

		provenance := &mocks.ProvenanceResolver{}
		provenance.ResolveReturns(pkg.Provenances{})
		// The raw capture ran against a stub `wezterm cli list` whose panes are
		// 10, 20, 30 and 40 (COMMAND.md names 10/20/40; the board-missing row
		// renders pane 30, so 30 is in the captured listing too). The liveness
		// filter drops every row whose pane is absent from the live listing, so
		// the Go side must present the same listing to keep parity.
		panes := &mocks.PaneLister{}
		panes.ListReturns(map[int]pkg.Pane{
			10: {PaneID: 10}, 20: {PaneID: 20}, 30: {PaneID: 30}, 40: {PaneID: 40},
		}, nil)

		// Pin the clock one hour after the fixture's frozen timestamp (1765000000)
		// so every fixture record lies inside the open/recent window and the
		// stuck tool marker is older than the 20-minute threshold; a live clock
		// would age the 2025-12-06 records out of the population.
		clock := libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(stdtime.Unix(1765000000+3600, 0))
		})
		reader := pkg.NewWhoNeedsMeReader(
			store, provenance, panes,
			pkg.NewTranscriptReader(filepath.Join(dir, "projects")),
			filepath.Join(dir, "sessions"),
			filepath.Join(dir, "state"),
			pkg.FixtureVaultClient(filepath.Join(dir, "Documents", "Obsidian", "Vault")), "Vault",
			clock,
		)
		feed, err := reader.Read(ctx)
		Expect(err).To(BeNil())
		return feed
	}

	sections := func(feed pkg.WhoNeedsMeFeed) map[string][]pkg.WhoNeedsMeSectionRow {
		return map[string][]pkg.WhoNeedsMeSectionRow{
			"rendered-panels": feed.RenderedPanels,
			"stuck":           feed.Stuck,
			"reapable":        feed.Reapable,
			"idle":            feed.IdleTurnEnded,
			"last-closers":    feed.LastClosers,
			"board-missing":   feed.BoardMissing,
		}
	}

	BeforeEach(func() { ctx = context.Background() })

	It("matches the raw script rows on the populated fixture", func() {
		feed := run("populated")
		got := sections(feed)
		mapping := mappingOf("populated")
		for name, rows := range got {
			path := filepath.Join(
				"testdata",
				"who-needs-me-parity",
				"populated",
				"raw",
				name+".txt",
			)
			if name == "idle" {
				Expect(
					len(rows),
				).To(Equal(rawCount(path)), "idle count must match the raw script output")
				Expect(
					len(rows),
				).To(BeNumerically(">", 0), "idle must be non-empty on the populated fixture")
				Expect(mapping[name].Count).NotTo(BeNil())
				Expect(
					*mapping[name].Count,
				).To(Equal(rawCount(path)), "mapping idle count must match raw")
				continue
			}
			raw := rawRows(path)
			Expect(
				feedRows(rows),
			).To(Equal(raw), "section %s must name the same rows as the raw script output", name)
			Expect(
				raw,
			).NotTo(BeEmpty(), "section %s must be non-empty on the populated fixture", name)
			mapped := []string{}
			for _, r := range mapping[name].Rows {
				mapped = append(mapped, r.Pane+"|"+r.SessionID)
			}
			sort.Strings(mapped)
			Expect(mapped).To(Equal(raw), "mapping %s must equal the raw script rows", name)
		}
	})

	It("matches the raw script rows on the empty fixture", func() {
		feed := run("empty")
		got := sections(feed)
		for name, rows := range got {
			path := filepath.Join("testdata", "who-needs-me-parity", "empty", "raw", name+".txt")
			if name == "idle" {
				Expect(
					len(rows),
				).To(Equal(rawCount(path)), "idle count must match the raw script output")
				continue
			}
			raw := rawRows(path)
			Expect(
				feedRows(rows),
			).To(Equal(raw), "section %s must name the same rows as the raw script output", name)
			Expect(raw).To(BeEmpty(), "section %s must be empty on the empty fixture", name)
		}
	})
})
