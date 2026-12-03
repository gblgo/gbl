// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"unicode/utf8"
	"unsafe"
)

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

// This file holds JSON field selection and exact struct decoding.

// maxPooledJSONFieldKeys bounds retained multi-parameter JSON field maps.
const maxPooledJSONFieldKeys = 64

// maxJSONDuplicateValues bounds repeated selected members so a small body cannot
// force unbounded RawMessage retention and sequential unmarshaling.
const maxJSONDuplicateValues = 1024

// errJSONDuplicateLimit reports retention of too many values for one JSON key.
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
		clear(fields.duplicates)
		fields.duplicates = nil
	}
	if !fields.large {
		jsonFieldsPool.Put(fields)
	}
}

// Small parameter lists are faster to scan directly; larger lists use the
// startup-built map to avoid request-time O(parameters × fields) work.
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
	if index+4 <= len(body) && bytes.Equal(body[index:index+4], []byte("null")) &&
		skipJSONSpace(body, index+4) == len(body) {
		return nil, errMultipleRequire
	}
	if index == len(body) || body[index] != '{' {
		if !json.Valid(body) {
			return nil, invalidJSONBodyError(body)
		}
		return nil, errors.New("invalid JSON body: expected an object")
	}

	// The root object is validated here; nested values use the same bounded parser
	// as exact filtering so malformed input never reaches the unchecked skipper.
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

// skipJSONSpace returns the first non-whitespace position at or after index.
func skipJSONSpace(body []byte, index int) int {
	for index < len(body) {
		switch body[index] {
		case ' ', '\t', '\r', '\n':
			index++
		default:
			return index
		}
	}
	return index
}

// scanJSONStringEnd returns the position after a valid JSON string.
// Precondition: body[index] opens a string that is guaranteed to terminate,
// because callers only reach this scanner after the bounded validator has
// accepted the value (see decodeJSONFieldsIntoState and
// jsonValidAndNeedsExactFilter). The loop therefore omits a length check per
// byte; passing unvalidated input is out of contract, not handled.
func scanJSONStringEnd(body []byte, index int) int {
	index++
	for body[index] != '"' {
		if body[index] == '\\' {
			index++
		}
		index++
	}
	return index + 1
}

// skipJSONValueEnd returns the end of one already validated JSON value.
func skipJSONValueEnd(body []byte, index int) int {
	switch body[index] {
	case '"':
		return scanJSONStringEnd(body, index)
	case '{', '[':
		depth := 0
		for index < len(body) {
			switch body[index] {
			case '"':
				index = scanJSONStringEnd(body, index)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return index + 1
				}
			}
			index++
		}
		return index
	default:
		for index < len(body) {
			switch body[index] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return index
			}
			index++
		}
		return index
	}
}

// decodeJSON unmarshals data into a fresh value of type t and returns the
// populated value (not a pointer to it).
func decodeJSON(t reflect.Type, data []byte) (reflect.Value, error) {
	if t == nil {
		return reflect.Value{}, errors.New("nil JSON target type")
	}
	result := reflect.New(t)
	if err := json.Unmarshal(data, result.Interface()); err != nil {
		return reflect.Value{}, err
	}
	return result.Elem(), nil
}

// flatExactField describes one scalar field supported by the flat exact decoder.
type flatExactField struct {
	// name is the exact JSON member name accepted for the field.
	name string
	// index is the direct field path from the containing struct.
	index []int
	// typ is the scalar field type used during decoding.
	typ reflect.Type
}

// flatExactPlan describes whether and how a struct can use flat exact decoding.
type flatExactPlan struct {
	// typ is the struct type decoded by this plan.
	typ reflect.Type
	// fields lists supported fields in declaration order.
	fields []flatExactField
	// byName maps each exact member name to its index in fields.
	byName map[string]int
	// ok reports whether the struct supports the flat exact fast path.
	ok bool
}

// flatExactPlanCache stores flat exact decoding plans by struct type.
var flatExactPlanCache sync.Map

// flatExactPlanOf returns the cached flat exact decoding plan for t.
func flatExactPlanOf(t reflect.Type) *flatExactPlan {
	if cached, ok := flatExactPlanCache.Load(t); ok {
		return cached.(*flatExactPlan)
	}
	plan := computeFlatExactPlan(t)
	actual, _ := flatExactPlanCache.LoadOrStore(t, plan)
	return actual.(*flatExactPlan)
}

