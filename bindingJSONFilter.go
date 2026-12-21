// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// filterJSONExactForType returns the bytes to decode and whether to use the
// identity decoder. A hidden field requires identity decoding of the original,
// validated input. Rewrite exact keys that need a different canonical JSON
// name and discard unknown keys that encoding/json would match by case folding.
// Unrelated unknown keys alone do not trigger a rewrite. Otherwise,
// encoding/json decodes the original or rewritten bytes. The scan can stop
// early, so callers must still check for syntax errors.
func filterJSONExactForType(t reflect.Type, data []byte) ([]byte, bool) {
	terminal, ok := derefType(t)
	if !ok || hasCustomJSONDecoder(terminal) {
		return data, false
	}
	start := skipJSONSpace(data, 0)
	parser := jsonExactParser{data: data, index: start}
	parser.validValue(terminal)
	if !parser.changed || parser.direct {
		return data, parser.direct
	}

	// Small inputs rewrite immediately. For large inputs the scan has
	// already ruled out hidden fields and measured discarded values.
	parser.index = start
	var out bytes.Buffer
	out.Grow(len(data) - parser.discardBytes)
	if parser.value(terminal, &out) {
		return data, true
	}
	return out.Bytes(), false
}

// value writes one filtered value. It returns true only when a hidden member
// requires the identity decoder and the caller must discard the partial output.
func (p *jsonExactParser) value(t reflect.Type, out *bytes.Buffer) bool {
	if p.data[p.index] != '{' && p.data[p.index] != '[' {
		p.copyRawValue(out)
		return false
	}
	t, ok := derefType(t)
	if !ok || hasCustomJSONDecoder(t) {
		p.copyRawValue(out)
		return false
	}
	switch t.Kind() {
	case reflect.Struct:
		if p.data[p.index] != '{' {
			p.copyRawValue(out)
			return false
		}
		return p.object(t, jsonStructFieldsOf(t), true, out)
	case reflect.Map:
		if p.data[p.index] != '{' {
			p.copyRawValue(out)
			return false
		}
		return p.object(t, nil, false, out)
	case reflect.Array, reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 || p.data[p.index] != '[' {
			p.copyRawValue(out)
			return false
		}
		return p.array(t.Elem(), out)
	default:
		p.copyRawValue(out)
		return false
	}
}

// object consumes an object, filtering struct members or retaining every map
// member. A hidden field stops all enclosing rewrites immediately.
func (p *jsonExactParser) object(
	t reflect.Type,
	fields map[string]*jsonFieldCandidate,
	filterMembers bool,
	out *bytes.Buffer,
) bool {
	p.index++
	out.WriteByte('{')
	p.index = skipJSONSpace(p.data, p.index)
	first := true
	for p.index < len(p.data) && p.data[p.index] != '}' {
		rawKey, escaped := p.scanKey()
		p.index = skipJSONSpace(p.data, p.index)
		p.index++
		p.index = skipJSONSpace(p.data, p.index)

		var fieldType reflect.Type
		exists := true
		if filterMembers {
			field, found := jsonFieldByKey(fields, rawKey, escaped)
			exists = found
			if found {
				if field.direct {
					return true
				}
				fieldType = field.typ
				if field.rewrite {
					rawKey = field.jsonKey
				}
			}
		} else {
			fieldType = t.Elem()
		}
		if !exists {
			p.discardRawValue()
		} else {
			if !first {
				out.WriteByte(',')
			}
			out.Write(rawKey)
			out.WriteByte(':')
			if p.value(fieldType, out) {
				return true
			}
			first = false
		}

		p.index = skipJSONSpace(p.data, p.index)
		if p.index < len(p.data) && p.data[p.index] == ',' {
			p.index = skipJSONSpace(p.data, p.index+1)
		}
	}
	p.index++
	out.WriteByte('}')
	return false
}

// array writes each element until a hidden member forces a direct decode.
func (p *jsonExactParser) array(elem reflect.Type, out *bytes.Buffer) bool {
	p.index++
	out.WriteByte('[')
	p.index = skipJSONSpace(p.data, p.index)
	first := true
	for p.index < len(p.data) && p.data[p.index] != ']' {
		if !first {
			out.WriteByte(',')
		}
		first = false
		if p.value(elem, out) {
			return true
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index < len(p.data) && p.data[p.index] == ',' {
			p.index = skipJSONSpace(p.data, p.index+1)
		}
	}
	p.index++
	out.WriteByte(']')
	return false
}

// scanKey expects validated JSON at a string start; it consumes the string and reports escapes.
func (p *jsonExactParser) scanKey() ([]byte, bool) {
	start := p.index
	p.index++
	escaped := false
	for p.index < len(p.data) {
		switch p.data[p.index] {
		case '"':
			p.index++
			return p.data[start:p.index], escaped
		case '\\':
			escaped = true
			p.index += 2
		default:
			p.index++
		}
	}
	return p.data[start:p.index], escaped
}

// copyRawValue consumes and retains one value without inspecting its target type.
func (p *jsonExactParser) copyRawValue(out *bytes.Buffer) {
	start := p.index
	p.discardRawValue()
	out.Write(p.data[start:p.index])
}

// discardRawValue consumes one value without retaining it.
func (p *jsonExactParser) discardRawValue() {
	if p.rawEnd != 0 && p.index == p.rawStart {
		p.index = p.rawEnd
		return
	}
	p.index = skipJSONValueEnd(p.data, p.index)
}

// jsonFieldByKey uses the parser escape flag to avoid rescanning raw keys.
func jsonFieldByKey(fields map[string]*jsonFieldCandidate, rawKey []byte,
	escaped bool) (*jsonFieldCandidate, bool) {
	field, exists := fields[jsonMemberName(rawKey, escaped)]
	return field, exists
}

// jsonMemberName returns a transient lookup key. Never retain it past binding.
func jsonMemberName(rawKey []byte, escaped bool) string {
	if !escaped {
		return unsafeBytesString(rawKey[1 : len(rawKey)-1])
	}
	var name string
	_ = json.Unmarshal(rawKey, &name)
	return name
}
