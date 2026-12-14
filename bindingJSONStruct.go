// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
)

// This file holds flat exact decoding plans for structs made only of supported scalars.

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
	if t == nil || t.Kind() != reflect.Struct || t.NumField() > 64 || hasCustomJSONDecoder(t) ||
		reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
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

// decodeJSONExactStruct applies the framework's exact-field binding rules to
// whole-body and selected-member targets, including containers. It uses the flat
// scalar decoder when possible, filters keys before standard decoding when that
// preserves field selection, and uses the identity decoder when key rewriting
// cannot expose the selected field. A type implementing json.Unmarshaler owns its
// representation and is decoded by that method without framework field filtering.
func decodeJSONExactStruct(t reflect.Type, data []byte) (reflect.Value, error) {
	if t == nil {
		return reflect.Value{}, errors.New("nil JSON target type")
	}
	if value, ok := decodeFlatJSONExactValue(t, data); ok {
		return value, nil
	}
	result := reflect.New(t)
	if err := unmarshalJSONExact(data, result.Elem()); err != nil {
		return reflect.Value{}, err
	}
	return result.Elem(), nil
}

// decodeFlatJSONExactValue keeps supported structs and pointer chains on the flat exact fast path.
func decodeFlatJSONExactValue(t reflect.Type, data []byte) (reflect.Value, bool) {
	if t.Kind() != reflect.Pointer {
		plan := flatExactPlanOf(t)
		if !plan.ok {
			return reflect.Value{}, false
		}
		value := reflect.New(t).Elem()
		if !decodeFlatJSONInto(plan, data, value) {
			return reflect.Value{}, false
		}
		return value, true
	}
	terminal, ok := derefType(t)
	if !ok || terminal.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	plan := flatExactPlanOf(terminal)
	if !plan.ok {
		return reflect.Value{}, false
	}
	outer, element := flatExactTarget(t)
	if !decodeFlatJSONInto(plan, data, element) {
		return reflect.Value{}, false
	}
	return outer, true
}

// flatExactTarget allocates the pointer chain of t around its element and returns
// the outermost value of type t together with the addressable element the flat plan
// writes into. An unnamed pointer chain is allocated from its outermost level, so no
// separate slot holds the pointer itself; a named pointer type keeps its own identity
// and is allocated through reflect.New.
func flatExactTarget(t reflect.Type) (reflect.Value, reflect.Value) {
	var outer, element reflect.Value
	if t.Kind() == reflect.Pointer && reflect.PointerTo(t.Elem()) == t {
		outer = reflect.New(t.Elem())
		element = outer.Elem()
	} else {
		outer = reflect.New(t).Elem()
		element = outer
	}
	for element.Kind() == reflect.Pointer {
		element.Set(reflect.New(element.Type().Elem()))
		element = element.Elem()
	}
	return outer, element
}

// decodeFlatJSONInto decodes one supported flat object into result and reports false
// for standard fallback. Members absent from data keep whatever result already holds,
// so repeated occurrences merge the way encoding/json merges them.
func decodeFlatJSONInto(plan *flatExactPlan, data []byte, result reflect.Value) bool {
	parser := jsonExactParser{data: data}
	parser.index = skipJSONSpace(data, 0)
	if parser.index == len(data) || data[parser.index] != '{' ||
		!parser.decodeFlatObject(plan, result) {
		return false
	}
	parser.index = skipJSONSpace(data, parser.index)
	return parser.index == len(data)
}
