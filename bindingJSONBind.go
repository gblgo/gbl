// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// This file holds JSON binding entry points and the identity decoder for hidden members.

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

// unmarshalJSONExact decodes data into dst using the framework's exact-field
// rules. It filters or rewrites keys before standard decoding when possible;
// fields hidden by encoding/json's embedding/conflict rules use the identity
// decoder. A custom json.Unmarshaler remains responsible for its own semantics.
func unmarshalJSONExact(data []byte, dst reflect.Value) error {
	filtered, direct := filterJSONExactForType(dst.Type(), data)
	if !direct {
		return json.Unmarshal(filtered, dst.Addr().Interface())
	}
	// A standard-library-hidden field cannot be reached by rewriting its key.
	parser := jsonExactParser{data: data}
	decoder := jsonIdentityDecoder{jsonExactParser: parser}
	decoder.index = skipJSONSpace(data, 0)
	if err := decoder.valueInto(dst, false); err != nil {
		return err
	}
	return decoder.saved
}

// jsonIdentityDecoder traverses validated JSON while preserving standard error continuation rules.
type jsonIdentityDecoder struct {
	// jsonExactParser tracks the input and cursor used for identity decoding.
	jsonExactParser
	// saved retains the first recoverable error until traversal ends; fatal errors return directly.
	saved error
	// structName identifies the current destination struct in type errors.
	structName string
	// fieldPath records the current nested field path for type errors.
	fieldPath string
	// probeData is reused only within this decode, never across requests.
	probeData []byte
}

// A single-value Unmarshal cannot tell us whether encoding/json would have
// continued after an error in an object. Wrap just that value with a trailing
// End marker. These names are private to the wrapper, never request keys.
const (
	// jsonProbeValue names the wrapped field whose decoding behavior is being probed.
	jsonProbeValue = "Value"
	// jsonProbeEnd names the trailing marker that detects continued decoding.
	jsonProbeEnd = "End"
	// jsonProbePrefix opens the wrapper object and introduces the value field.
	jsonProbePrefix = `{"` + jsonProbeValue + `":`
	// jsonProbeSuffix appends the continuation marker and closes the wrapper object.
	jsonProbeSuffix = `,"` + jsonProbeEnd + `":null}`
)

// jsonIdentityProbe records whether decoding continued past the preceding field.
type jsonIdentityProbe bool

// UnmarshalJSON marks the trailing probe as reached.
func (p *jsonIdentityProbe) UnmarshalJSON([]byte) error {
	*p = true
	return nil
}

// jsonIdentityError replays a custom decoder error through encoding/json.
type jsonIdentityError struct {
	// err preserves the custom decoder's original failure for replay.
	err error
}

// UnmarshalJSON returns the original error unchanged.
func (e *jsonIdentityError) UnmarshalJSON([]byte) error { return e.err }

// customError replays only the error, never the user's decoder. The legacy
// and json-v2 implementations can differ on whether decoding continues.
func (d *jsonIdentityDecoder) customError(err error) error {
	if err == nil {
		return nil
	}
	probe := struct {
		Value jsonIdentityError
		End   jsonIdentityProbe
	}{Value: jsonIdentityError{err}}
	_ = json.Unmarshal([]byte(jsonProbePrefix+"null"+jsonProbeSuffix), &probe)
	if !probe.End {
		return err
	}
	d.save(err)
	return nil
}

// jsonIdentityLeafKey distinguishes plain and string-encoded leaves of the same type.
type jsonIdentityLeafKey struct {
	// typ is the destination type decoded by the cached leaf wrapper.
	typ reflect.Type
	// quoted selects string-encoded JSON decoding for the wrapped value field.
	quoted bool
}

// jsonIdentityLeafCache stores leaf wrapper types by destination type and string encoding mode.
var jsonIdentityLeafCache sync.Map

