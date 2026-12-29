// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"

	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// historyMatcher is a merged HistoryFilter, prepared for the walk. The zero
// value matches everything.
type historyMatcher struct {
	ids              map[ProducerID]struct{}
	producerNeedles  [][]byte
	prefix           DedupKey
	prefixNeedle     []byte
	ratedOnly        bool
	requestID        string
	requestIDNeedle  []byte
	questionID       string
	questionIDNeedle []byte
	answeredFrom     *libtime.DateTime
	answeredTo       *libtime.DateTime
}

// newHistoryMatcher merges the filters and builds the raw-byte needles.
//
// ⚠️ Each needle is the field as the store ENCODED it — the key plus the value
// through json.Marshal — so its escaping matches the stored bytes exactly. A
// needle built by string concatenation would miss a value JSON escapes, and a
// miss here silently drops a real match. The prefix needle is the marshalled
// prefix with its closing quote removed, so it matches any value that STARTS
// with the prefix.
func newHistoryMatcher(filters []HistoryFilter) historyMatcher {
	m := historyMatcher{}
	for _, f := range filters {
		m.addProducers(f.Producers)
		if f.DedupKeyPrefix != "" {
			m.prefix = f.DedupKeyPrefix
		}
		if f.RatedOnly {
			m.ratedOnly = true
		}
		if f.RequestID != "" {
			m.requestID = f.RequestID
		}
		if f.QuestionID != "" {
			m.questionID = f.QuestionID
		}
		if f.AnsweredFrom != nil {
			m.answeredFrom = f.AnsweredFrom
		}
		if f.AnsweredTo != nil {
			m.answeredTo = f.AnsweredTo
		}
	}
	m.prefixNeedle = dedupKeyPrefixNeedle(m.prefix)
	m.requestIDNeedle = requestIDNeedle(m.requestID)
	m.questionIDNeedle = questionIDNeedle(m.questionID)
	return m
}

// addProducers folds one filter's producer ids into the matcher, skipping an
// empty id (it would match every item whose producer declared none) and a
// duplicate. Split out of newHistoryMatcher for the same reason the store's walk
// was split from its bounds: the loop is one rule, and the merged function's
// cognitive budget is spent on the filter merge.
func (m *historyMatcher) addProducers(producers []ProducerID) {
	for _, p := range producers {
		if p == "" {
			continue
		}
		if m.ids == nil {
			m.ids = map[ProducerID]struct{}{}
		}
		if _, seen := m.ids[p]; seen {
			continue
		}
		m.ids[p] = struct{}{}
		if value, err := json.Marshal(string(p)); err == nil {
			m.producerNeedles = append(
				m.producerNeedles,
				append([]byte(`"producer_id":`), value...),
			)
		}
	}
}

// dedupKeyPrefixNeedle is the marshalled prefix with its closing quote removed,
// so it matches any value that STARTS with the prefix.
func dedupKeyPrefixNeedle(prefix DedupKey) []byte {
	if prefix == "" {
		return nil
	}
	value, err := json.Marshal(string(prefix))
	if err != nil {
		return nil
	}
	return append([]byte(`"dedup_key":`), value[:len(value)-1]...)
}

// requestIDNeedle is the field as the store encoded it, closing quote included,
// so it matches only the exact request id.
//
// ⚠️ The closing quote is what makes this an exact match rather than the prefix
// match dedupKeyPrefixNeedle deliberately is. Dropping it here would answer a
// lookup for one gate with every gate that starts with the same characters.
func requestIDNeedle(requestID string) []byte {
	if requestID == "" {
		return nil
	}
	value, err := json.Marshal(requestID)
	if err != nil {
		return nil
	}
	return append([]byte(`"request_id":`), value...)
}

// questionIDNeedle is the field as the store encoded it, closing quote included,
// so it matches only the exact question id. Same rule as requestIDNeedle: the
// closing quote is what keeps a lookup for one question from answering with
// every question sharing its first characters.
func questionIDNeedle(questionID string) []byte {
	if questionID == "" {
		return nil
	}
	value, err := json.Marshal(questionID)
	if err != nil {
		return nil
	}
	return append([]byte(`"question_id":`), value...)
}

// mayMatch reports whether the raw entry could pass every set filter. It can
// only rule an entry OUT; a read error answers true so the decode that follows
// reports it.
func (m historyMatcher) mayMatch(it libkv.Item) bool {
	if !m.narrows() {
		return true
	}
	ok := true
	err := it.Value(func(v []byte) error {
		ok = m.mayMatchBytes(v)
		return nil
	})
	return err != nil || ok
}

