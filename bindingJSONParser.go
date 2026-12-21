// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"unicode/utf8"
	"unsafe"
)

// This file holds the exact JSON parser: validation, scalar decoding and member filtering.

// unsafeBytesString returns a transient string view over b for lookups and
// parsing inputs. The result must not be retained or stored: the caller only
// uses it as a map key or as a strconv argument, so the body buffer may be
// recycled immediately afterward.
func unsafeBytesString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// jsonExactParser advances one index through JSON. Filtering callers supply
// validated input; validation mode also tracks syntax depth and exact-field changes.
type jsonExactParser struct {
	// data holds the JSON input.
	data []byte
	// index is the next unread input position.
	index int
	// changed means a rewrite is needed and json.Valid checked the whole input.
	changed bool
	// direct records that a member is hidden from the standard decoder and must
	// be written by the identity decoder instead.
	direct bool
	// depth bounds recursive container validation.
	depth int
	// lastString owns the last unescaped value. Consecutive equal strings
	// in a batch can share it without retaining the request body.
	lastString string
	// Count discarded bytes for sizing the rewrite. Cache the largest
	// raw span, kept or discarded, so the writer can skip rescanning it.
	discardBytes int
	// rawStart marks the start of the largest cached raw JSON span.
	rawStart int
	// rawEnd marks the first byte after the largest cached raw JSON span.
	rawEnd int
}

// maxJSONNestingDepth bounds recursive descent through JSON containers.
const maxJSONNestingDepth = 10000

// scanValidKey validates a JSON object key and returns its quoted bytes and escape state.
func (p *jsonExactParser) scanValidKey() (rawKey []byte, escaped, valid bool) {
	keyStart := p.index
	valid, escaped = p.validString()
	rawKey = p.data[keyStart:p.index]
	return
}

// decodeFlatObject binds one planned object. Duplicate fields and unsupported
// shapes restart the whole argument through the general exact decoder. A
// 64-bit mask suffices because compileObjectPlan caps each record at 64 fields.
func (p *jsonExactParser) decodeFlatObject(plan *flatExactPlan, result reflect.Value) bool {
	if p.index >= len(p.data) || p.data[p.index] != '{' || !p.enterContainer() {
		return false
	}
	defer func() { p.depth-- }()
	p.index++
	p.index = skipJSONSpace(p.data, p.index)
	if p.index < len(p.data) && p.data[p.index] == '}' {
		p.index++
		return true
	}
	var seen uint64
	for {
		rawKey, escaped, ok := p.scanValidKey()
		if !ok {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) || p.data[p.index] != ':' {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index+1)
		if p.index == len(p.data) {
			return false
		}

		var fieldIndex int
		var exists bool
		if escaped {
			var name string
			_ = json.Unmarshal(rawKey, &name)
			fieldIndex, exists = plan.byName[name]
		} else {
			raw := rawKey[1 : len(rawKey)-1]
			if !utf8.Valid(raw) {
				return false
			}
			// The key is only a lookup input and is never retained. Use a zero-copy
			// temporary string to avoid allocating string(raw) for every field. The
			// view must not escape this map lookup.
			fieldIndex, exists = plan.byName[unsafeBytesString(raw)]
		}
		if !exists {
			if !p.validRawValue() {
				return false
			}
		} else {
			bit := uint64(1) << fieldIndex
			if seen&bit != 0 {
				return false
			}
			seen |= bit
			field := plan.fields[fieldIndex]
			dst := result.Field(fieldIndex)
			switch {
			case field.child == nil:
				if !p.decodeFlatScalar(field.typ, dst) {
					return false
				}
			case field.typ.Kind() == reflect.Slice:
				if !p.decodeRecordList(field.child, dst) {
					return false
				}
			case !p.decodeFlatObject(field.child, dst):
				return false
			}
		}

		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) {
			return false
		}
		switch p.data[p.index] {
		case '}':
			p.index++
			return true
		case ',':
			p.index = skipJSONSpace(p.data, p.index+1)
		default:
			return false
		}
	}
}

// decodeRecordList fills a fresh slice of scalar records. Leave preexisting
// slices (duplicate argument keys), nulls and mismatches to encoding/json so
// element reuse and merge semantics stay identical. Never pool handler data.
func (p *jsonExactParser) decodeRecordList(plan *flatExactPlan, dst reflect.Value) bool {
	if !dst.IsNil() || p.data[p.index] != '[' || !p.enterContainer() {
		return false
	}
	defer func() { p.depth-- }()
	p.index = skipJSONSpace(p.data, p.index+1)
	if p.index < len(p.data) && p.data[p.index] == ']' {
		dst.Set(reflect.MakeSlice(dst.Type(), 0, 0))
		p.index++
		return true
	}
	for p.index < len(p.data) && p.data[p.index] == '{' {
		n := dst.Len()
		if n == dst.Cap() {
			if n == 0 {
				dst.Grow(recordCapacityHint(p.data[p.index:], plan.typ.Size()))
			} else {
				dst.Grow(1)
			}
		}
		dst.SetLen(n + 1)
		if !p.decodeFlatObject(plan, dst.Index(n)) {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) {
			return false
		}
		switch p.data[p.index] {
		case ']':
			p.index++
			return true
		case ',':
			p.index = skipJSONSpace(p.data, p.index+1)
		default:
			return false
		}
	}
	return false
}