// jsonIdentityLeafType caches a wrapper that decodes one field and then probes continuation.
func jsonIdentityLeafType(t reflect.Type, quoted bool) reflect.Type {
	key := jsonIdentityLeafKey{t, quoted}
	if cached, ok := jsonIdentityLeafCache.Load(key); ok {
		return cached.(reflect.Type)
	}
	var tag reflect.StructTag
	if quoted {
		tag = `json:",string"`
	}
	wrapper := reflect.StructOf([]reflect.StructField{
		{Name: jsonProbeValue, Type: t, Tag: tag},
		{Name: jsonProbeEnd, Type: reflect.TypeFor[jsonIdentityProbe]()},
	})
	actual, _ := jsonIdentityLeafCache.LoadOrStore(key, wrapper)
	return actual.(reflect.Type)
}

// save retains the earliest recoverable error while later fields continue decoding.
func (d *jsonIdentityDecoder) save(err error) {
	if d.saved == nil {
		d.saved = err
	}
}

// leaf decodes one validated value, preserving custom receiver identity and restoring
// original offsets and field paths for errors reported through a wrapper.
func (d *jsonIdentityDecoder) leaf(raw []byte, dst reflect.Value, quoted bool, offset int) error {
	if !dst.CanInterface() {
		if raw[0] == 'n' {
			return nil
		}
		value, end := "number", offset+len(raw)
		switch raw[0] {
		case '[':
			value, end = "array", offset+1
		case '{':
			value, end = "object", offset+1
		case '"':
			value = "string"
		case 't', 'f':
			value = "bool"
		}
		d.save(&json.UnmarshalTypeError{Value: value, Type: dst.Type(), Offset: int64(end), Struct: d.structName, Field: d.fieldPath})
		return nil
	}
	customJSON := hasCustomJSONDecoder(dst.Type())
	customText := reflect.PointerTo(dst.Type()).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) ||
		dst.Type().Implements(reflect.TypeFor[encoding.TextUnmarshaler]())
	// Invoke owned decoders on the actual field so retained receivers keep their identity.
	if (!quoted || raw[0] == 'n') && (customJSON || customText && raw[0] == '"') {
		return d.customError(json.Unmarshal(raw, dst.Addr().Interface()))
	}
	if quoted && dst.Kind() != reflect.Pointer && raw[0] == '"' && (customJSON || customText) {
		var text string
		_ = json.Unmarshal(raw, &text)
		if text != "" && customJSON {
			return d.customError(dst.Addr().Interface().(json.Unmarshaler).UnmarshalJSON([]byte(text)))
		}
		if text != "" && text[0] == '"' && json.Valid([]byte(text)) {
			return d.customError(json.Unmarshal([]byte(text), dst.Addr().Interface()))
		}
	}
	return d.decodeWrapped(raw, dst, quoted, offset)
}

// decodeWrapped delegates uncommon values and type mismatches to encoding/json.
// Seed Value with the current field to preserve null and duplicate-key semantics.
func (d *jsonIdentityDecoder) decodeWrapped(raw []byte, dst reflect.Value, quoted bool, offset int) error {
	wrapper := reflect.New(jsonIdentityLeafType(dst.Type(), quoted))
	value := wrapper.Elem().Field(0)
	value.Set(dst)
	data := slices.Grow(d.probeData[:0], len(jsonProbePrefix)+len(raw)+len(jsonProbeSuffix))
	data = append(data, jsonProbePrefix...)
	data = append(data, raw...)
	data = append(data, jsonProbeSuffix...)
	d.probeData = data
	err := json.Unmarshal(data, wrapper.Interface())
	dst.Set(value)
	// The trailing probe preserves the standard decoder's error continuation rules.
	if err == nil || !wrapper.Elem().Field(1).Bool() {
		return err
	}
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		// Remove the wrapper prefix and restore the offset within this
		// argument's JSON. For multiple arguments, each top-level member
		// has its own offsets starting at the beginning of its value.
		typeErr.Offset += int64(offset - len(jsonProbePrefix))
		if typeErr.Field == jsonProbeValue {
			typeErr.Field = ""
		} else {
			typeErr.Field = strings.TrimPrefix(typeErr.Field, jsonProbeValue+".")
		}
		if d.fieldPath != "" {
			if typeErr.Field != "" {
				typeErr.Field = d.fieldPath + "." + typeErr.Field
			} else {
				typeErr.Field = d.fieldPath
			}
		}
		if typeErr.Struct == "" {
			typeErr.Struct = d.structName
		}
	}
	d.save(err)
	return nil
}

