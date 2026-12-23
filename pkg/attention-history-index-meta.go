// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"

	"github.com/bborbe/errors"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
)

// historyIndexMeta is the subset of a history index entry the unfiltered
// History walk needs: the item's state and the two timestamps that decide
// whether an OPEN row is expired and how long a page stays valid.
type historyIndexMeta struct {
	state     State
	expiresAt *libtime.DateTime
	createdAt libtime.DateTime
}

// historyIndexEntryFast reads one history index entry without decoding its full
// Item JSON.
//
// ⚠️ The history index value is the JSON encoding of an Item, and a page walk
// decodes EVERY entry above its offset just to read state and expiry (the 2026-12-23
// 06:18 CET 300 s profile: walkHistoryPage 43.46 s of 73.32 s, historyMatcher.decode
// 39.12 s). The unfiltered walk therefore scans only the top-level fields it needs
// and returns the raw value bytes for the visitor to emit verbatim — the stored
// bytes are already the JSON the page serves. A value the fast scan does not
// recognise falls back to decodeHistoryIndexEntry, so an unusual encoding behaves
// exactly as before.
func historyIndexEntryFast(ctx context.Context, it libkv.Item) (Item, []byte, error) {
	var raw []byte
	if err := it.Value(func(v []byte) error {
		raw = v
		return nil
	}); err != nil {
		return Item{}, nil, errors.Wrap(ctx, err, "read history index entry failed")
	}
	meta, err := parseHistoryIndexMeta(ctx, raw)
	if err != nil {
		item, decodeErr := decodeHistoryIndexEntry(ctx, it)
		if decodeErr != nil {
			return Item{}, nil, decodeErr
		}
		return item, nil, nil
	}
	return Item{
		State:     meta.state,
		ExpiresAt: meta.expiresAt,
		CreatedAt: meta.createdAt,
	}, raw, nil
}

// parseHistoryIndexMeta reads the top-level state, expires_at and created_at
// fields of a history index entry without decoding the rest of the Item.
func parseHistoryIndexMeta(ctx context.Context, raw []byte) (historyIndexMeta, error) {
	var meta historyIndexMeta
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return meta, errors.Errorf(ctx, "history index entry is not a JSON object")
	}
	i++
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return meta, errors.Errorf(ctx, "history index entry truncated")
		}
		if raw[i] == '}' {
			return meta, nil
		}
		keyEnd, err := findJSONStringEnd(raw, i)
		if err != nil {
			return meta, err
		}
		key := string(raw[i+1 : keyEnd-1])
		i = skipJSONSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return meta, errors.Errorf(ctx, "history index entry key %q has no colon", key)
		}
		i, err = parseHistoryMetaField(ctx, &meta, key, raw, skipJSONSpace(raw, i+1))
		if err != nil {
			return meta, err
		}
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return meta, errors.Errorf(ctx, "history index entry truncated")
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			return meta, nil
		}
		return meta, errors.Errorf(ctx, "history index entry has unexpected byte %q", raw[i])
	}
}

// parseHistoryMetaField reads one top-level field's value and returns the index
// just past it. Every field other than the three the walk reads is skipped.
func parseHistoryMetaField(
	ctx context.Context,
	meta *historyIndexMeta,
	key string,
	raw []byte,
	i int,
) (int, error) {
	switch key {
	case "state":
		value, next, err := parseJSONStringValue(ctx, raw, i)
		if err != nil {
			return i, err
		}
		meta.state = State(value)
		return next, nil
	case "expires_at":
		value, next, err := parseJSONDateTimePointer(ctx, raw, i)
		if err != nil {
			return i, err
		}
		meta.expiresAt = value
		return next, nil
	case "created_at":
		value, next, err := parseJSONDateTime(ctx, raw, i)
		if err != nil {
			return i, err
		}
		meta.createdAt = value
		return next, nil
	default:
		return skipJSONValue(ctx, raw, i)
	}
}

// skipJSONSpace advances past JSON whitespace.
func skipJSONSpace(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// findJSONStringEnd returns the index just past the closing quote of the JSON
// string starting at start. It uses bytes.IndexByte for the quote and counts the
// preceding backslashes to tell an escaped quote from the end of the string.
func findJSONStringEnd(raw []byte, start int) (int, error) {
	if start >= len(raw) || raw[start] != '"' {
		return 0, stderrors.New("expected JSON string")
	}
	pos := start + 1
	for {
		idx := bytes.IndexByte(raw[pos:], '"')
		if idx < 0 {
			return 0, stderrors.New("unterminated JSON string")
		}
		quote := pos + idx
		backslashes := 0
		for j := quote - 1; j > start && raw[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return quote + 1, nil
		}
		pos = quote + 1
	}
}

// parseJSONStringValue decodes one JSON string value.
func parseJSONStringValue(ctx context.Context, raw []byte, i int) (string, int, error) {
	end, err := findJSONStringEnd(raw, i)
	if err != nil {
		return "", i, errors.Wrap(ctx, err, "parse JSON string failed")
	}
	var value string
	if err := json.Unmarshal(raw[i:end], &value); err != nil {
		return "", i, errors.Wrap(ctx, err, "decode JSON string failed")
	}
	return value, end, nil
}

// parseJSONDateTime decodes one JSON DateTime string value.
func parseJSONDateTime(ctx context.Context, raw []byte, i int) (libtime.DateTime, int, error) {
	end, err := findJSONStringEnd(raw, i)
	if err != nil {
		return libtime.DateTime{}, i, errors.Wrap(ctx, err, "parse JSON date string failed")
	}
	var value libtime.DateTime
	if err := json.Unmarshal(raw[i:end], &value); err != nil {
		return libtime.DateTime{}, i, errors.Wrap(ctx, err, "decode JSON date failed")
	}
	return value, end, nil
}

// parseJSONDateTimePointer decodes one JSON DateTime string or null value.
func parseJSONDateTimePointer(
	ctx context.Context,
	raw []byte,
	i int,
) (*libtime.DateTime, int, error) {
	if bytes.HasPrefix(raw[i:], []byte("null")) {
		return nil, i + len("null"), nil
	}
	value, next, err := parseJSONDateTime(ctx, raw, i)
	if err != nil {
		return nil, i, err
	}
	return &value, next, nil
}

// skipJSONValue advances past one JSON value (string, object, array or scalar)
// without decoding it.
func skipJSONValue(ctx context.Context, raw []byte, i int) (int, error) {
	if i >= len(raw) {
		return i, errors.Errorf(ctx, "history index entry truncated")
	}
	switch raw[i] {
	case '"':
		end, err := findJSONStringEnd(raw, i)
		if err != nil {
			return i, errors.Wrap(ctx, err, "skip JSON string failed")
		}
		return end, nil
	case '{', '[':
		return skipJSONContainer(ctx, raw, i)
	default:
		for i < len(raw) {
			switch raw[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i, nil
			}
			i++
		}
		return i, nil
	}
}

// skipJSONContainer advances past one balanced JSON object or array.
func skipJSONContainer(ctx context.Context, raw []byte, i int) (int, error) {
	depth := 0
	for i < len(raw) {
		switch raw[i] {
		case '"':
			end, err := findJSONStringEnd(raw, i)
			if err != nil {
				return i, errors.Wrap(ctx, err, "skip JSON string failed")
			}
			i = end
			continue
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return i, errors.Errorf(ctx, "unterminated JSON container")
}