// recordCapacityHint estimates scalar records up to the first closing bracket.
// Braces in strings can skew the estimate, so bound both the scan and the
// speculative reservation. The parser still validates every element.
func recordCapacityHint(data []byte, size uintptr) int {
	const budget = 128 << 10
	if size == 0 || size > budget {
		return 1
	}
	data = data[:min(len(data), budget)]
	if end := bytes.IndexByte(data, ']'); end >= 0 {
		data = data[:end]
	}
	return min(bytes.Count(data, []byte{'{'}), budget/int(size))
}

// decodeFlatScalar decodes a directly supported scalar; a null literal is
// validated and leaves dst holding whatever it already held, matching encoding/json.
func (p *jsonExactParser) decodeFlatScalar(t reflect.Type, dst reflect.Value) bool {
	if p.index == len(p.data) {
		return false
	}
	if p.data[p.index] == 'n' {
		return p.validLiteral("null")
	}
	switch kind := t.Kind(); kind {
	case reflect.String:
		start := p.index
		valid, escaped := p.validString()
		if !valid {
			return false
		}
		raw := p.data[start:p.index]
		if !escaped && utf8.Valid(raw[1:len(raw)-1]) {
			// Never let a string view into a pooled buffer escape to the handler.
			value := raw[1 : len(raw)-1]
			if p.lastString != string(value) {
				p.lastString = string(value)
			}
			dst.SetString(p.lastString)
			return true
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return false
		}
		dst.SetString(value)
		return true
	case reflect.Bool:
		if p.validLiteral("true") {
			dst.SetBool(true)
			return true
		}
		if p.validLiteral("false") {
			dst.SetBool(false)
			return true
		}
		return false
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		start := p.index
		if !p.validNumber() {
			return false
		}
		// The number is temporary input to strconv and is not retained, so it can be
		// converted without copying to avoid allocating a string per numeric field.
		number := unsafeBytesString(p.data[start:p.index])
		switch kind {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			value, err := strconv.ParseInt(number, 10, t.Bits())
			if err != nil {
				return false
			}
			dst.SetInt(value)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			value, err := strconv.ParseUint(number, 10, t.Bits())
			if err != nil {
				return false
			}
			dst.SetUint(value)
		default:
			value, err := strconv.ParseFloat(number, t.Bits())
			if err != nil {
				return false
			}
			dst.SetFloat(value)
		}
		return true
	default:
		return false
	}
}

// For small inputs, rewriting at the first mismatch is cheaper than a
// complete second walk. Above this size, avoid speculative large buffers.
const jsonRewriteThreshold = 4 << 10

// validValue scans typed members for changes. A false result can mean
// invalid JSON, a small rewrite, or a field requiring identity decoding.
func (p *jsonExactParser) validValue(t reflect.Type) bool {
	if p.index == len(p.data) {
		return false
	}
	// Only objects and arrays can contain keys. Primitive tokens need
	// no type inspection, including when the requested shape mismatches.
	if t == nil || (p.data[p.index] != '{' && p.data[p.index] != '[') {
		return p.validRawValue()
	}
	t, ok := derefType(t)
	if !ok || hasCustomJSONDecoder(t) {
		return p.validRawValue()
	}
	switch t.Kind() {
	case reflect.Struct:
		if p.data[p.index] != '{' {
			return p.validRawValue()
		}
		return p.validObject(jsonFieldSetOf(t), nil)
	case reflect.Map:
		if p.data[p.index] != '{' {
			return p.validRawValue()
		}
		return p.validObject(nil, t.Elem())
	case reflect.Array, reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 || p.data[p.index] != '[' {
			return p.validRawValue()
		}
		return p.validArray(t.Elem())
	default:
		return p.validRawValue()
	}
}

// validRawValue validates one arbitrary JSON value without applying field types.
func (p *jsonExactParser) validRawValue() bool {
	if p.index >= len(p.data) {
		return false
	}
	if p.changed {
		start := p.index
		p.index = skipJSONValueEnd(p.data, start)
		if p.index-start > p.rawEnd-p.rawStart {
			p.rawStart, p.rawEnd = start, p.index
		}
		return true
	}
	switch p.data[p.index] {
	case '"':
		valid, _ := p.validString()
		return valid
	case '{':
		return p.validObject(nil, nil)
	case '[':
		return p.validArray(nil)
	case 't':
		return p.validLiteral("true")
	case 'f':
		return p.validLiteral("false")
	case 'n':
		return p.validLiteral("null")
	default:
		return p.validNumber()
	}
}

// validObject validates one object and balances its nesting-depth charge.
func (p *jsonExactParser) validObject(fields *jsonFieldSet, mapElem reflect.Type) bool {
	if !p.enterContainer() {
		return false
	}
	valid := p.scanValidObject(fields, mapElem)
	p.depth--
	return valid
}