// valueInto dispatches the next validated value, handing custom decoders the entire token.
func (d *jsonIdentityDecoder) valueInto(dst reflect.Value, quoted bool) error {
	t := dst.Type()
	if quoted || d.data[d.index] == 'n' || dst.CanInterface() && (hasCustomJSONDecoder(t) ||
		t.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) ||
		reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextUnmarshaler]())) {
		return d.rawInto(dst, quoted)
	}
	if t.Kind() == reflect.Pointer {
		if dst.IsNil() {
			if !dst.CanSet() {
				d.save(fmt.Errorf("json: cannot set embedded pointer to unexported struct: %v", t.Elem()))
				d.discardRawValue()
				return nil
			}
			dst.Set(reflect.New(t.Elem()))
		}
		return d.valueInto(dst.Elem(), false)
	}
	switch t.Kind() {
	case reflect.Struct:
		if d.data[d.index] == '{' {
			return d.objectInto(dst, jsonStructFieldsOf(t))
		}
	case reflect.Map:
		if d.data[d.index] == '{' {
			key := t.Key()
			if key.Kind() == reflect.String || key.Kind() >= reflect.Int && key.Kind() <= reflect.Uintptr ||
				reflect.PointerTo(key).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
				if dst.IsNil() {
					dst.Set(reflect.MakeMap(t))
				}
				return d.objectInto(dst, nil)
			}
		}
	case reflect.Slice, reflect.Array:
		if d.data[d.index] == '[' {
			return d.arrayInto(dst)
		}
	default:
		// Custom and quoted values were dispatched above. json.Number looks
		// like a string but has its own decoding rules. On overflow or a type
		// mismatch, rewind so encoding/json can report the original token.
		if dst.CanSet() && t != reflect.TypeFor[json.Number]() {
			start := d.index
			if d.decodeFlatScalar(t, dst) {
				return nil
			}
			d.index = start
		}
	}
	return d.rawInto(dst, false)
}

// rawInto advances over one complete token before delegating its original bytes to leaf.
func (d *jsonIdentityDecoder) rawInto(dst reflect.Value, quoted bool) error {
	start := d.index
	d.discardRawValue()
	return d.leaf(d.data[start:d.index], dst, quoted, start)
}

// mapKey delegates numeric and custom keys to encoding/json, preserving
// its error offsets and continuation rules for a rejected key.
func (d *jsonIdentityDecoder) mapKey(t reflect.Type, raw []byte, offset int) (reflect.Value, error) {
	keyMap := reflect.New(reflect.MapOf(t, reflect.TypeFor[struct{}]())).Elem()
	keyData := append(append([]byte{'{'}, raw...), `:null}`...)
	if err := d.leaf(keyData, keyMap, false, offset-1); err != nil {
		return reflect.Value{}, err
	}
	iter := keyMap.MapRange()
	if !iter.Next() {
		return reflect.Value{}, nil
	}
	return iter.Key(), nil
}

