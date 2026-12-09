// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// This file holds JSON member selection, duplicate tracking and field-map pooling.

// maxPooledJSONFieldKeys bounds retained multi-parameter JSON field maps.
const maxPooledJSONFieldKeys = 64

// maxJSONDuplicateValues bounds repeated selected members so a small body cannot
// force unbounded RawMessage retention and sequential unmarshaling.
const maxJSONDuplicateValues = 1024

// jsonNullLiteral is the JSON null token, compared without building a slice per request.
var jsonNullLiteral = []byte("null")

// errJSONDuplicateLimit reports exceeding the shared repeated-value budget
// across all selected JSON members.
var errJSONDuplicateLimit = errors.New("JSON duplicate key limit exceeded")

// pooledJSONFields owns one request-scoped raw-member map.
type pooledJSONFields struct {
	// values holds the latest raw value selected for each accepted member name.
	values map[string]json.RawMessage
	// duplicates holds all raw occurrences for members with repeated names.
	duplicates map[string][]json.RawMessage
	// large reports whether the field map must be discarded instead of pooled.
	large bool
}

// jsonFieldsPool reuses maps whose RawMessage values alias the request body only
// during binding.
var jsonFieldsPool = sync.Pool{
	New: func() any {
		return &pooledJSONFields{values: make(map[string]json.RawMessage)}
	},
}

// acquireJSONFields clears a pooled field map before decoding.
func acquireJSONFields(keyCount int) *pooledJSONFields {
	fields := jsonFieldsPool.Get().(*pooledJSONFields)
	clear(fields.values)
	fields.duplicates = nil
	fields.large = keyCount > maxPooledJSONFieldKeys
	return fields
}

// releaseJSONFields drops body aliases and pools only bounded maps.
func releaseJSONFields(fields *pooledJSONFields) {
	if fields == nil {
		return
	}
	clear(fields.values)
	if fields.duplicates != nil {
		fields.duplicates = nil
	}
	if !fields.large {
		jsonFieldsPool.Put(fields)
	}
}

// jsonKeyLinearScanLimit is the parameter count up to which keys are scanned
// directly; larger lists use the startup-built map to avoid request-time
// O(parameters × fields) work.
const jsonKeyLinearScanLimit = 8

// buildJSONKeyTable builds a name-to-index map when linear scanning would be slower.
func buildJSONKeyTable(keys []string) map[string]int {
	if len(keys) <= jsonKeyLinearScanLimit {
		return nil
	}
	table := make(map[string]int, len(keys))
	for i, key := range keys {
		table[key] = i
	}
	return table
}

// jsonKeyIndexTable finds an unescaped JSON key in a precomputed lookup table.
func jsonKeyIndexTable(table map[string]int, raw []byte) int {
	index, ok := table[string(raw)]
	if !ok {
		return -1
	}
	return index
}

// jsonKeyIndexTableString finds a decoded JSON key in a precomputed lookup table.
func jsonKeyIndexTableString(table map[string]int, name string) int {
	index, ok := table[name]
	if !ok {
		return -1
	}
	return index
}

