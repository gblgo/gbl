// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// filterJSONExactForType validates data and applies exact-field filtering for
// struct targets. It leaves types with a custom JSON decoder untouched because
// that decoder owns key matching and unknown-field behavior.
func filterJSONExactForType(t reflect.Type, data []byte) ([]byte, bool) {
	terminal, ok := derefType(t)
	if ok && !hasCustomJSONDecoder(terminal) {
		parser := jsonExactParser{data: data, index: skipJSONSpace(data, 0)}
		parser.validValue(terminal)
		if parser.changed && json.Valid(data) {
			// The identity decoder reads the original, validated input. If the
			// first mismatch already requires it, skip the entire rewrite pass.
			if parser.direct {
				return data, true
			}
			return filterExactJSONValue(data, terminal, parser.discardStart)
		}
	}
	return data, false
}

// filterExactJSONValue rewrites an already validated value in O(N) time. Known
// containers recurse directly instead of being skipped and then scanned again;
// scalar, custom-decoder and shape-mismatched values are copied once into one
// shared buffer. Every exact member occurrence retains its order, so the
// standard decoder still reports a type error in an earlier duplicate even when
// a later duplicate has a valid value. A hidden field anywhere in the tree
// stops the rewrite and selects the identity decoder on the original input.
func filterExactJSONValue(data []byte, t reflect.Type, discardStart int) ([]byte, bool) {
	t, ok := derefType(t)
	if !ok || hasCustomJSONDecoder(t) {
		return data, false
	}
	parser := jsonExactParser{data: data}
	parser.index = skipJSONSpace(data, 0)
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		if parser.index == len(data) || data[parser.index] != '{' {
			return data, false
		}
	case reflect.Array, reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 ||
			parser.index == len(data) ||
			data[parser.index] != '[' {
			return data, false
		}
	default:
		return data, false
	}

	capacity := len(data)
	if discardStart != 0 && capacity > 4<<10 {
		parser.discardStart = discardStart
		parser.discardEnd = skipJSONValueEnd(data, discardStart)
		capacity -= parser.discardEnd - discardStart
	}
	var out bytes.Buffer
	out.Grow(capacity)
	if parser.value(t, &out) {
		return data, true
	}
	return out.Bytes(), false
}

// value writes one filtered value. It returns true only when a hidden member
// requires the identity decoder and the caller must discard the partial output.
func (p *jsonExactParser) value(t reflect.Type, out *bytes.Buffer) bool {
	if p.index == len(p.data) || t == nil {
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
	end := skipJSONValueEnd(p.data, p.index)
	out.Write(p.data[p.index:end])
	p.index = end
}

// discardRawValue consumes one value without retaining it.
func (p *jsonExactParser) discardRawValue() {
	if p.discardEnd != 0 && p.index == p.discardStart {
		p.index = p.discardEnd
		return
	}
	p.index = skipJSONValueEnd(p.data, p.index)
}

// jsonFieldByKey uses the parser escape flag to avoid rescanning raw keys.
func jsonFieldByKey(fields map[string]*jsonFieldCandidate, rawKey []byte,
	escaped bool) (*jsonFieldCandidate, bool) {
	if !escaped {
		field, exists := fields[string(rawKey[1:len(rawKey)-1])]
		return field, exists
	}
	var name string
	_ = json.Unmarshal(rawKey, &name)
	field, exists := fields[name]
	return field, exists
}
