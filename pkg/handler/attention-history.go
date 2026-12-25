// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"

	"github.com/bborbe/attention-controller/pkg"
)

const (
	// historyLimitParam and historyOffsetParam are the query parameters the
	// endpoint pages with. `limit` and `offset` are the names the REST guide
	// prescribes for a paginated collection, not names invented here.
	historyLimitParam  = "limit"
	historyOffsetParam = "offset"

	// historyProducerParam narrows the page to one or more producers; repeat it
	// for several (`?producer_id=a&producer_id=b`). Absent means every producer,
	// so every existing caller is unchanged.
	historyProducerParam = "producer_id"

	// historyDedupPrefixParam narrows the page to items whose dedup key starts
	// with the value (`?dedup_key_prefix=park:`).
	historyDedupPrefixParam = "dedup_key_prefix"

	// historyRequestIDParam narrows the page to the ONE item whose `request_id`
	// is exactly the value (`?request_id=dnfc19wabg5s`).
	//
	// ⚠️ It is the join a permission-integrity investigation needs: a park's
	// request id is what the wrapper logs, and the item that carries the answer
	// is unreachable by any other documented route once it closes. History is the
	// read that includes closed items, which is why the filter lives here and not
	// on the open-only read or board.
	historyRequestIDParam = "request_id"

	// historyRatedParam narrows the page to items the operator has rated
	// (`?rated=true`). It exists for the ratings readout: the read is O(offset),
	// so walking every page to find the rated rows is what made the daily
	// readout time out against a 150k-item store. `false` or absent reads as no
	// filter, and a value that is neither is a 400 — a typo must not silently
	// return the whole store to a caller that believes it asked for rated rows.
	historyRatedParam = "rated"

	// historyAnsweredFromParam and historyAnsweredToParam narrow the page to
	// items whose `answered_at` falls inside an inclusive time range
	// (`?answered_at_from=2026-12-01T00:00:00Z&answered_at_to=2026-12-08T00:00:00Z`).
	// Both are ISO-8601 and additive to every existing parameter; an unanswered
	// item never matches. A present-but-unparseable value is a 400, like every
	// other typed parameter here.
	historyAnsweredFromParam = "answered_at_from"
	historyAnsweredToParam   = "answered_at_to"

	// historyDefaultLimit bounds the response when the caller names no limit.
	//
	// ⚠️ It is sized from the payload rather than from taste. Rows average ~840
	// bytes, so 1000 is ~0.8 MB — comfortably under the 2 MB the criterion pins,
	// and roughly 23x below the 18.8 MB the unbounded read returned.
	//
	// `limit=0` does NOT raise this to the whole store — it resolves to
	// historyMaxLimit, the largest page one request may ask for. A caller that
	// genuinely needs more than that walks the pages, which the endpoint's own
	// doc requires in order to count at all — though that walk is not stable
	// while an item is expiring, as the doc spells out.
	historyDefaultLimit = 1000

	// historyMaxLimit is the largest page one request may ask for, and the value
	// `limit=0` now resolves to.
	//
	// ⚠️ It exists because the page is materialised in memory before it is
	// encoded, so an unbounded one sets the process footprint for hours after it
	// is served — macOS keeps released pages counted in `phys_footprint`, so the
	// high-water mark, not the live set, is what the operator sees. Measured
	// 2026-11-04: a 50,000-row read allocates roughly 200 MB, and two overlapping
	// reads produced a 386 MB peak against a 23 MB live heap. 10,000 rows is about
	// 8 MB encoded and is still an order of magnitude above any page a caller
	// reads today.
	historyMaxLimit = 10000
)

// clampHistoryLimit bounds one page. `limit=0` has always meant "the whole
// store", and that is the value this exists to remove: a caller that wants more
// than historyMaxLimit walks the pages, which the endpoint's own doc already
// requires for a stable count.
func clampHistoryLimit(limit int) int {
	if limit <= 0 || limit > historyMaxLimit {
		return historyMaxLimit
	}
	return limit
}