// decodeJSONFieldsIntoState validates and extracts members in one pass. Invalid
// input takes a cold standard-library path so syntax error types and offsets stay unchanged.
func decodeJSONFieldsIntoState(body []byte, keys []string, table map[string]int,
	fields map[string]json.RawMessage) (map[string][]json.RawMessage, error) {
	index := skipJSONSpace(body, 0)
	if index+4 <= len(body) && bytes.Equal(body[index:index+4], jsonNullLiteral) &&
		skipJSONSpace(body, index+4) == len(body) {
		return nil, errMultipleRequire
	}
	if index == len(body) || body[index] != '{' {
		if !json.Valid(body) {
			return nil, invalidJSONBodyError(body)
		}
		return nil, errors.New("invalid JSON body: expected an object")
	}

	// This walk validates the root object itself. Every member value goes through
	// validRawValue, the depth-bounded validating parser, so malformed input is
	// rejected here and never reaches skipJSONValueEnd, which only scans data that
	// already passed validation.
	parser := jsonExactParser{data: body, index: index + 1, depth: 1}
	parser.index = skipJSONSpace(body, parser.index)
	if parser.index < len(body) && body[parser.index] == '}' {
		parser.index = skipJSONSpace(body, parser.index+1)
		if parser.index != len(body) {
			return nil, invalidJSONBodyError(body)
		}
		return nil, nil
	}

	// duplicates collects ordered raw occurrences only when a selected key repeats.
	var duplicates map[string][]json.RawMessage
	duplicateCount := 0
	for {
		rawKey, escaped, valid := parser.scanValidKey()
		if !valid {
			return nil, invalidJSONBodyError(body)
		}
		keyBytes := rawKey[1 : len(rawKey)-1]
		// keyIndex identifies the selected parameter associated with this member.
		var keyIndex int
		if table != nil {
			keyIndex = jsonKeyIndexTable(table, keyBytes)
		} else {
			keyIndex = jsonKeyIndex(keys, keyBytes)
		}
		if keyIndex < 0 && escaped {
			// Escaped keys are uncommon; standard decoding preserves exact JSON semantics.
			// name holds the decoded member name for an escaped key.
			var name string
			_ = json.Unmarshal(rawKey, &name)
			if table != nil {
				keyIndex = jsonKeyIndexTableString(table, name)
			} else {
				keyIndex = jsonKeyIndexString(keys, name)
			}
		}
		parser.index = skipJSONSpace(body, parser.index)
		if parser.index == len(body) || body[parser.index] != ':' {
			return nil, invalidJSONBodyError(body)
		}
		parser.index = skipJSONSpace(body, parser.index+1)
		valueStart := parser.index
		if !parser.validRawValue() {
			return nil, invalidJSONBodyError(body)
		}
		index = parser.index
		if keyIndex >= 0 {
			key := keys[keyIndex]
			raw := body[valueStart:index]
			if _, exists := fields[key]; exists {
				duplicateCount++
				if duplicateCount > maxJSONDuplicateValues {
					// A later syntax error keeps precedence over the duplicate limit.
					if !json.Valid(body) {
						return nil, invalidJSONBodyError(body)
					}
					return nil, fmt.Errorf("%w for key %q", errJSONDuplicateLimit, key)
				}
				if previous, exists := duplicates[key]; exists {
					duplicates[key] = append(previous, raw)
				} else {
					if duplicates == nil {
						duplicates = make(map[string][]json.RawMessage)
					}
					duplicates[key] = []json.RawMessage{fields[key], raw}
				}
			}
			fields[key] = raw
		}
		index = skipJSONSpace(body, index)
		if index == len(body) {
			return nil, invalidJSONBodyError(body)
		}
		parser.index = index
		switch body[index] {
		case ',':
			parser.index = skipJSONSpace(body, index+1)
		case '}':
			parser.index = skipJSONSpace(body, index+1)
			if parser.index != len(body) {
				return nil, invalidJSONBodyError(body)
			}
			return duplicates, nil
		default:
			return nil, invalidJSONBodyError(body)
		}
	}
}

// invalidJSONBodyError preserves encoding/json's concrete syntax error and offset.
func invalidJSONBodyError(body []byte) error {
	return fmt.Errorf("invalid JSON body: %w", json.Unmarshal(body, &json.RawMessage{}))
}

// jsonKeyIndex matches an unescaped JSON key against the startup key slice.
func jsonKeyIndex(keys []string, raw []byte) int {
	for i, key := range keys {
		if len(key) != len(raw) {
			continue
		}
		matched := true
		for j := range len(raw) {
			if key[j] != raw[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// jsonKeyIndexString finds a decoded JSON key by scanning the startup key slice.
func jsonKeyIndexString(keys []string, name string) int {
	for i, key := range keys {
		if key == name {
			return i
		}
	}
	return -1
}