// objectInto matches exact struct names or converts map keys. Unknown
// members are consumed without changing the destination.
func (d *jsonIdentityDecoder) objectInto(dst reflect.Value, fields map[string]*jsonFieldCandidate) error {
	var stringKey reflect.Value
	if dst.Kind() == reflect.Map && dst.Type().Key() == reflect.TypeFor[string]() {
		// SetMapIndex copies the key. Reuse only its addressable slot,
		// never a string view into the request buffer.
		stringKey = reflect.New(reflect.TypeFor[string]()).Elem()
	}
	d.index = skipJSONSpace(d.data, d.index+1)
	for d.data[d.index] != '}' {
		keyStart := d.index
		rawKey, escaped := d.scanKey()
		d.index = skipJSONSpace(d.data, d.index)
		d.index = skipJSONSpace(d.data, d.index+1)
		if dst.Kind() == reflect.Map {
			key := stringKey
			if key.IsValid() {
				text := rawKey[1 : len(rawKey)-1]
				if !escaped && utf8.Valid(text) {
					key.SetString(string(text))
				} else if err := json.Unmarshal(rawKey, key.Addr().Interface()); err != nil {
					return err
				}
			} else {
				var err error
				key, err = d.mapKey(dst.Type().Key(), rawKey, keyStart)
				if err != nil {
					return err
				}
			}
			if key.IsValid() {
				elem := reflect.New(dst.Type().Elem()).Elem()
				if err := d.valueInto(elem, false); err != nil {
					return err
				}
				dst.SetMapIndex(key, elem)
			} else {
				d.discardRawValue()
			}
		} else if field, exists := jsonFieldByKey(fields, rawKey, escaped); exists {
			value := dst
			oldStruct, oldPath := d.structName, d.fieldPath
			d.structName = dst.Type().Name()
			for i, index := range field.index {
				if value.Kind() == reflect.Pointer {
					if value.IsNil() {
						if !value.CanSet() {
							d.save(fmt.Errorf("json: cannot set embedded pointer to unexported struct: %v", value.Type().Elem()))
							value = reflect.Value{}
							break
						}
						value.Set(reflect.New(value.Type().Elem()))
					}
					value = value.Elem()
				}
				name := field.jsonName
				if i < len(field.index)-1 {
					name = value.Type().Field(index).Name
				}
				if d.fieldPath != "" {
					d.fieldPath += "."
				}
				d.fieldPath += name
				value = value.Field(index)
			}
			if value.IsValid() {
				if err := d.valueInto(value, field.quoted); err != nil {
					return err
				}
			} else {
				d.discardRawValue()
			}
			d.structName, d.fieldPath = oldStruct, oldPath
		} else {
			d.discardRawValue()
		}
		d.index = skipJSONSpace(d.data, d.index)
		if d.data[d.index] == ',' {
			d.index = skipJSONSpace(d.data, d.index+1)
		}
	}
	d.index++
	return nil
}

// arrayInto grows slices, discards surplus array elements and clears unused array slots.
func (d *jsonIdentityDecoder) arrayInto(dst reflect.Value) error {
	d.index = skipJSONSpace(d.data, d.index+1)
	i := 0
	for d.data[d.index] != ']' {
		if dst.Kind() == reflect.Slice && i >= dst.Len() {
			dst.Grow(1)
			dst.SetLen(i + 1)
		}
		if i < dst.Len() {
			if err := d.valueInto(dst.Index(i), false); err != nil {
				return err
			}
		} else {
			d.discardRawValue()
		}
		i++
		d.index = skipJSONSpace(d.data, d.index)
		if d.data[d.index] == ',' {
			d.index = skipJSONSpace(d.data, d.index+1)
		}
	}
	d.index++
	if dst.Kind() == reflect.Slice {
		if i == 0 {
			dst.Set(reflect.MakeSlice(dst.Type(), 0, 0))
		} else {
			dst.SetLen(i)
		}
	} else {
		for ; i < dst.Len(); i++ {
			dst.Index(i).SetZero()
		}
	}
	return nil
}

// decodeJSONSequence applies duplicate members in order to one target, matching
// encoding/json merge behavior; the first occurrence that fails to decode aborts
// the whole sequence.
func decodeJSONSequence(
	t reflect.Type, values []json.RawMessage, exact bool,
) (reflect.Value, error) {
	if t == nil {
		return reflect.Value{}, errors.New("nil JSON target type")
	}
	if exact {
		if terminal, ok := derefType(t); ok && terminal.Kind() == reflect.Struct {
			if plan := flatExactPlanOf(terminal); plan.ok {
				outer, element := flatExactTarget(t)
				merged := true
				for _, raw := range values {
					if !decodeFlatJSONInto(plan, raw, element) {
						merged = false
						break
					}
				}
				if merged {
					return outer, nil
				}
			}
		}
	}
	result := reflect.New(t)
	for _, raw := range values {
		var err error
		if exact {
			err = unmarshalJSONExact(raw, result.Elem())
		} else {
			err = json.Unmarshal(raw, result.Interface())
		}
		if err != nil {
			return reflect.Value{}, err
		}
	}
	return result.Elem(), nil
}

// hasCustomJSONDecoder reports whether t owns its JSON representation.
func hasCustomJSONDecoder(t reflect.Type) bool {
	return t.Implements(jsonUnmarshalerType) || reflect.PointerTo(t).Implements(jsonUnmarshalerType)
}
