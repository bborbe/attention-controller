// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	stdtime "time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/pkg"
	"github.com/bborbe/attention-controller/pkg/vaultapi"
)

var _ = Describe("CompletedTaskSource", func() {
	// The fixture is vault-api's own list projection — the JSON the service
	// returns — not the vault's markdown. Reading files here would re-test a
	// parser this source no longer has: the shapes that matter now are the two
	// statuses, the two completion-date forms, and the terminal-but-undated row.
	const vault = "private-personal"

	var ctx context.Context
	var tasks []pkg.CompletedTask
	var server *httptest.Server

	items := func(status string) []vaultapi.TaskItem {
		switch status {
		case "completed":
			return []vaultapi.TaskItem{
				{
					ID:            "id-alpha",
					Title:         "Completed Alpha",
					Status:        "completed",
					Phase:         "done",
					Vault:         vault,
					CompletedDate: ptr("2026-10-18"),
				},
				{
					// Terminal but undated: no completion moment, so it may
					// suppress nothing.
					ID:     "id-delta",
					Title:  "Undated Delta",
					Status: "completed",
					Vault:  vault,
				},
			}
		case "aborted":
			return []vaultapi.TaskItem{
				{
					ID:            "id-beta",
					Title:         "Aborted Beta",
					Status:        "aborted",
					Vault:         vault,
					CompletedDate: ptr("2026-10-17T17:00:00Z"),
				},
				{
					// A non-terminal row must never survive the filter, even when
					// vault-api answers it for the requested status.
					ID:     "id-gamma",
					Title:  "In Progress Gamma",
					Status: "in_progress",
					Vault:  vault,
				},
			}
		}
		return nil
	}

	names := func(tasks []pkg.CompletedTask) map[string]pkg.CompletedTask {
		byName := make(map[string]pkg.CompletedTask, len(tasks))
		for _, task := range tasks {
			byName[task.Name] = task
		}
		return byName
	}

	record := func(detail string, ts stdtime.Time) pkg.EventIngestRecord {
		value := float64(ts.Unix())
		return pkg.EventIngestRecord{
			ItemID: "iid-1",
			Kind:   "permission",
			Open:   true,
			Event:  "Stop",
			Detail: detail,
			TS:     &value,
		}
	}

	filter := func() pkg.EventIngestFilter {
		return pkg.NewFinishedTaskFilter(func(context.Context) []pkg.CompletedTask {
			return tasks
		})
	}

	BeforeEach(func() {
		ctx = context.Background()
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/api/v1/tasks"))
			Expect(r.URL.Query().Get("vault")).To(Equal(vault))
			response := map[string]interface{}{
				"items": items(r.URL.Query().Get("status")),
				"total": 0,
			}
			w.Header().Set("Content-Type", "application/json")
			Expect(json.NewEncoder(w).Encode(response)).To(Succeed())
		}))
		tasks = pkg.NewCompletedTaskSource(
			vaultapi.NewClient(server.URL, ""),
			vault,
		)(ctx)
	})

	AfterEach(func() {
		server.Close()
	})

	It("treats a completed and an aborted task as finished and an in_progress one as not", func() {
		byName := names(tasks)

		Expect(byName).To(HaveKey("Completed Alpha"))
		Expect(byName).To(HaveKey("Aborted Beta"))
		Expect(byName).NotTo(HaveKey("In Progress Gamma"))
		// Terminal but undated: no completion moment, so it may suppress nothing.
		Expect(byName).NotTo(HaveKey("Undated Delta"))
		// The instant form must resolve exactly, not merely appear — it is the shape
		// almost every real completion date uses.
		Expect(byName["Aborted Beta"].CompletedAt.Equal(
			stdtime.Date(2026, 10, 17, 17, 0, 0, 0, stdtime.UTC),
		)).To(BeTrue())
	})

	It("resolves a date-only completion to end of day, not start of day", func() {
		alpha, ok := names(tasks)["Completed Alpha"]
		Expect(ok).To(BeTrue())

		Expect(alpha.CompletedAt.Year()).To(Equal(2026))
		Expect(alpha.CompletedAt.Month()).To(Equal(stdtime.October))
		Expect(alpha.CompletedAt.Day()).To(Equal(18))
		Expect(alpha.CompletedAt.Hour()).To(Equal(23))
		Expect(alpha.CompletedAt.Minute()).To(Equal(59))
		Expect(alpha.CompletedAt.Second()).To(Equal(59))

		// The fixture's date is chosen so the two readings disagree at midday: a
		// start-of-day implementation has the task finished before the ask and
		// suppresses, end-of-day delivers. This half is what makes the value above
		// discriminating rather than merely present.
		noon := stdtime.Date(2026, 10, 18, 12, 0, 0, 0, stdtime.Local)
		Expect(filter().Skip(ctx, record("done with [[Completed Alpha]]", noon))).To(BeFalse())

		after := stdtime.Date(2026, 10, 19, 0, 0, 0, 0, stdtime.Local)
		Expect(filter().Skip(ctx, record("done with [[Completed Alpha]]", after))).To(BeTrue())
	})

	It("parses a wikilink to the task name and ignores surrounding prose", func() {
		askedAt := stdtime.Date(2026, 10, 19, 0, 0, 0, 0, stdtime.Local)

		// The link resolves to the bare task name, so the surrounding prose neither
		// helps nor blocks the match.
		Expect(filter().Skip(ctx, record(
			"All done — see [[Completed Alpha]] for the details.",
			askedAt,
		))).To(BeTrue())

		// A bare mention is not a link: the name appears, but nothing names a task,
		// so the closer is delivered.
		Expect(filter().Skip(ctx, record(
			"All done with Completed Alpha for the details.",
			askedAt,
		))).To(BeFalse())
	})

	It("returns nothing when vault-api cannot answer, so the record is forwarded", func() {
		server.Close()
		Expect(pkg.NewCompletedTaskSource(
			vaultapi.NewClient(server.URL, ""),
			vault,
		)(ctx)).To(BeEmpty())
	})

	It("returns nothing for an unconfigured vault", func() {
		Expect(pkg.NewCompletedTaskSource(
			vaultapi.NewClient(server.URL, ""),
			"",
		)(ctx)).To(BeEmpty())
	})
})

// ptr returns a pointer to value.
func ptr(value string) *string {
	return &value
}