// computeFlatExactPlan determines whether t consists only of directly supported
// scalar fields and builds its flat exact decoding plan.
func computeFlatExactPlan(t reflect.Type) *flatExactPlan {
	plan := &flatExactPlan{typ: t}
	if t == nil || t.Kind() != reflect.Struct || t.NumField() > 64 {
		return plan
	}
	plan.fields = make([]flatExactField, 0, t.NumField())
	plan.byName = make(map[string]int, t.NumField())
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() || field.Anonymous {
			return &flatExactPlan{typ: t}
		}
		tag := parseJSONTag(field)
		if tag.ignored || tag.stringOption {
			return &flatExactPlan{typ: t}
		}
		if hasCustomJSONDecoder(field.Type) ||
			reflect.PointerTo(field.Type).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
			return &flatExactPlan{typ: t}
		}
		if field.Type == reflect.TypeFor[json.Number]() {
			return &flatExactPlan{typ: t}
		}
		switch field.Type.Kind() {
		case reflect.Bool, reflect.String,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
		default:
			return &flatExactPlan{typ: t}
		}
		name := tag.name
		if _, exists := plan.byName[name]; exists {
			return &flatExactPlan{typ: t}
		}
		plan.byName[name] = len(plan.fields)
		plan.fields = append(plan.fields, flatExactField{name: name, index: []int{i}, typ: field.Type})
	}
	plan.ok = true
	return plan
}

// decodeJSONExactStruct applies exact member names from the binding subsystem to a
// lone business parameter, including structs nested in top-level containers.
// Valid values are filtered recursively before the standard decoder runs,
// preserving its pointer, slice, map, optional-field and UnmarshalTypeError
// behavior. Types with their own JSON decoder keep ownership of their
// representation.
func decodeJSONExactStruct(t reflect.Type, data []byte) (reflect.Value, error) {
	if t == nil {
		return reflect.Value{}, errors.New("nil JSON target type")
	}
	if plan := flatExactPlanOf(t); plan.ok {
		if value, ok := decodeFlatJSONExact(plan, data); ok {
			return value, nil
		}
	}
	data = filterJSONExactForType(t, data)
	result := reflect.New(t)
	if err := json.Unmarshal(data, result.Interface()); err != nil {
		return reflect.Value{}, err
	}
	return result.Elem(), nil
}