// scanValidObject checks exact struct fields or a common map element type.
// With both arguments nil, only the JSON syntax is checked.
func (p *jsonExactParser) scanValidObject(fields *jsonFieldSet, mapElem reflect.Type) bool {
	p.index++
	p.index = skipJSONSpace(p.data, p.index)
	if p.index < len(p.data) && p.data[p.index] == '}' {
		p.index++
		return true
	}
	for {
		rawKey, escaped, ok := p.scanValidKey()
		if !ok {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) || p.data[p.index] != ':' {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index+1)

		fieldType := mapElem
		if fields != nil {
			name := jsonMemberName(rawKey, escaped)
			field, found := fields.exact[name]
			// A rewrite already drops all unknown members. Until then, guard
			// against encoding/json binding a non-exact name to a real field.
			if (found && field.rewrite) || (!found && !p.changed && fields.matchesFolded(name)) {
				if !p.changed {
					if !json.Valid(p.data) {
						return false
					}
					p.changed = true
				}
				if len(p.data) <= jsonRewriteThreshold || (found && field.direct) {
					p.direct = found && field.direct
					return false
				}
			}
			if found {
				fieldType = field.typ
			}
		}
		start := p.index
		if !p.validValue(fieldType) {
			return false
		}
		if fields != nil && fieldType == nil && p.changed {
			p.discardBytes += p.index - start
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) {
			return false
		}
		switch p.data[p.index] {
		case '}':
			p.index++
			return true
		case ',':
			p.index = skipJSONSpace(p.data, p.index+1)
		default:
			return false
		}
	}
}

// validArray validates one array and balances its nesting-depth charge.
func (p *jsonExactParser) validArray(elem reflect.Type) bool {
	if !p.enterContainer() {
		return false
	}
	valid := p.scanValidArray(elem)
	p.depth--
	return valid
}

// scanValidArray scans array elements after the opening bracket using elem as their type.
func (p *jsonExactParser) scanValidArray(elem reflect.Type) bool {
	p.index++
	p.index = skipJSONSpace(p.data, p.index)
	if p.index < len(p.data) && p.data[p.index] == ']' {
		p.index++
		return true
	}
	for {
		if !p.validValue(elem) {
			return false
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index == len(p.data) {
			return false
		}
		switch p.data[p.index] {
		case ']':
			p.index++
			return true
		case ',':
			p.index = skipJSONSpace(p.data, p.index+1)
		default:
			return false
		}
	}
}

// enterContainer charges one nesting level and rejects input beyond the depth limit.
func (p *jsonExactParser) enterContainer() bool {
	p.depth++
	if p.depth > maxJSONNestingDepth {
		p.depth--
		return false
	}
	return true
}

// validString validates the JSON string at the cursor and reports whether it contains escapes.
func (p *jsonExactParser) validString() (bool, bool) {
	if p.index == len(p.data) || p.data[p.index] != '"' {
		return false, false
	}
	p.index++
	escaped := false
	for p.index < len(p.data) {
		switch current := p.data[p.index]; current {
		case '"':
			p.index++
			return true, escaped
		case '\\':
			escaped = true
			p.index++
			if p.index == len(p.data) {
				return false, escaped
			}
			switch p.data[p.index] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				p.index++
			case 'u':
				p.index++
				for range 4 {
					if p.index == len(p.data) || !isJSONHexDigit(p.data[p.index]) {
						return false, escaped
					}
					p.index++
				}
			default:
				return false, escaped
			}
		default:
			if current < 0x20 {
				return false, escaped
			}
			p.index++
		}
	}
	return false, escaped
}

// isJSONHexDigit reports whether value is one hexadecimal digit accepted in a JSON escape.
func isJSONHexDigit(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}

// validLiteral consumes literal only when the input matches every byte.
func (p *jsonExactParser) validLiteral(literal string) bool {
	if len(p.data)-p.index < len(literal) {
		return false
	}
	for i := range len(literal) {
		if p.data[p.index+i] != literal[i] {
			return false
		}
	}
	p.index += len(literal)
	return true
}

// validNumber consumes the JSON number grammar, including fractions and exponents.
func (p *jsonExactParser) validNumber() bool {
	if p.data[p.index] == '-' {
		p.index++
		if p.index == len(p.data) {
			return false
		}
	}
	switch p.data[p.index] {
	case '0':
		p.index++
	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		for p.index < len(p.data) && p.data[p.index] >= '0' && p.data[p.index] <= '9' {
			p.index++
		}
	default:
		return false
	}
	if p.index < len(p.data) && p.data[p.index] == '.' {
		p.index++
		start := p.index
		for p.index < len(p.data) && p.data[p.index] >= '0' && p.data[p.index] <= '9' {
			p.index++
		}
		if p.index == start {
			return false
		}
	}
	if p.index < len(p.data) && (p.data[p.index] == 'e' || p.data[p.index] == 'E') {
		p.index++
		if p.index < len(p.data) && (p.data[p.index] == '+' || p.data[p.index] == '-') {
			p.index++
		}
		start := p.index
		for p.index < len(p.data) && p.data[p.index] >= '0' && p.data[p.index] <= '9' {
			p.index++
		}
		if p.index == start {
			return false
		}
	}
	return true
}