// producerIDs returns the matcher's producer ids in sorted order, for the
// producer-keyed history walk. Empty when the matcher carries no producer
// filter.
func (m historyMatcher) producerIDs() []ProducerID {
	ids := make([]ProducerID, 0, len(m.ids))
	for id := range m.ids {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// narrows reports whether any filter is set. A matcher with none matches every
// row, so the walk skips the read entirely rather than testing each needle.
func (m historyMatcher) narrows() bool {
	return len(m.ids) > 0 || m.prefix != "" || m.ratedOnly || m.requestID != "" ||
		m.questionID != "" || m.hasAnsweredRange()
}

// hasAnsweredRange reports whether the matcher carries an answered_at bound.
// HistoryJSON uses it to choose the answered-at-ordered index over the
// creation-ordered history index.
func (m historyMatcher) hasAnsweredRange() bool {
	return m.answeredFrom != nil || m.answeredTo != nil
}

// mayMatchBytes is the raw-byte pre-check: every needle must appear in the entry
// as the store encoded it.
//
// ⚠️ It is split from mayMatch because the per-needle rules are one concern and
// the libkv iteration is another — merged, the function exceeded the cognitive
// budget and the next filter added would have to fight the linter rather than
// the problem.
func (m historyMatcher) mayMatchBytes(v []byte) bool {
	// ⚠️ An unrated item omits the field entirely (`rating,omitempty`), so the
	// needle is the KEY with its colon — matching `"rated_at":` would be wrong
	// in both directions, and a bare `"rating"` would also match the key name
	// inside `"rating":null` if a future encoder ever wrote it.
	if m.ratedOnly && !bytes.Contains(v, []byte(`"rating":`)) {
		return false
	}
	if m.prefixNeedle != nil && !bytes.Contains(v, m.prefixNeedle) {
		return false
	}
	// ⚠️ A permission card created before the field existed omits `request_id`
	// entirely (`omitempty`), so this needle rules those rows out rather than
	// matching an empty value — which is what a lookup for a real gate wants.
	if m.requestIDNeedle != nil && !bytes.Contains(v, m.requestIDNeedle) {
		return false
	}
	// ⚠️ A question card created before the field existed omits `question_id`
	// entirely (`omitempty`), so this needle rules those rows out rather than
	// matching an empty value.
	if m.questionIDNeedle != nil && !bytes.Contains(v, m.questionIDNeedle) {
		return false
	}
	// ⚠️ An unanswered item omits `answered_at` entirely (`omitempty`), so the
	// key-with-colon needle rules those rows out before the decode. A value that
	// merely mentions the string inside its payload still decodes and is checked
	// exactly by matches.
	if m.hasAnsweredRange() && !bytes.Contains(v, []byte(`"answered_at":`)) {
		return false
	}
	if len(m.producerNeedles) == 0 {
		return true
	}
	for _, needle := range m.producerNeedles {
		if bytes.Contains(v, needle) {
			return true
		}
	}
	return false
}

// matches is the exact check on the decoded item.
func (m historyMatcher) matches(item Item) bool {
	if len(m.ids) > 0 {
		if _, ok := m.ids[item.ProducerID]; !ok {
			return false
		}
	}
	if m.prefix != "" && !strings.HasPrefix(string(item.DedupKey), string(m.prefix)) {
		return false
	}
	if m.ratedOnly && item.Rating == NoRating {
		return false
	}
	if m.requestID != "" && item.RequestID != m.requestID {
		return false
	}
	if m.questionID != "" && item.QuestionID != m.questionID {
		return false
	}
	return m.matchesAnsweredRange(item)
}

// matchesAnsweredRange checks the inclusive answered_at window. An unanswered
// item never matches a time-narrowed read.
func (m historyMatcher) matchesAnsweredRange(item Item) bool {
	if !m.hasAnsweredRange() {
		return true
	}
	if item.AnsweredAt == nil {
		return false
	}
	answered := item.AnsweredAt.Time()
	if m.answeredFrom != nil && answered.Before(m.answeredFrom.Time()) {
		return false
	}
	if m.answeredTo != nil && answered.After(m.answeredTo.Time()) {
		return false
	}
	return true
}

// decode returns the entry's item and whether it passes the filter.
//
// ⚠️ The pre-check reads the RAW bytes, before the decode. The decode is most
// of what a page costs, and a poller looking for its own cards matches a
// handful of rows among thousands, so deciding from the bytes is what makes the
// filtered read cheap. The bytes can only rule a row OUT; a row they keep is
// decoded and checked exactly.
func (m historyMatcher) decode(ctx context.Context, it libkv.Item) (Item, bool, error) {
	if !m.mayMatch(it) {
		return Item{}, false, nil
	}
	item, err := decodeHistoryIndexEntry(ctx, it)
	if err != nil {
		return Item{}, false, err
	}
	return item, m.matches(item), nil
}