// decodeFlatJSONExact decodes a supported flat struct and reports false for standard fallback.
func decodeFlatJSONExact(plan *flatExactPlan, data []byte) (reflect.Value, bool) {
	result := reflect.New(plan.typ).Elem()
	parser := jsonExactParser{data: data}
	parser.index = skipJSONSpace(data, 0)
	if parser.index == len(data) || data[parser.index] != '{' ||
		!parser.decodeFlatObject(plan, result) {
		return reflect.Value{}, false
	}
	parser.index = skipJSONSpace(data, parser.index)
	if parser.index != len(data) {
		return reflect.Value{}, false
	}
	return result, true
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

// scanValidKey validates a JSON object key and returns its quoted bytes and escape state.
func (p *jsonExactParser) scanValidKey() (rawKey []byte, escaped, valid bool) {
	keyStart := p.index
	valid, escaped = p.validString()
	rawKey = p.data[keyStart:p.index]
	return
}

// decodeFlatScalar decodes a directly supported scalar; null leaves dst zeroed.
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

// filterJSONExactForType validates data and removes case-mismatched struct members when needed.
func filterJSONExactForType(t reflect.Type, data []byte) []byte {
	terminal, ok := derefType(t)
	if ok && !hasCustomJSONDecoder(terminal) {
		valid, needsFilter := jsonValidAndNeedsExactFilter(data, terminal)
		if needsFilter && (valid || json.Valid(data)) {
			data = filterExactJSONValue(data, terminal)
		}
	}
	return data
}

// decodeJSONSequence applies duplicate members in order to one target, matching
// encoding/json merge behavior and retaining errors from earlier occurrences.
func decodeJSONSequence(
	t reflect.Type, values []json.RawMessage, exact bool,
) (reflect.Value, error) {
	if t == nil {
		return reflect.Value{}, errors.New("nil JSON target type")
	}
	result := reflect.New(t)
	for _, raw := range values {
		data := raw
		if exact {
			data = filterJSONExactForType(t, data)
		}
		if err := json.Unmarshal(data, result.Interface()); err != nil {
			return reflect.Value{}, err
		}
	}
	return result.Elem(), nil
}

// hasCustomJSONDecoder reports whether t owns its JSON representation.
func hasCustomJSONDecoder(t reflect.Type) bool {
	return t.Implements(jsonUnmarshalerType) || reflect.PointerTo(t).Implements(jsonUnmarshalerType)
}

// jsonValidAndNeedsExactFilter validates one JSON value while checking whether
// exact-field filtering would change it. A detected change stops the scan early;
// callers then use json.Valid before filtering. Invalid input without a detected
// change is left to json.Unmarshal for the standard syntax error type and position.
func jsonValidAndNeedsExactFilter(data []byte, t reflect.Type) (bool, bool) {
	parser := jsonExactParser{data: data}
	parser.index = skipJSONSpace(data, 0)
	if !parser.validValue(t) {
		return false, parser.changed
	}
	parser.index = skipJSONSpace(data, parser.index)
	return parser.index == len(data), parser.changed
}

// maxJSONNestingDepth bounds recursive descent through JSON containers.
const maxJSONNestingDepth = 10000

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
func (p *jsonExactParser) validObject(t reflect.Type, fields map[string]reflect.Type,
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
func (p *jsonExactParser) scanValidObject(t reflect.Type, fields map[string]reflect.Type,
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
			fieldType, exists = jsonFieldTypeByKey(fields, rawKey, escaped)
		} else if typedValues {
			fieldType = t.Elem()
		}
		if filterMembers && !exists {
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

// filterExactJSONValue rewrites an already validated value in O(N) time. Known
// containers recurse directly instead of being skipped and then scanned again;
// scalar, custom-decoder and shape-mismatched values are copied once into one
// shared buffer. Every exact member occurrence retains its order, so the
// standard decoder still reports a type error in an earlier duplicate even when
// a later duplicate has a valid value.
func filterExactJSONValue(data []byte, t reflect.Type) []byte {
	t, ok := derefType(t)
	if !ok || hasCustomJSONDecoder(t) {
		return data
	}
	parser := jsonExactParser{data: data}
	parser.index = skipJSONSpace(data, 0)
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		if parser.index == len(data) || data[parser.index] != '{' {
			return data
		}
	case reflect.Array, reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 ||
			parser.index == len(data) ||
			data[parser.index] != '[' {
			return data
		}
	default:
		return data
	}

	var out bytes.Buffer
	out.Grow(len(data))
	parser.value(t, &out)
	return out.Bytes()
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
	// depth bounds recursive container validation.
	depth int
}

// parse consumes one value and its trailing JSON whitespace.
func (p *jsonExactParser) parse(t reflect.Type, out *bytes.Buffer) bool {
	p.index = skipJSONSpace(p.data, 0)
	changed := p.value(t, out)
	p.index = skipJSONSpace(p.data, p.index)
	return changed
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
	fields map[string]reflect.Type,
	filterMembers bool,
	out *bytes.Buffer,
) bool {
	p.index++
	if out != nil {
		out.WriteByte('{')
	}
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
			fieldType, exists = jsonFieldTypeByKey(fields, rawKey, escaped)
		} else {
			fieldType = t.Elem()
		}
		if !exists {
			changed = true
			p.discardRawValue()
			if out == nil {
				return true
			}
		} else {
			if out != nil {
				if !first {
					out.WriteByte(',')
				}
				out.Write(rawKey)
				out.WriteByte(':')
			}
			if p.value(fieldType, out) {
				changed = true
			}
			if out == nil && changed {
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
	if out != nil {
		out.WriteByte('}')
	}
	return changed
}

// array consumes an array and recursively handles each element.
func (p *jsonExactParser) array(elem reflect.Type, out *bytes.Buffer) bool {
	p.index++
	if out != nil {
		out.WriteByte('[')
	}
	p.index = skipJSONSpace(p.data, p.index)
	first := true
	changed := false
	for p.index < len(p.data) && p.data[p.index] != ']' {
		if out != nil {
			if !first {
				out.WriteByte(',')
			}
			first = false
		}
		if p.value(elem, out) {
			changed = true
		}
		if out == nil && changed {
			return true
		}
		p.index = skipJSONSpace(p.data, p.index)
		if p.index < len(p.data) && p.data[p.index] == ',' {
			p.index = skipJSONSpace(p.data, p.index+1)
		}
	}
	p.index++
	if out != nil {
		out.WriteByte(']')
	}
	return changed
}

// scanKey consumes one JSON string and reports whether it contains an escape.
// Validated input always has a closing quote; the fallback retains the consumed
// prefix defensively when this helper receives an unterminated string.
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
	if out != nil {
		out.Write(p.data[p.index:end])
	}
	p.index = end
}

// discardRawValue consumes one value without retaining it.
func (p *jsonExactParser) discardRawValue() {
	p.index = skipJSONValueEnd(p.data, p.index)
}

// jsonFieldTypeByKey uses the parser escape flag to avoid rescanning raw keys.
func jsonFieldTypeByKey(fields map[string]reflect.Type, rawKey []byte,
	escaped bool) (reflect.Type, bool) {
	if !escaped {
		fieldType, exists := fields[string(rawKey[1:len(rawKey)-1])]
		return fieldType, exists
	}
	var name string
	_ = json.Unmarshal(rawKey, &name)
	fieldType, exists := fields[name]
	return fieldType, exists
}
