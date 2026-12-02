// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build !race

package gbl

import (
	"reflect"
	"runtime"
	"testing"
)

// TestJSONNeedsExactFilterAllExactAllocations verifies that index-based change
// detection consumes the whole value without allocating on the common path.
// Zero allocations is an intentional hot-path contract, not a portable budget.
func TestJSONNeedsExactFilterAllExactAllocations(t *testing.T) {
	data := []byte(` {"map":{"Key":{"value":1}},"slice":[{"value":2},null],"array":[{"value":3},{"value":4}],"custom":{"Value":5},"bytes":"YQ=="} `)
	typ := reflect.TypeFor[CorrectnessJSONContainers]()
	if jsonNeedsExactFilter(data, typ) {
		t.Fatal("all-exact container payload requested filtering")
	}
	allocs := testing.AllocsPerRun(100, func() {
		correctnessNeedsExactSink = jsonNeedsExactFilter(data, typ)
	})
	if allocs != 0 {
		t.Fatalf("all-exact detection allocations = %.0f, want 0", allocs)
	}
	parser := jsonExactParser{data: data}
	if parser.parse(typ, nil) {
		t.Fatal("all-exact parser payload requested filtering")
	}
	if parser.index != len(data) {
		t.Fatalf("parser index = %d, want %d", parser.index, len(data))
	}
}

// TestFilterExactJSONValueDeepAtMostOneAllocation ensures the rewrite itself
// keeps at most one shared output-buffer allocation at every depth.
func TestFilterExactJSONValueDeepAtMostOneAllocation(t *testing.T) {
	typ := reflect.TypeFor[*CorrectnessDeepNode]()
	_ = jsonStructFieldsOf(reflect.TypeFor[CorrectnessDeepNode]())
	for _, depth := range []int{64, 512, 1024} {
		body, _ := correctnessDeepJSON(depth)
		allocs := testing.AllocsPerRun(10, func() {
			correctnessFilteredSink = filterExactJSONValue(body, typ)
		})
		if allocs > 1 {
			t.Fatalf("depth %d rewrite allocations = %.0f, want at most 1", depth, allocs)
		}
	}
}

// TestDecodeJSONFieldsListIntoAllocations keeps the selected-field fast path
// allocation-free; this zero-allocation behavior is part of its hot-path contract.
func TestDecodeJSONFieldsListIntoAllocations(t *testing.T) {
	body := []byte(`{"id":42,"name":"alice","enabled":true,"noise":"ignored"}`)
	keys := []string{"id", "name", "enabled"}
	fields := acquireJSONFields(len(keys))
	defer releaseJSONFields(fields)
	var decodeErr error
	allocations := testing.AllocsPerRun(100, func() {
		clear(fields.values)
		decodeErr = decodeJSONFieldsListInto(body, keys, fields.values)
	})
	if decodeErr != nil {
		t.Fatalf("decode JSON fields: %v", decodeErr)
	}
	if allocations != 0 {
		t.Fatalf("JSON field selection allocations = %.0f, want 0", allocations)
	}
}

// TestDecodeJSONFieldsTableIntoAllocations keeps the key-table fast path
// allocation-free; this zero-allocation behavior is part of its hot-path contract.
func TestDecodeJSONFieldsTableIntoAllocations(t *testing.T) {
	body := []byte(`{"id":42,"name":"alice","enabled":true,"city":"GZ","country":"CN","email":"a@example.com","phone":"1","status":"ok","role":"user","noise":"ignored"}`)
	keys := []string{"id", "name", "enabled", "city", "country", "email", "phone", "status", "role"}
	table := buildJSONKeyTable(keys)
	if table == nil {
		t.Fatal("JSON key table was not built for a large parameter list")
	}
	fields := acquireJSONFields(len(keys))
	defer releaseJSONFields(fields)
	var decodeErr error
	allocations := testing.AllocsPerRun(100, func() {
		clear(fields.values)
		decodeErr = decodeJSONFieldsInto(body, keys, table, fields.values)
	})
	if decodeErr != nil {
		t.Fatalf("decode JSON fields through table: %v", decodeErr)
	}
	if allocations != 0 {
		t.Fatalf("JSON key-table field selection allocations = %.0f, want 0", allocations)
	}
}

// TestDecodeFlatJSONExactAllocations keeps the flat exact fast path independent
// of field count: only the result value (and one owned copy per string field)
// may allocate. Key lookup and numeric parsing must not add per-field garbage.
func TestDecodeFlatJSONExactAllocations(t *testing.T) {
	type flatNumbers struct {
		A int     `json:"a"`
		B uint16  `json:"b"`
		C float64 `json:"c"`
		D bool    `json:"d"`
		E int8    `json:"e"`
		F uint32  `json:"f"`
		G float32 `json:"g"`
		H int64   `json:"h"`
	}
	var sink reflect.Value
	for _, tc := range []struct {
		name   string
		typ    reflect.Type
		body   []byte
		budget float64
	}{
		{
			name:   "numbers only",
			typ:    reflect.TypeFor[flatNumbers](),
			body:   []byte(`{"a":1,"b":2,"c":3.5,"d":true,"e":-4,"f":5,"g":6.25,"h":-7}`),
			budget: 1,
		},
		{
			name:   "one string",
			typ:    reflect.TypeFor[correctnessFlatExact](),
			body:   []byte(`{"id":42,"name":"alice","active":true,"score":1.5,"count":7}`),
			budget: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				sink, _ = decodeJSONExactStruct(tc.typ, tc.body)
			})
			if allocs > tc.budget {
				t.Fatalf("flat exact allocations = %.0f, want at most %.0f", allocs, tc.budget)
			}
			if !sink.IsValid() {
				t.Fatal("flat exact decode returned an invalid value")
			}
		})
	}
}

func TestContextValidatablePointerModeAvoidsBoxing(t *testing.T) {
	value := ctxTestValidatable{Name: "value"}
	addressable := reflect.ValueOf(&value).Elem()
	var target Validatable
	var ok bool
	budget := 0
	if runtime.GOARCH != "amd64" {
		budget = 1
	}
	allocations := testing.AllocsPerRun(100, func() {
		target, ok = asValidatableMode(addressable, true)
	})
	if int(allocations) > budget {
		t.Fatalf("pointer-mode validation allocations = %v, want at most %d on %s", allocations, budget, runtime.GOARCH)
	}
	if !ok || target != &value {
		t.Fatalf("pointer-mode target = (%v, %t), want original pointer", target, ok)
	}
	if target, ok := asValidatableMode(reflect.Value{}, true); ok || target != nil {
		t.Fatalf("invalid pointer-mode value = (%v, %t), want (nil, false)", target, ok)
	}
	if target, ok := asValidatableMode(reflect.ValueOf(value), true); ok || target != nil {
		t.Fatalf("unaddressable pointer-mode value = (%v, %t), want (nil, false)", target, ok)
	}
	plain := struct{ Name string }{}
	if target, ok := asValidatableMode(reflect.ValueOf(&plain).Elem(), true); ok || target != nil {
		t.Fatalf("plain pointer-mode value = (%v, %t), want (nil, false)", target, ok)
	}
}
