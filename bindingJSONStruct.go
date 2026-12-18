// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding"
	"encoding/json"
	"reflect"
	"sync"
)

// flatExactField describes a scalar or a directly nested record or record list.
type flatExactField struct {
	// typ is the field type. Its position in fields is the Go field index.
	typ reflect.Type
	// child is non-nil only for records made entirely of supported scalars.
	child *flatExactPlan
}

// flatExactPlan is immutable after registration. A root may have scalar fields,
// nested scalar records, and slices of scalar records. Child plans are flat.
type flatExactPlan struct {
	// typ is the struct type decoded by this plan.
	typ reflect.Type
	// fields lists supported fields in declaration order.
	fields []flatExactField
	// byName maps each exact member name to its index in fields.
	byName map[string]int
	// ok is false when the general decoder must handle this type.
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

// computeFlatExactPlan permits a single level of nested scalar records.
func computeFlatExactPlan(t reflect.Type) *flatExactPlan {
	return compileObjectPlan(t, true)
}

// compileObjectPlan rejects recursive shapes, embedding, custom decoders and
// ambiguous names. Child compilation never enters the root cache recursively.
func compileObjectPlan(t reflect.Type, allowChildren bool) *flatExactPlan {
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
		var child *flatExactPlan
		switch field.Type.Kind() {
		case reflect.Bool, reflect.String,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
		case reflect.Struct, reflect.Slice:
			if !allowChildren {
				return &flatExactPlan{typ: t}
			}
			elem := field.Type
			if elem.Kind() == reflect.Slice {
				elem = elem.Elem()
			}
			child = compileObjectPlan(elem, false)
			if !child.ok {
				return &flatExactPlan{typ: t}
			}
		default:
			return &flatExactPlan{typ: t}
		}
		name := tag.name
		if _, exists := plan.byName[name]; exists {
			return &flatExactPlan{typ: t}
		}
		plan.byName[name] = len(plan.fields)
		plan.fields = append(plan.fields, flatExactField{typ: field.Type, child: child})
	}
	plan.ok = true
	return plan
}

// jsonArgumentPlan resolves reflection and cache lookups once per body route.
// Containers can require exact matching without supporting flat decoding.
type jsonArgumentPlan struct {
	// exact requires case-sensitive JSON member matching for the argument type.
	exact bool
	// flat selects the supported record decoder or is nil for general decoding.
	flat *flatExactPlan
}

// planJSONArgument chooses exact-name filtering and an optional record decoder at startup.
func planJSONArgument(t reflect.Type) jsonArgumentPlan {
	plan := jsonArgumentPlan{exact: jsonTypeNeedsExactFilter(t)}
	if plan.exact {
		if terminal, ok := derefType(t); ok && terminal.Kind() == reflect.Struct {
			if flat := flatExactPlanOf(terminal); flat.ok {
				plan.flat = flat
			}
		}
	}
	return plan
}

// decodeExact tries a planned object decode first. If the fast path stops
// partway through, the fallback must see a clean target, including nil pointers.
func (plan jsonArgumentPlan) decodeExact(t reflect.Type, data []byte) (reflect.Value, error) {
	var dst reflect.Value
	if plan.flat != nil {
		outer, elem := flatExactTarget(t)
		if decodeFlatJSONInto(plan.flat, data, elem) {
			return outer, nil
		}
		if t.Kind() == reflect.Struct {
			outer.SetZero()
			dst = outer
		}
	}
	if !dst.IsValid() {
		dst = reflect.New(t).Elem()
	}
	if err := unmarshalJSONExact(data, dst); err != nil {
		return reflect.Value{}, err
	}
	return dst, nil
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

// decodeFlatJSONInto merges one supported object into result. Absent members
// retain their values. On failure, callers must discard the partial result
// and replay the entire input (including earlier occurrences) on a clean target.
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
