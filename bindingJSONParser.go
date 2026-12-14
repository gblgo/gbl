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
	// changed records exact-field differences during validation.
	changed bool
	// direct records that a member is hidden from the standard decoder and must
	// be written by the identity decoder instead.
	direct bool
	// depth bounds recursive container validation.
	depth int
	// discardStart and discardEnd reuse the unknown value scan when sizing filtered output.
	discardStart int
	discardEnd   int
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

// decodeFlatObject decodes one flat object into result within the parser nesting budget.
func (p *jsonExactParser) decodeFlatObject(plan *flatExactPlan, result reflect.Value) bool {
	if !p.enterContainer() {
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
			if !p.decodeFlatScalar(field.typ, result.FieldByIndex(field.index)) {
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
			// Unescaped valid bytes can be copied directly into the target string.
			// The copy is required because the result outlives the request body buffer,
			// which is later returned to the pool and overwritten. An unsafe.String alias
			// would therefore be invalid. This still avoids json.Unmarshal interface
			// boxing and reflection, leaving one ownership copy per string field.
			dst.SetString(string(raw[1 : len(raw)-1]))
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

// filterJSONExactForType validates data and applies exact-field filtering for
// struct targets. It leaves types with a custom JSON decoder untouched because
// that decoder owns key matching and unknown-field behavior.
func filterJSONExactForType(t reflect.Type, data []byte) ([]byte, bool) {
	terminal, ok := derefType(t)
	if ok && !hasCustomJSONDecoder(terminal) {
		parser := jsonExactParser{data: data, index: skipJSONSpace(data, 0)}
		parser.validValue(terminal)
		if parser.changed && json.Valid(data) {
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
// a later duplicate has a valid value.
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
	parser.value(t, &out)
	return out.Bytes(), parser.direct
}

// validValue validates one typed value and marks members that exact filtering would remove.
func (p *jsonExactParser) validValue(t reflect.Type) bool {
	if p.index == len(p.data) {
		return false
	}
	if t == nil {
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
		return p.validObject(t, jsonStructFieldsOf(t), true, true)
	case reflect.Map:
		if p.data[p.index] != '{' {
			return p.validRawValue()
		}
		return p.validObject(t, nil, false, true)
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
	switch p.data[p.index] {
	case '"':
		valid, _ := p.validString()
		return valid
	case '{':
		return p.validObject(nil, nil, false, false)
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
func (p *jsonExactParser) validObject(t reflect.Type, fields map[string]*jsonFieldCandidate,
	filterMembers, typedValues bool) bool {
	if !p.enterContainer() {
		return false
	}
	valid := p.scanValidObject(t, fields, filterMembers, typedValues)
	p.depth--
	return valid
}

// scanValidObject scans object members after the opening brace, applying
// optional filtering and value types.
func (p *jsonExactParser) scanValidObject(t reflect.Type, fields map[string]*jsonFieldCandidate,
	filterMembers, typedValues bool) bool {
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

		var fieldType reflect.Type
		exists := true
		if filterMembers {
			field, found := jsonFieldByKey(fields, rawKey, escaped)
			exists = found
			if found {
				if field.rewrite {
					p.changed = true
					return false
				}
				fieldType = field.typ
			}
		} else if typedValues {
			fieldType = t.Elem()
		}
		if filterMembers && !exists {
			p.discardStart = p.index
			p.changed = true
			return false
		}
		if !p.validValue(fieldType) {
			return false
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

// value consumes one value, recursing directly into matching known containers.
// Scalar, custom-decoder and shape-mismatched values are retained verbatim.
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
// member while recursively handling its values.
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
	changed := false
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
				fieldType = field.typ
				if field.rewrite {
					rawKey = field.jsonKey
					changed = true
					p.direct = p.direct || field.direct
				}
			}
		} else {
			fieldType = t.Elem()
		}
		if !exists {
			changed = true
			p.discardRawValue()
		} else {
			if !first {
				out.WriteByte(',')
			}
			out.Write(rawKey)
			out.WriteByte(':')
			if p.value(fieldType, out) {
				changed = true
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
	return changed
}

// array consumes an array and recursively handles each element.
func (p *jsonExactParser) array(elem reflect.Type, out *bytes.Buffer) bool {
	p.index++
	out.WriteByte('[')
	p.index = skipJSONSpace(p.data, p.index)
	first := true
	changed := false
	for p.index < len(p.data) && p.data[p.index] != ']' {
		if !first {
			out.WriteByte(',')
		}
		first = false
		if p.value(elem, out) {
			changed = true
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index < len(p.data) && p.data[p.index] == ',' {
			p.index = skipJSONSpace(p.data, p.index+1)
		}
	}
	p.index++
	out.WriteByte(']')
	return changed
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