// NewAttentionHistoryHandler creates an HTTP handler that returns items
// regardless of state, newest-first and paginated.
//
// It exists for counting, not rendering: the read path returns only open items
// and prunes expired items, so it cannot say how many items a manager resolved
// or the operator was asked about. This handler never prunes, and narrows on
// exactly one thing — an expired OPEN item, which is neither what resolved nor
// what escalated — which is what makes a resolved-versus-escalated split
// countable.
//
// ⚠️ Pagination bounds the RESPONSE, and a consumer that counts must walk the
// pages rather than read one — but ⚠️ **the walk is not stable while an item is
// expiring.** The expiry narrowing is a wall-clock predicate, so a row can stop
// being reachable partway through a paginated walk and every later row shifts
// one position earlier; a slow multi-page walk can drop a row at no offset at
// all. A consumer counting resolutions must walk faster than the expiry horizon
// or pin a cutoff. That is the price of the narrowing, and it is stated here
// rather than left to be discovered as a wrong count. The response stays a bare JSON array — the REST
// guide records that a pagination envelope is not yet standardized and should not
// be invented silently here, and three existing consumers parse the array.
func NewAttentionHistoryHandler(store pkg.AttentionStore) http.Handler {
	return libhttp.NewJSONErrorHandler(
		libhttp.WithErrorFunc(
			func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
				limit, err := historyIntParam(ctx, req, historyLimitParam, historyDefaultLimit)
				if err != nil {
					return err
				}
				limit = clampHistoryLimit(limit)
				offset, err := historyIntParam(ctx, req, historyOffsetParam, 0)
				if err != nil {
					return err
				}
				ratedOnly, err := historyBoolParam(ctx, req, historyRatedParam)
				if err != nil {
					return err
				}
				answeredFrom, err := historyTimeParam(ctx, req, historyAnsweredFromParam)
				if err != nil {
					return err
				}
				answeredTo, err := historyTimeParam(ctx, req, historyAnsweredToParam)
				if err != nil {
					return err
				}
				body, err := store.HistoryJSON(ctx, limit, offset, pkg.HistoryFilter{
					Producers:      historyProducers(req),
					DedupKeyPrefix: pkg.DedupKey(req.URL.Query().Get(historyDedupPrefixParam)),
					RatedOnly:      ratedOnly,
					RequestID:      req.URL.Query().Get(historyRequestIDParam),
					AnsweredFrom:   answeredFrom,
					AnsweredTo:     answeredTo,
				})
				if err != nil {
					// ⚠️ The answered-at and history-by-producer indexes build
					// lazily; a caller arriving mid-build gets 503 + Retry-After
					// rather than a partial page.
					if errors.Is(err, pkg.ErrAnsweredAtIndexBuilding) ||
						errors.Is(err, pkg.ErrHistoryByProducerIndexBuilding) {
						resp.Header().Set("Retry-After", "2")
						return libhttp.WrapWithCode(
							errors.Wrap(ctx, err, "history failed"),
							pkg.ErrorCodeUnavailable,
							http.StatusServiceUnavailable,
						)
					}
					return libhttp.WrapWithCode(
						errors.Wrap(ctx, err, "history failed"),
						libhttp.ErrorCodeInternal,
						http.StatusInternalServerError,
					)
				}
				// ⚠️ The body is served as json.RawMessage through the shared JSON
				// helper rather than written to the ResponseWriter directly. The
				// cache holds this exact byte slice, and re-encoding it from Items
				// would put back the decode the cache exists to avoid; RawMessage is
				// encoded verbatim, so the bytes on the wire are the cached ones.
				if err := libhttp.SendJSONResponse(
					ctx,
					resp,
					json.RawMessage(body),
					http.StatusOK,
				); err != nil {
					return errors.Wrap(ctx, err, "send response failed")
				}
				return nil
			},
		),
	)
}

// historyProducers reads every `producer_id` query value. An empty value is
// dropped here as well as in the store, so `?producer_id=` reads as "no filter"
// rather than as "items with no producer".
func historyProducers(req *http.Request) []pkg.ProducerID {
	var producers []pkg.ProducerID
	for _, raw := range req.URL.Query()[historyProducerParam] {
		if raw != "" {
			producers = append(producers, pkg.ProducerID(raw))
		}
	}
	return producers
}

// historyTimeParam reads one ISO-8601 time query parameter, returning nil when
// it is absent.
//
// ⚠️ Like historyIntParam and historyBoolParam, a present-but-unparseable value
// is a 400 rather than a fallback. Falling back would answer a typo with the
// whole store while the caller believes it asked for one answered window.
func historyTimeParam(
	ctx context.Context,
	req *http.Request,
	name string,
) (*libtime.DateTime, error) {
	raw := req.URL.Query().Get(name)
	if raw == "" {
		return nil, nil
	}
	parsed, err := libtime.ParseDateTime(ctx, raw)
	if err != nil {
		return nil, libhttp.WrapWithCode(
			errors.Wrapf(ctx, err, "parse %s failed", name),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
	return parsed, nil
}

// historyBoolParam reads one boolean query parameter, returning false when it is
// absent or `false`.
//
// ⚠️ Like historyIntParam, a present-but-unparseable value is a 400 rather than a
// fallback. `?rated=ture` reading as "no filter" would answer a caller with the
// whole store while it believes it asked for rated rows — the failure would
// surface as a readout that counts 150,000 items instead of a few hundred.
func historyBoolParam(
	ctx context.Context,
	req *http.Request,
	name string,
) (bool, error) {
	switch req.URL.Query().Get(name) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, libhttp.WrapWithCode(
			errors.New(ctx, name+" must be true or false"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
}

// historyIntParam reads one integer query parameter, returning fallback when it
// is absent.
//
// ⚠️ A present-but-unparseable value is a 400 rather than a fallback, and the
// distinction is the whole point. Falling back would answer a malformed request
// with a perfectly plausible page, so a caller with a typo (`?limit=1o00`) would
// silently page through a truncated history and never learn why — the failure
// would surface as wrong COUNTS, which is exactly what this endpoint exists to
// produce. Absent means default; wrong means error.
func historyIntParam(
	ctx context.Context,
	req *http.Request,
	name string,
	fallback int,
) (int, error) {
	raw := req.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, libhttp.WrapWithCode(
			errors.Wrapf(ctx, err, "parse %s failed", name),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
	if value < 0 {
		return 0, libhttp.WrapWithCode(
			errors.New(ctx, name+" must not be negative"),
			libhttp.ErrorCodeValidation,
			http.StatusBadRequest,
		)
	}
	return value, nil
}
