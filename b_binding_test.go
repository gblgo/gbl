// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type bindTestNamedInt int

type bindTestOctet byte

type bindTestNamedBytes []byte

type bindTestOctetSlice []bindTestOctet

type bindTestNested struct {
	Count   int `json:"count"`
	Default string
	Ignored string `json:"-"`
	Exact   string `json:"exact_name"`
	hidden  string
}

type bindTestFormStruct struct {
	Name      string
	ID        string `json:"id"`
	Nested    bindTestNested
	NestedPtr *bindTestNested
	Tags      []string
	Pair      [2]int
	Raw       []byte
	Optional  *int
}

type bindTestJSONNested struct {
	Value int `json:"value"`
}

type bindTestJSONStruct struct {
	Name     string             `json:"name"`
	Count    int                `json:"count"`
	Nested   bindTestJSONNested `json:"nested"`
	Tags     []string           `json:"tags"`
	Optional *bool              `json:"optional"`
}

// BindTestJSONPromoted is exported so its anonymous pointer field is settable.
type BindTestJSONPromoted struct {
	Promoted int `json:"promoted"`
}

type bindTestJSONPathStruct struct {
	*BindTestJSONPromoted
	Name     string              `json:"name"`
	Count    int                 `json:"count"`
	Nested   *bindTestJSONNested `json:"nested"`
	Tags     []string            `json:"tags"`
	Optional *bool               `json:"optional"`
}

type bindTestJSONNoTagNested struct {
	Value int
}

type bindTestJSONNoTag struct {
	Name     string
	Count    int
	Nested   bindTestJSONNoTagNested
	Tags     []string
	Optional *bool
}

type bindTestRecursiveNode struct {
	Value int                    `json:"value"`
	Next  *bindTestRecursiveNode `json:"next"`
}

type bindTestValidated struct {
	Name string
}

var (
	bindTestValidationError = errors.New("name is required")
	bindTestValidationCalls atomic.Int64
	bindTestRecursiveChild  = flag.Bool("gbl-bind-recursive-child", false, "run recursive binding subprocess helper")
)

func (v *bindTestValidated) Validate() error {
	bindTestValidationCalls.Add(1)
	if v.Name == "" {
		return bindTestValidationError
	}
	return nil
}

type bindTestScalar int

func (v *bindTestScalar) Validate() error {
	bindTestValidationCalls.Add(1)
	if *v == 0 {
		return bindTestValidationError
	}
	return nil
}

// bindTestEngine installs a single already-planned route, avoiding global route
// registration while still exercising matching, dispatch, recovery and cleanup.
func bindTestEngine(t *testing.T, method, path string, fn any, names []string) *engine {
	t.Helper()
	e := testNewEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})

	m, ok := methodOf(method)
	if !ok {
		t.Fatalf("unsupported test method %q", method)
	}
	v := reflect.ValueOf(fn)
	if !v.IsValid() || v.Kind() != reflect.Func {
		t.Fatal("test route handler must be a function")
	}
	typ := v.Type()
	plan, err := buildBindPlan(typ)
	if err != nil {
		t.Fatalf("build bind plan: %v", err)
	}
	paramNames := normalizeParamNames(names, typ.NumIn())
	plan.prepareKeys(paramNames)
	rh := &routeHandler{
		v:            v,
		t:            typ,
		paramNames:   paramNames,
		plan:         plan,
		handlers:     []HandlerFunc{routeEndpoint},
		contentType:  textPlainCharset,
		streamCtx:    e.streamCtx,
		writeTimeout: e.cfg.WriteTimeout,
	}
	segments, normalized := e.dealPath(path)
	isStatic := true
	for _, segment := range segments {
		if segment.isVar {
			isStatic = false
			break
		}
	}
	if isStatic {
		e.staticRoutes[m] = map[string]*routeHandler{normalized: rh}
	} else {
		e.insertNode(segments, normalized, m, rh)
	}
	return e
}

func bindTestInject(t *testing.T, fn any, names []string, src nameSources, body []byte, jsonMedia bool) ([]reflect.Value, error) {
	t.Helper()
	typ := reflect.TypeOf(fn)
	plan, err := buildBindPlan(typ)
	if err != nil {
		t.Fatalf("build bind plan: %v", err)
	}
	paramNames := normalizeParamNames(names, typ.NumIn())
	plan.prepareKeys(paramNames)
	c := &Context{
		rh:         &routeHandler{plan: plan, paramNames: paramNames},
		pathValues: src.path,
	}
	paramsBuf, params := acquireParams(typ.NumIn())
	defer releaseParams(paramsBuf, params)
	err = injectedParameters(c, src.form, src.files, body, jsonMedia, params)
	result := append([]reflect.Value(nil), params...)
	return result, err
}

func bindTestInterface(t *testing.T, value reflect.Value) any {
	t.Helper()
	if !value.IsValid() {
		t.Fatal("binding returned an invalid value")
	}
	return value.Interface()
}

func TestBindTextValues(t *testing.T) {
	tests := []struct {
		name   string
		typ    reflect.Type
		values []string
		want   any
	}{
		{name: "string first value", typ: reflect.TypeFor[string](), values: []string{"first", "second"}, want: "first"},
		{name: "bool", typ: reflect.TypeFor[bool](), values: []string{"true"}, want: true},
		{name: "int", typ: reflect.TypeFor[int](), values: []string{"-42"}, want: int(-42)},
		{name: "int8", typ: reflect.TypeFor[int8](), values: []string{"-8"}, want: int8(-8)},
		{name: "int16", typ: reflect.TypeFor[int16](), values: []string{"-16"}, want: int16(-16)},
		{name: "int32", typ: reflect.TypeFor[int32](), values: []string{"-32"}, want: int32(-32)},
		{name: "int64", typ: reflect.TypeFor[int64](), values: []string{"-64"}, want: int64(-64)},
		{name: "uint", typ: reflect.TypeFor[uint](), values: []string{"42"}, want: uint(42)},
		{name: "uint8", typ: reflect.TypeFor[uint8](), values: []string{"8"}, want: uint8(8)},
		{name: "uint16", typ: reflect.TypeFor[uint16](), values: []string{"16"}, want: uint16(16)},
		{name: "uint32", typ: reflect.TypeFor[uint32](), values: []string{"32"}, want: uint32(32)},
		{name: "uint64", typ: reflect.TypeFor[uint64](), values: []string{"64"}, want: uint64(64)},
		{name: "uintptr", typ: reflect.TypeFor[uintptr](), values: []string{"64"}, want: uintptr(64)},
		{name: "float32", typ: reflect.TypeFor[float32](), values: []string{"1.5"}, want: float32(1.5)},
		{name: "float64", typ: reflect.TypeFor[float64](), values: []string{"2.5"}, want: float64(2.5)},
		{name: "complex64", typ: reflect.TypeFor[complex64](), values: []string{"1+2i"}, want: complex64(1 + 2i)},
		{name: "complex128", typ: reflect.TypeFor[complex128](), values: []string{"3+4i"}, want: complex128(3 + 4i)},
		{name: "named integer", typ: reflect.TypeFor[bindTestNamedInt](), values: []string{"12"}, want: bindTestNamedInt(12)},
		{name: "missing scalar", typ: reflect.TypeFor[int](), want: int(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := bindTextValue(tt.typ, tt.values)
			if err != nil {
				t.Fatalf("bindTextValue() error = %v", err)
			}
			if value := bindTestInterface(t, got); !reflect.DeepEqual(value, tt.want) {
				t.Fatalf("bindTextValue() = %#v, want %#v", value, tt.want)
			}
		})
	}
}

func TestBindTextValueErrors(t *testing.T) {
	tests := []struct {
		name   string
		typ    reflect.Type
		values []string
	}{
		{name: "invalid bool", typ: reflect.TypeFor[bool](), values: []string{"maybe"}},
		{name: "int8 overflow", typ: reflect.TypeFor[int8](), values: []string{"128"}},
		{name: "negative uint", typ: reflect.TypeFor[uint](), values: []string{"-1"}},
		{name: "invalid float", typ: reflect.TypeFor[float64](), values: []string{"1.2.3"}},
		{name: "invalid complex", typ: reflect.TypeFor[complex128](), values: []string{"1+xi"}},
		{name: "unsupported map", typ: reflect.TypeFor[map[string]int](), values: []string{"x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := bindTextValue(tt.typ, tt.values)
			if err == nil {
				t.Fatal("bindTextValue() succeeded, want an error")
			}
			if tt.typ.Kind() != reflect.Map {
				var numberError *strconv.NumError
				if !errors.As(err, &numberError) {
					t.Fatalf("error = %T %v, want *strconv.NumError", err, err)
				}
			}
		})
	}
}

func TestBindTextPointers(t *testing.T) {
	got, err := bindTextValue(reflect.TypeFor[**int](), []string{"23"})
	if err != nil {
		t.Fatalf("bind pointer chain: %v", err)
	}
	value := bindTestInterface(t, got).(**int)
	if value == nil || *value == nil || **value != 23 {
		t.Fatalf("bound pointer chain = %#v, want **int(23)", value)
	}

	missing, err := bindTextValue(reflect.TypeFor[*int](), nil)
	if err != nil {
		t.Fatalf("bind missing pointer: %v", err)
	}
	if !missing.IsValid() || missing.Type() != reflect.TypeFor[*int]() || !missing.IsNil() {
		t.Fatalf("missing pointer = %v, want a valid nil *int", missing)
	}

	bindTestValidationCalls.Store(0)
	missingValidatable, err := bindTextValue(reflect.TypeFor[*bindTestValidated](), nil)
	if err != nil || !missingValidatable.IsValid() || !missingValidatable.IsNil() {
		t.Fatalf("missing validatable pointer = (%v, %v), want valid nil", missingValidatable, err)
	}
	for _, pointerMode := range []bool{false, true} {
		if err := validateBusiness([]reflect.Value{missingValidatable}, []validatableTarget{{index: 0, pointer: pointerMode}}); err != nil {
			t.Fatalf("Validate missing pointer (pointerMode=%t): %v", pointerMode, err)
		}
	}
	if calls := bindTestValidationCalls.Load(); calls != 0 {
		t.Fatalf("Validate calls = %d, want 0 for missing scalar pointer", calls)
	}
}

func TestBindMissingScalarRemainsAddressableForValidation(t *testing.T) {
	bindTestValidationCalls.Store(0)
	value, err := bindTextValue(reflect.TypeFor[bindTestScalar](), nil)
	if err != nil {
		t.Fatalf("bind missing scalar: %v", err)
	}
	if !value.CanAddr() {
		t.Fatal("missing scalar is not addressable for pointer-receiver validation")
	}
	if err := validateBusiness([]reflect.Value{value}, []validatableTarget{{index: 0, pointer: true}}); !errors.Is(err, bindTestValidationError) {
		t.Fatalf("Validate missing scalar = %v, want %v", err, bindTestValidationError)
	}
	if calls := bindTestValidationCalls.Load(); calls != 1 {
		t.Fatalf("Validate calls = %d, want 1", calls)
	}
}

func TestBindFormCollections(t *testing.T) {
	src := &nameSources{form: url.Values{
		"pair":    {"1", "2"},
		"numbers": {"3", "4", "5"},
		"names":   {"a", "b"},
		"raw":     {"hello"},
	}}
	tests := []struct {
		name string
		typ  reflect.Type
		key  string
		want any
	}{
		{name: "array", typ: reflect.TypeFor[[2]int](), key: "pair", want: [2]int{1, 2}},
		{name: "slice", typ: reflect.TypeFor[[]int](), key: "numbers", want: []int{3, 4, 5}},
		{name: "string slice", typ: reflect.TypeFor[[]string](), key: "names", want: []string{"a", "b"}},
		{name: "byte slice", typ: reflect.TypeFor[[]byte](), key: "raw", want: []byte("hello")},
		{name: "missing array", typ: reflect.TypeFor[[2]int](), key: "absent", want: [2]int{}},
		{name: "missing slice", typ: reflect.TypeFor[[]int](), key: "absent", want: []int(nil)},
		{name: "missing bytes", typ: reflect.TypeFor[[]byte](), key: "absent", want: []byte(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := bindFormParameter(tt.typ, tt.key, src)
			if err != nil {
				t.Fatalf("bindFormParameter() error = %v", err)
			}
			if value := bindTestInterface(t, got); !reflect.DeepEqual(value, tt.want) {
				t.Fatalf("bindFormParameter() = %#v, want %#v", value, tt.want)
			}
		})
	}

	structValue, err := bindStruct(reflect.TypeFor[struct {
		X []int `json:"x"`
	}](), &nameSources{})
	if err != nil {
		t.Fatalf("bind missing struct slice: %v", err)
	}
	if value := bindTestInterface(t, structValue).(struct {
		X []int `json:"x"`
	}); value.X != nil {
		t.Fatalf("missing struct slice = %#v, want nil", value.X)
	}

	_, err = bindFormParameter(reflect.TypeFor[[2]int](), "numbers", src)
	if err == nil || !strings.Contains(err.Error(), "array requires 2 values, got 3") {
		t.Fatalf("array length error = %v", err)
	}
	_, err = bindFormParameter(reflect.TypeFor[[]int](), "pair", &nameSources{form: url.Values{"pair": {"1", "bad"}}})
	if err == nil || !strings.Contains(err.Error(), "slice index 1") {
		t.Fatalf("slice element error = %v", err)
	}
}

func TestBindNamedByteSlice(t *testing.T) {
	tests := []struct {
		name string
		typ  reflect.Type
		want any
	}{
		{name: "named slice", typ: reflect.TypeFor[bindTestNamedBytes](), want: bindTestNamedBytes("octets")},
		{name: "named byte element", typ: reflect.TypeFor[[]bindTestOctet](), want: []bindTestOctet("octets")},
		{name: "named slice and element", typ: reflect.TypeFor[bindTestOctetSlice](), want: bindTestOctetSlice("octets")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got reflect.Value
			var err error
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						err = fmt.Errorf("bindFormParameter panicked: %v", recovered)
					}
				}()
				got, err = bindFormParameter(tt.typ, "raw", &nameSources{
					form: url.Values{"raw": {"octets"}},
				})
			}()
			if err != nil {
				t.Fatalf("named byte slice must bind raw bytes without panicking: %v", err)
			}
			if value := bindTestInterface(t, got); !reflect.DeepEqual(value, tt.want) {
				t.Fatalf("named byte slice = %#v, want %#v", value, tt.want)
			}
		})
	}
}

func TestBindStructNestingTagsAndExactCase(t *testing.T) {
	src := &nameSources{form: url.Values{
		"name":         {"alice"},
		"Name":         {"wrong-name"},
		"id":           {"lower-id"},
		"ID":           {"wrong-id"},
		"count":        {"7"},
		"Count":        {"99"},
		"default":      {"default-value"},
		"exact_name":   {"exact-value"},
		"Exact_Name":   {"wrong-exact"},
		"ignored":      {"must-not-bind"},
		"hidden":       {"must-not-bind"},
		"nested.count": {"must-not-bind"},
		"tags":         {"go", "http"},
		"pair":         {"8", "9"},
		"raw":          {"bytes"},
		"optional":     {"11"},
	}}
	got, err := bindStruct(reflect.TypeFor[bindTestFormStruct](), src)
	if err != nil {
		t.Fatalf("bindStruct() error = %v", err)
	}
	nested := bindTestNested{
		Count:   7,
		Default: "default-value",
		Exact:   "exact-value",
	}
	want := bindTestFormStruct{
		Name:      "alice",
		ID:        "lower-id",
		Nested:    nested,
		NestedPtr: bindTestPointer(nested),
		Tags:      []string{"go", "http"},
		Pair:      [2]int{8, 9},
		Raw:       []byte("bytes"),
		Optional:  bindTestPointer(11),
	}
	if value := bindTestInterface(t, got); !reflect.DeepEqual(value, want) {
		t.Fatalf("bound struct = %#v, want %#v", value, want)
	}
}

func bindTestPointer[T any](value T) *T {
	return &value
}

func TestBindStructRejectsWrongCaseKeys(t *testing.T) {
	got, err := bindStruct(reflect.TypeFor[bindTestFormStruct](), &nameSources{form: url.Values{
		"Name":       {"alice"},
		"ID":         {"id"},
		"Count":      {"4"},
		"Exact_Name": {"value"},
	}})
	if err != nil {
		t.Fatalf("bindStruct() error = %v", err)
	}
	value := bindTestInterface(t, got).(bindTestFormStruct)
	if value.Name != "" || value.ID != "" || value.Nested.Count != 0 || value.Nested.Exact != "" {
		t.Fatalf("wrong-case keys bound unexpectedly: %#v", value)
	}
}

func TestValidateFormPointerExpansionBoundsTraversal(t *testing.T) {
	old := maxFormPointerExpansionSteps
	t.Cleanup(func() { maxFormPointerExpansionSteps = old })
	for _, budget := range []int{0, 1} {
		maxFormPointerExpansionSteps = budget
		if err := validateFormPointerExpansion(reflect.TypeFor[bindTestNested]()); err == nil {
			t.Fatalf("pointer expansion traversal exceeded step budget %d without an error", budget)
		}
	}
}

func TestBindPlanRejectsHiddenAnonymousPointer(t *testing.T) {
	typ := reflect.TypeFor[CorrectnessHiddenPointerEmbedding]()
	_, err := buildBindPlan(reflect.FuncOf([]reflect.Type{typ}, nil, false))
	if err == nil || !strings.Contains(err.Error(), "unexported anonymous pointer") {
		t.Fatalf("hidden anonymous pointer error = %v, want startup rejection", err)
	}
}

func TestBindCandidatesRejectDeepHiddenAnonymousPointer(t *testing.T) {
	typ := reflect.TypeFor[correctnessDeepHiddenPointerEmbedding]()
	if _, err := collectBindFieldCandidates(typ); err == nil ||
		!strings.Contains(err.Error(), "unexported anonymous pointer") {
		t.Fatalf("deep hidden anonymous pointer error = %v, want candidate rejection", err)
	}
}

func TestBindPlanRejectsEndlessNamedPointerField(t *testing.T) {
	typ := reflect.TypeFor[correctnessEndlessPointerHolder]()
	_, err := buildBindPlan(reflect.FuncOf([]reflect.Type{typ}, nil, false))
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("endless named pointer error = %v, want bounded startup rejection", err)
	}
}

func TestValidateFormPointerExpansionRejectsWideAcyclicTree(t *testing.T) {
	leaf := reflect.TypeFor[struct{}]()
	for range 16 {
		leaf = reflect.StructOf([]reflect.StructField{
			{Name: "Left", Type: reflect.PointerTo(leaf)},
			{Name: "Right", Type: reflect.PointerTo(leaf)},
		})
	}
	if err := validateFormPointerExpansion(leaf); err == nil {
		t.Fatal("wide acyclic pointer tree was accepted")
	}
	if err := validateFormPointerExpansion(reflect.TypeFor[bindTestNested]()); err != nil {
		t.Fatalf("ordinary struct pointer expansion: %v", err)
	}
}

func TestValidateFormPointerExpansionCountsStructNodes(t *testing.T) {
	fields := make([]reflect.StructField, 2048)
	for i := range fields {
		fields[i] = reflect.StructField{
			Name: fmt.Sprintf("F%d", i),
			Type: reflect.TypeFor[*struct{}](),
		}
	}
	if err := validateFormPointerExpansion(reflect.StructOf(fields)); err == nil {
		t.Fatal("wide pointer-to-struct tree was accepted")
	}
}

func TestValidateFormPointerExpansionCountsUniqueEmbeddedPointers(t *testing.T) {
	fields := make([]reflect.StructField, 4096)
	for i := range fields {
		fields[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: reflect.TypeFor[byte]()}
	}
	leaf := reflect.StructOf(fields)
	root := reflect.StructOf([]reflect.StructField{{Name: "Leaf", Type: reflect.PointerTo(leaf), Anonymous: true}})
	count, err := formPointerExpansion(root)
	if err != nil || count != 2 {
		t.Fatalf("embedded pointer expansion = (%d, %v), want (2, nil)", count, err)
	}
}

func TestValidateFormPointerExpansionMemoIncludesPointerDepth(t *testing.T) {
	fields := make([]reflect.StructField, 4095)
	for i := 0; i < 4094; i++ {
		fields[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: reflect.TypeFor[struct{}]()}
	}
	fields[4094] = reflect.StructField{Name: "Ptr", Type: reflect.TypeFor[*struct{}]()}
	if _, err := formPointerExpansion(reflect.StructOf(fields)); err == nil {
		t.Fatal("pointer-depth memo undercount was accepted")
	}
}

func TestBindPlanSumsFormExpansionAcrossParameters(t *testing.T) {
	type L0 struct{ B byte }
	type L1 struct {
		A *L0
		B *L0
	}
	type L2 struct {
		A *L1
		B *L1
	}
	type L3 struct {
		A *L2
		B *L2
	}
	type L4 struct {
		A *L3
		B *L3
	}
	type L5 struct {
		A *L4
		B *L4
	}
	type L6 struct {
		A *L5
		B *L5
	}
	type L7 struct {
		A *L6
		B *L6
	}
	type L8 struct {
		A *L7
		B *L7
	}
	type L9 struct {
		A *L8
		B *L8
	}
	type L10 struct {
		A *L9
		B *L9
	}

	if _, err := buildBindPlan(reflect.TypeFor[func(L10) string]()); err != nil {
		t.Fatalf("single parameter expansion: %v", err)
	}
	if _, err := buildBindPlan(reflect.TypeFor[func(L10, L10) string]()); err == nil ||
		!strings.Contains(err.Error(), "combined form pointer expansion") {
		t.Fatalf("combined parameter expansion error = %v, want startup rejection", err)
	}
}

func TestStructBindCandidateGraphIsBounded(t *testing.T) {
	type L0 struct{ V int }
	type R0 struct{ V int }
	type L1 struct {
		L0
		R0
	}
	type R1 struct {
		L0
		R0
	}
	type L2 struct {
		L1
		R1
	}
	type R2 struct {
		L1
		R1
	}
	type L3 struct {
		L2
		R2
	}
	type R3 struct {
		L2
		R2
	}
	type L4 struct {
		L3
		R3
	}
	type R4 struct {
		L3
		R3
	}
	type L5 struct {
		L4
		R4
	}
	type R5 struct {
		L4
		R4
	}
	type L6 struct {
		L5
		R5
	}
	type R6 struct {
		L5
		R5
	}
	type L7 struct {
		L6
		R6
	}
	type R7 struct {
		L6
		R6
	}
	type L8 struct {
		L7
		R7
	}
	type R8 struct {
		L7
		R7
	}
	type L9 struct {
		L8
		R8
	}
	type R9 struct {
		L8
		R8
	}
	type L10 struct {
		L9
		R9
	}
	type R10 struct {
		L9
		R9
	}
	type L11 struct {
		L10
		R10
	}
	type R11 struct {
		L10
		R10
	}
	type L12 struct {
		L11
		R11
	}
	type R12 struct {
		L11
		R11
	}
	type L13 struct {
		L12
		R12
	}
	type R13 struct {
		L12
		R12
	}
	type L14 struct {
		L13
		R13
	}

	candidates, err := collectBindFieldCandidates(reflect.TypeFor[L14]())
	if err != nil {
		t.Fatalf("candidate collection: %v", err)
	}
	if len(candidates) > 64 {
		t.Fatalf("candidate count = %d, want bounded result", len(candidates))
	}
	_, err = computeStructBindPlan(reflect.TypeFor[L14]())
	if err == nil || len(err.Error()) > 1000 {
		t.Fatalf("embedding conflict error = %v, want bounded diagnostic", err)
	}
}

func TestStructBindCandidateLimitRejectsWideStruct(t *testing.T) {
	fields := make([]reflect.StructField, maxStructBindCandidates+1)
	for i := range fields {
		fields[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: reflect.TypeFor[byte]()}
	}
	if _, err := collectBindFieldCandidates(reflect.StructOf(fields)); err == nil ||
		!strings.Contains(err.Error(), "embedded binding candidates") {
		t.Fatalf("candidate limit error = %v, want startup rejection", err)
	}
}

type BindTestEmbeddedValue struct {
	Value int `json:"value"`
}

type BindTestEmbeddedLeaf struct {
	*BindTestEmbeddedValue
}

type BindTestEmbeddedNested struct {
	Child BindTestEmbeddedValue `json:"child"`
}

type BindTestEmbeddedBranch struct {
	*BindTestEmbeddedNested
}

func TestFormEmbeddedPointerAllocationsAreBounded(t *testing.T) {
	typ := reflect.TypeFor[BindTestEmbeddedLeaf]()
	fields := structFieldsOf(typ)
	if len(fields) != 1 {
		t.Fatalf("promoted fields = %d, want 1", len(fields))
	}
	if got := formEmbeddedPointerAllocations(typ, fields[0].index); got != 1 {
		t.Fatalf("embedded pointer allocations = %d, want 1", got)
	}
	state := &formBindState{allocations: maxFormPointerExpansion}
	if _, err := fieldByIndex(reflect.ValueOf(&BindTestEmbeddedLeaf{}).Elem(), fields[0].index, state); err == nil {
		t.Fatal("embedded pointer allocation bypassed the request-time budget")
	}
	state = &formBindState{allocations: maxFormPointerExpansion - 1}
	if err := bindStructFieldsInto(reflect.ValueOf(&BindTestEmbeddedLeaf{}).Elem(), fields,
		&nameSources{}, state); err == nil {
		t.Fatal("struct binding bypassed the embedded pointer allocation budget")
	}
}

func TestJSONPathEmbeddedPointerAllocationsAreBounded(t *testing.T) {
	src := &nameSources{path: &pathValueSource{
		params: []pathParam{{name: "value", index: 0}},
		values: []string{"1"},
	}}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[BindTestEmbeddedLeaf](),
		reflect.TypeFor[BindTestEmbeddedBranch](),
	} {
		state := &formBindState{allocations: maxFormPointerExpansion - 1}
		if err := applyJSONPathFields(reflect.New(typ).Elem(), structFieldsOf(typ), src, state); err == nil {
			t.Fatalf("JSON path binding for %v bypassed the embedded pointer allocation budget", typ)
		}
	}
}

func TestBindStructPointers(t *testing.T) {
	present, err := bindFormParameter(reflect.TypeFor[*bindTestNested](), "count", &nameSources{
		form: url.Values{"count": {"5"}},
	})
	if err != nil {
		t.Fatalf("bind nested pointer: %v", err)
	}
	presentValue := bindTestInterface(t, present).(*bindTestNested)
	if presentValue == nil || presentValue.Count != 5 {
		t.Fatalf("nested pointer = %#v, want Count=5", presentValue)
	}

	missingStruct, err := bindFormParameter(reflect.TypeFor[*bindTestNested](), "absent", &nameSources{})
	if err != nil {
		t.Fatalf("bind missing struct pointer: %v", err)
	}
	if missingStruct.IsNil() {
		t.Fatal("missing pointer-to-struct must be allocated so its zero fields can be validated")
	}
	if value := bindTestInterface(t, missingStruct).(*bindTestNested); !reflect.DeepEqual(value, &bindTestNested{}) {
		t.Fatalf("missing struct pointer = %#v, want zero struct", value)
	}

	missingScalar, err := bindFormParameter(reflect.TypeFor[*int](), "absent", &nameSources{})
	if err != nil {
		t.Fatalf("bind missing scalar pointer: %v", err)
	}
	if !missingScalar.IsNil() {
		t.Fatalf("missing scalar pointer = %v, want nil", missingScalar.Interface())
	}
}

func TestBindPathPrecedence(t *testing.T) {
	src := nameSources{
		path: testPathValues(map[string]string{"id": "7", "name": "path-name"}),
		form: url.Values{"id": {"9"}, "name": {"form-name"}},
	}
	values, err := bindTestInject(t, func(id int) {}, []string{"id"}, src, []byte(`{"id":11}`), true)
	if err != nil {
		t.Fatalf("inject path scalar: %v", err)
	}
	if got := bindTestInterface(t, values[0]); got != 7 {
		t.Fatalf("path scalar = %v, want 7", got)
	}

	values, err = bindTestInject(t, func(payload bindTestJSONStruct) {}, []string{"payload"}, src, nil, false)
	if err != nil {
		t.Fatalf("inject path struct field: %v", err)
	}
	if got := bindTestInterface(t, values[0]).(bindTestJSONStruct).Name; got != "path-name" {
		t.Fatalf("path struct field = %q, want path-name", got)
	}

	values, err = bindTestInject(t, func(payload *bindTestJSONStruct) {}, []string{"payload"}, nameSources{
		path: testPathValues(map[string]string{"name": "pointer-path"}),
		form: url.Values{"count": {"9"}},
	}, nil, false)
	if err != nil {
		t.Fatalf("inject path struct pointer field: %v", err)
	}
	pointerValue := bindTestInterface(t, values[0]).(*bindTestJSONStruct)
	if pointerValue == nil || pointerValue.Name != "pointer-path" || pointerValue.Count != 9 {
		t.Fatalf("path struct pointer = %#v, want path name and form count", pointerValue)
	}

	values, err = bindTestInject(t, func(payload bindTestJSONStruct) {}, []string{"payload"}, nameSources{
		path: testPathValues(map[string]string{"payload": "path-value"}),
		form: url.Values{"name": {"form-name"}},
	}, nil, false)
	if err != nil {
		t.Fatalf("inject struct with colliding path name: %v", err)
	}
	if got := bindTestInterface(t, values[0]).(bindTestJSONStruct).Name; got != "form-name" {
		t.Fatalf("struct path-name collision = %q, want form-name", got)
	}

	_, err = bindTestInject(t, func(id int) {}, []string{"id"}, nameSources{
		path: testPathValues(map[string]string{"id": "not-an-int"}),
		form: url.Values{"id": {"9"}},
	}, nil, false)
	if err == nil || !strings.Contains(err.Error(), `path parameter "id"`) {
		t.Fatalf("malformed path value must fail instead of falling back to form: %v", err)
	}
}

func TestBindJSONPathOverridesStructLeaves(t *testing.T) {
	body := []byte(`{"name":"json","count":2,"nested":{"value":3}}`)
	src := nameSources{
		path: testPathValues(map[string]string{
			"payload":  "outer-is-ignored",
			"promoted": "10",
			"name":     "path-name",
			"count":    "20",
			"value":    "30",
			"optional": "true",
		}),
		form: url.Values{"name": {"form-name"}, "count": {"99"}},
	}
	values, err := bindTestInject(t, func(payload bindTestJSONPathStruct) {}, []string{"payload"}, src, body, true)
	if err != nil {
		t.Fatalf("inject JSON struct with path overrides: %v", err)
	}
	want := bindTestJSONPathStruct{
		BindTestJSONPromoted: &BindTestJSONPromoted{Promoted: 10},
		Name:                 "path-name",
		Count:                20,
		Nested:               &bindTestJSONNested{Value: 30},
		Optional:             bindTestPointer(true),
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON struct with path overrides = %#v, want %#v", got, want)
	}

	values, err = bindTestInject(t, func(payload *bindTestJSONPathStruct, id int) {},
		[]string{"payload", "id"}, nameSources{path: testPathValues(map[string]string{
			"payload": "ignored", "name": "pointer-path", "id": "7",
		})}, []byte(`{"payload":null,"id":1}`), true)
	if err != nil {
		t.Fatalf("inject nil JSON struct pointer with path override: %v", err)
	}
	got := bindTestInterface(t, values[0]).(*bindTestJSONPathStruct)
	if got == nil || got.Name != "pointer-path" || got.BindTestJSONPromoted != nil {
		t.Fatalf("nil JSON pointer path override = %#v, want named leaf only", got)
	}
	if got := bindTestInterface(t, values[1]); got != 7 {
		t.Fatalf("path scalar alongside JSON struct = %#v, want 7", got)
	}
}

func TestBindJSONPathOverrideErrorsAndUnrelatedPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		path map[string]string
		want string
	}{
		{name: "invalid scalar", path: map[string]string{"count": "bad"}, want: `path field "count"`},
		{name: "invalid promoted scalar", path: map[string]string{"promoted": "bad"}, want: `path field "promoted"`},
		{name: "invalid scalar pointer", path: map[string]string{"optional": "bad"}, want: `path field "optional"`},
		{name: "container is not a text leaf", path: map[string]string{"tags": "bad"}, want: `path field "tags"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bindTestInject(t, func(payload bindTestJSONPathStruct) {}, []string{"payload"},
				nameSources{path: testPathValues(tc.path)}, []byte(`{"count":2,"tags":["ok"]}`), true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("JSON path override error = %v, want %q", err, tc.want)
			}
		})
	}

	values, err := bindTestInject(t, func(payload bindTestJSONPathStruct) {}, []string{"payload"},
		nameSources{path: testPathValues(map[string]string{"payload": "ignored", "nested": "ignored", "name": "path-name"})},
		[]byte(`{"name":"json"}`), true)
	if err != nil {
		t.Fatalf("inject JSON struct with unrelated paths: %v", err)
	}
	got := bindTestInterface(t, values[0]).(bindTestJSONPathStruct)
	if got.Name != "path-name" || got.Nested != nil || got.BindTestJSONPromoted != nil {
		t.Fatalf("unrelated paths changed JSON struct: %#v", got)
	}
}

func TestBindJSONSingleStruct(t *testing.T) {
	body := []byte(`{"name":"alice","count":3,"nested":{"value":4},"tags":["go","http"],"optional":true}`)
	values, err := bindTestInject(t, func(payload bindTestJSONStruct) {}, []string{"payload"}, nameSources{
		form: url.Values{"name": {"form-name"}, "count": {"99"}},
	}, body, true)
	if err != nil {
		t.Fatalf("inject JSON struct: %v", err)
	}
	want := bindTestJSONStruct{
		Name:     "alice",
		Count:    3,
		Nested:   bindTestJSONNested{Value: 4},
		Tags:     []string{"go", "http"},
		Optional: bindTestPointer(true),
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON struct = %#v, want %#v", got, want)
	}

	values, err = bindTestInject(t, func(payload *bindTestJSONStruct) {}, []string{"payload"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject JSON struct pointer: %v", err)
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, bindTestPointer(want)) {
		t.Fatalf("JSON struct pointer = %#v, want %#v", got, bindTestPointer(want))
	}
}

func TestBindJSONWithoutTags(t *testing.T) {
	body := []byte(`{"name":"alice","count":3,"nested":{"value":4},"tags":["go","http"],"optional":true}`)
	values, err := bindTestInject(t, func(payload bindTestJSONNoTag) {}, []string{"payload"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject untagged JSON struct: %v", err)
	}
	want := bindTestJSONNoTag{
		Name:     "alice",
		Count:    3,
		Nested:   bindTestJSONNoTagNested{Value: 4},
		Tags:     []string{"go", "http"},
		Optional: bindTestPointer(true),
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("untagged JSON struct = %#v, want %#v", got, want)
	}

	values, err = bindTestInject(t, func(payload *bindTestJSONNoTag) {}, []string{"payload"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject untagged JSON struct pointer: %v", err)
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, bindTestPointer(want)) {
		t.Fatalf("untagged JSON struct pointer = %#v, want %#v", got, bindTestPointer(want))
	}

	values, err = bindTestInject(t, func(payload bindTestJSONNoTag) {}, []string{"payload"}, nameSources{},
		[]byte(`{"Name":"alice","Count":3,"Nested":{"Value":4}}`), true)
	if err != nil {
		t.Fatalf("inject wrong-case untagged JSON struct: %v", err)
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, bindTestJSONNoTag{}) {
		t.Fatalf("wrong-case untagged JSON struct = %#v, want zero value", got)
	}

	values, err = bindTestInject(t,
		func(first bindTestJSONNoTagNested, second bindTestJSONNoTagNested) {},
		[]string{"first", "second"}, nameSources{},
		[]byte(`{"first":{"value":1},"second":{"value":2}}`), true)
	if err != nil {
		t.Fatalf("inject multiple untagged JSON structs: %v", err)
	}
	if got := bindTestInterface(t, values[0]); got != (bindTestJSONNoTagNested{Value: 1}) {
		t.Fatalf("first untagged JSON struct = %#v", got)
	}
	if got := bindTestInterface(t, values[1]); got != (bindTestJSONNoTagNested{Value: 2}) {
		t.Fatalf("second untagged JSON struct = %#v", got)
	}
}

func TestBindJSONSingleStructUsesExactFieldCase(t *testing.T) {
	body := []byte(`{"Name":"alice","Count":3,"NESTED":{"Value":4},"TAGS":["go"]}`)
	values, err := bindTestInject(t, func(payload bindTestJSONStruct) {}, []string{"payload"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject JSON struct: %v", err)
	}
	got := bindTestInterface(t, values[0]).(bindTestJSONStruct)
	if !reflect.DeepEqual(got, bindTestJSONStruct{}) {
		t.Fatalf("JSON struct field names must match exact bind names; got %#v, want zero value", got)
	}
}

func TestBindJSONContainersUseExactFieldCase(t *testing.T) {
	t.Run("slice", func(t *testing.T) {
		values, err := bindTestInject(t, func(payload []bindTestJSONStruct) {}, []string{"payload"}, nameSources{},
			[]byte(`[{"Name":"alice","Count":3}]`), true)
		if err != nil {
			t.Fatalf("inject JSON slice: %v", err)
		}
		got := bindTestInterface(t, values[0]).([]bindTestJSONStruct)
		if len(got) != 1 || !reflect.DeepEqual(got[0], bindTestJSONStruct{}) {
			t.Fatalf("JSON slice bound wrong-case fields: %#v", got)
		}
	})

	t.Run("map", func(t *testing.T) {
		values, err := bindTestInject(t, func(payload map[string]bindTestJSONStruct) {}, []string{"payload"}, nameSources{},
			[]byte(`{"item":{"Name":"alice","Count":3}}`), true)
		if err != nil {
			t.Fatalf("inject JSON map: %v", err)
		}
		got := bindTestInterface(t, values[0]).(map[string]bindTestJSONStruct)
		if !reflect.DeepEqual(got["item"], bindTestJSONStruct{}) {
			t.Fatalf("JSON map bound wrong-case fields: %#v", got)
		}
	})
}

func TestBindJSONMultipleParametersUseExactStructFieldCase(t *testing.T) {
	body := []byte(`{"payload":{"Name":"alice","Count":3},"id":1}`)
	values, err := bindTestInject(t, func(payload bindTestJSONStruct, id int) {},
		[]string{"payload", "id"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject multi-parameter JSON struct: %v", err)
	}
	if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, bindTestJSONStruct{}) {
		t.Fatalf("multi-parameter JSON struct = %#v, want exact-case zero value", got)
	}
}

func TestBindJSONMultipleParameters(t *testing.T) {
	body := []byte(`{"id":42,"name":"alice","enabled":true,"payload":{"name":"nested","count":5},"unknown":"ignored"}`)
	values, err := bindTestInject(t, func(id int, name string, enabled *bool, payload bindTestJSONStruct, missing int) {},
		[]string{"id", "name", "enabled", "payload", "missing"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject JSON parameters: %v", err)
	}
	want := []any{
		42,
		"alice",
		bindTestPointer(true),
		bindTestJSONStruct{Name: "nested", Count: 5},
		0,
	}
	for i, expected := range want {
		if got := bindTestInterface(t, values[i]); !reflect.DeepEqual(got, expected) {
			t.Errorf("parameter %d = %#v, want %#v", i, got, expected)
		}
	}
}

func TestBindJSONMultipleParameterErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "invalid JSON", body: `{"id":`},
		{name: "array is not an object", body: `[]`},
		{name: "null is not an object", body: `null`},
		{name: "wrong member type", body: `{"id":"not-an-int"}`},
		{name: "earlier duplicate type error", body: `{"id":"bad","id":2}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := bindTestInject(t, func(id int, name string) {}, []string{"id", "name"}, nameSources{}, []byte(tt.body), true)
			if err == nil {
				t.Fatal("injectedParameters() succeeded, want an error")
			}
			if tt.name == "null is not an object" && !errors.Is(err, errMultipleRequire) {
				t.Fatalf("null error = %v, want errMultipleRequire", err)
			}
			if tt.name == "wrong member type" {
				var typeError *json.UnmarshalTypeError
				if !errors.As(err, &typeError) || !strings.Contains(err.Error(), `JSON parameter "id"`) {
					t.Fatalf("type error = %T %v, want wrapped JSON parameter error", err, err)
				}
			}
		})
	}
}

func TestBindJSONDuplicateAndEscapedKeys(t *testing.T) {
	body := []byte(`{"i\u0064":1,"id":2,"name":"a\"b"}`)
	values, err := bindTestInject(t, func(id int, name string) {}, []string{"id", "name"}, nameSources{}, body, true)
	if err != nil {
		t.Fatalf("inject escaped JSON keys: %v", err)
	}
	if got := bindTestInterface(t, values[0]); got != 2 {
		t.Fatalf("duplicate id = %v, want last value 2", got)
	}
	if got := bindTestInterface(t, values[1]); got != `a"b` {
		t.Fatalf("escaped name = %q, want %q", got, `a"b`)
	}
}

func TestBindJSONDuplicateParametersPreserveStandardSemantics(t *testing.T) {
	t.Run("struct members merge", func(t *testing.T) {
		body := []byte(`{"payload":{"name":"alice"},"payload":{"count":2},"id":1}`)
		values, err := bindTestInject(t, func(payload bindTestJSONStruct, id int) {},
			[]string{"payload", "id"}, nameSources{}, body, true)
		if err != nil {
			t.Fatalf("inject duplicate struct members: %v", err)
		}
		want := bindTestJSONStruct{Name: "alice", Count: 2}
		if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("merged struct = %#v, want %#v", got, want)
		}
	})

	t.Run("pointer members merge", func(t *testing.T) {
		body := []byte(`{"payload":{"name":"alice"},"payload":{"count":2},"id":1}`)
		values, err := bindTestInject(t, func(payload *bindTestJSONStruct, id int) {},
			[]string{"payload", "id"}, nameSources{}, body, true)
		if err != nil {
			t.Fatalf("inject duplicate pointer members: %v", err)
		}
		want := &bindTestJSONStruct{Name: "alice", Count: 2}
		if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("merged pointer = %#v, want %#v", got, want)
		}
	})

	t.Run("exact filtering precedes merge", func(t *testing.T) {
		body := []byte(`{"payload":{"Name":"ignored"},"payload":{"name":"alice","count":2},"id":1}`)
		values, err := bindTestInject(t, func(payload bindTestJSONStruct, id int) {},
			[]string{"payload", "id"}, nameSources{}, body, true)
		if err != nil {
			t.Fatalf("inject duplicate exact struct members: %v", err)
		}
		want := bindTestJSONStruct{Name: "alice", Count: 2}
		if got := bindTestInterface(t, values[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("merged exact struct = %#v, want %#v", got, want)
		}
	})

	t.Run("three occurrences preserve order", func(t *testing.T) {
		body := []byte(`{"id":1,"id":2,"id":3}`)
		values, err := bindTestInject(t, func(id int, name string) {},
			[]string{"id", "name"}, nameSources{}, body, true)
		if err != nil {
			t.Fatalf("inject three duplicate members: %v", err)
		}
		if got := bindTestInterface(t, values[0]); got != 3 {
			t.Fatalf("third duplicate id = %v, want 3", got)
		}
	})

	t.Run("escaped duplicate keeps earlier error", func(t *testing.T) {
		body := []byte(`{"i\u0064":"bad","id":2}`)
		_, err := bindTestInject(t, func(id int, name string) {},
			[]string{"id", "name"}, nameSources{}, body, true)
		var typeError *json.UnmarshalTypeError
		if !errors.As(err, &typeError) {
			t.Fatalf("escaped duplicate error = %v, want UnmarshalTypeError", err)
		}
	})
}

func TestBindMissingJSONFieldsValidateZeroValues(t *testing.T) {
	t.Run("single struct", func(t *testing.T) {
		bindTestValidationCalls.Store(0)
		called := false
		e := bindTestEngine(t, http.MethodPost, "/validate", func(value bindTestValidated) string {
			called = true
			return value.Name
		}, nil)
		r := httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader(`{}`))
		r.Header.Set(contentType, applicationJson)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusBadRequest || recorder.Body.String() != bindTestValidationError.Error() {
			t.Fatalf("response = %d %q, want 400 %q", recorder.Code, recorder.Body.String(), bindTestValidationError)
		}
		if called {
			t.Fatal("handler ran after validation failed")
		}
		if calls := bindTestValidationCalls.Load(); calls != 1 {
			t.Fatalf("Validate calls = %d, want 1", calls)
		}
	})

	t.Run("multiple parameters", func(t *testing.T) {
		bindTestValidationCalls.Store(0)
		called := false
		e := bindTestEngine(t, http.MethodPost, "/validate-multi", func(value bindTestValidated, id int) string {
			called = true
			return value.Name
		}, []string{"value", "id"})
		r := httptest.NewRequest(http.MethodPost, "/validate-multi", strings.NewReader(`{"id":7}`))
		r.Header.Set(contentType, applicationJson)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusBadRequest || recorder.Body.String() != bindTestValidationError.Error() {
			t.Fatalf("response = %d %q, want 400 %q", recorder.Code, recorder.Body.String(), bindTestValidationError)
		}
		if called {
			t.Fatal("handler ran after validation failed")
		}
		if calls := bindTestValidationCalls.Load(); calls != 1 {
			t.Fatalf("Validate calls = %d, want 1", calls)
		}
	})
}

func TestBindNilPointerSkipsValidation(t *testing.T) {
	bindTestValidationCalls.Store(0)
	called := false
	e := bindTestEngine(t, http.MethodPost, "/nil", func(value *bindTestValidated, id int) string {
		called = true
		if value != nil {
			t.Fatalf("missing JSON member produced %#v, want nil", value)
		}
		return "nil"
	}, []string{"value", "id"})
	r := httptest.NewRequest(http.MethodPost, "/nil", strings.NewReader(`{"id":7}`))
	r.Header.Set(contentType, applicationJson)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "nil" || !called {
		t.Fatalf("response = %d %q, called=%v; want 200 nil, called=true", recorder.Code, recorder.Body.String(), called)
	}
	if calls := bindTestValidationCalls.Load(); calls != 0 {
		t.Fatalf("Validate calls = %d, want 0 for nil pointer", calls)
	}
}

func TestBindValidationRunsAfterPresentValues(t *testing.T) {
	bindTestValidationCalls.Store(0)
	e := bindTestEngine(t, http.MethodPost, "/validate", func(value bindTestValidated) string {
		return value.Name
	}, nil)
	r := httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader("name=alice"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "alice" {
		t.Fatalf("response = %d %q, want 200 alice", recorder.Code, recorder.Body.String())
	}
	if calls := bindTestValidationCalls.Load(); calls != 1 {
		t.Fatalf("Validate calls = %d, want 1", calls)
	}
}

func TestBindValidationFailureIsLogged(t *testing.T) {
	e := bindTestEngine(t, http.MethodPost, "/validate", func(value bindTestValidated) string {
		return value.Name
	}, nil)
	capture := &logTestCaptureLogger{}
	logTestStoreLogger(e, capture)
	r := httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader("name="))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("response = %d, want 400", recorder.Code)
	}
	if len(capture.records) != 1 || capture.records[0].msg != "request validation failed" {
		t.Fatalf("validation logs = %#v, want one request validation failed record", capture.records)
	}
}

func TestBindValidationLoggerPanicInvokesFatal(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	fatalCalls := logTestCaptureFatal(t)
	e := bindTestEngine(t, http.MethodPost, "/validate", func(value bindTestValidated) string {
		return value.Name
	}, nil)
	logTestStoreLogger(e, &logTestPanicLogger{})
	r := httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader("name="))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	var recovered any
	logTestCaptureStderr(t, func() { recovered = logTestPanicValue(func() { e.ServeHTTP(recorder, r) }) })
	if recovered != nil {
		t.Fatalf("validation logger panic = %T %v, want fatal hook without panic", recovered, recovered)
	}
	logTestRequireFatal(t, fatalCalls)
}

func TestBindBindingLoggerPanicInvokesFatal(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	fatalCalls := logTestCaptureFatal(t)
	e := bindTestEngine(t, http.MethodPost, "/bind", func(id int) string { return "" }, []string{"id"})
	logTestStoreLogger(e, &logTestPanicLogger{})
	r := httptest.NewRequest(http.MethodPost, "/bind", strings.NewReader("id=not-an-int"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	var recovered any
	logTestCaptureStderr(t, func() { recovered = logTestPanicValue(func() { e.ServeHTTP(recorder, r) }) })
	if recovered != nil {
		t.Fatalf("binding logger panic = %T %v, want fatal hook without panic", recovered, recovered)
	}
	logTestRequireFatal(t, fatalCalls)
}

func TestBindFileHeaderShapes(t *testing.T) {
	headers := []*multipart.FileHeader{
		{Filename: "first.txt", Size: 3},
		{Filename: "second.txt", Size: 4},
	}
	tests := []struct {
		name string
		typ  reflect.Type
		want any
	}{
		{name: "value takes first", typ: reflect.TypeFor[multipart.FileHeader](), want: *headers[0]},
		{name: "pointer takes first", typ: reflect.TypeFor[*multipart.FileHeader](), want: headers[0]},
		{name: "pointer slice preserves order", typ: reflect.TypeFor[[]*multipart.FileHeader](), want: headers},
		{name: "value slice preserves order", typ: reflect.TypeFor[[]multipart.FileHeader](), want: []multipart.FileHeader{*headers[0], *headers[1]}},
		{name: "missing value", typ: reflect.TypeFor[multipart.FileHeader](), want: multipart.FileHeader{}},
		{name: "missing pointer", typ: reflect.TypeFor[*multipart.FileHeader](), want: (*multipart.FileHeader)(nil)},
		{name: "missing pointer slice", typ: reflect.TypeFor[[]*multipart.FileHeader](), want: ([]*multipart.FileHeader)(nil)},
		{name: "missing value slice", typ: reflect.TypeFor[[]multipart.FileHeader](), want: ([]multipart.FileHeader)(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := headers
			if strings.HasPrefix(tt.name, "missing") {
				source = nil
			}
			got, err := bindFileHeaders(tt.typ, source)
			if err != nil {
				t.Fatalf("bindFileHeaders() error = %v", err)
			}
			if value := bindTestInterface(t, got); !reflect.DeepEqual(value, tt.want) {
				t.Fatalf("bindFileHeaders() = %#v, want %#v", value, tt.want)
			}
		})
	}
}

func TestBindRecursiveStructForm(t *testing.T) {
	if !*bindTestRecursiveChild {
		executable, err := os.Executable()
		if err != nil {
			t.Fatalf("find test executable: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, executable,
			"-test.run=^TestBindRecursiveStructFormSubprocess$",
			"-gbl-bind-recursive-child",
			"-test.count=1",
			"-test.timeout=15s",
			"-test.v",
		)
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			var diagnostics []string
			for _, line := range strings.Split(string(output), "\n") {
				if strings.Contains(line, "stack overflow") || strings.Contains(line, "TestBindRecursiveStructFormSubprocess") {
					diagnostics = append(diagnostics, line)
				}
			}
			if len(diagnostics) > 4 {
				diagnostics = diagnostics[:4]
			}
			if len(diagnostics) == 0 {
				diagnostics = append(diagnostics, "child exited without a recognizable stack-overflow diagnostic")
			}
			t.Fatalf("recursive struct form subprocess failed (stack overflow must be fixed, not ignored): %v\nchild diagnostics:\n%s", runErr, strings.Join(diagnostics, "\n"))
		}
		if text := string(output); !strings.Contains(text, "--- PASS: TestBindRecursiveStructFormSubprocess") ||
			!strings.Contains(text, "GBL_SUBPROCESS_OK:TestBindRecursiveStructFormSubprocess") {
			t.Fatalf("recursive struct form child did not complete: %s", text)
		}
		return
	}
	t.Fatal("parent-only recursive struct test ran in the child process")
}

func TestBindRecursiveStructFormSubprocess(t *testing.T) {
	if !*bindTestRecursiveChild {
		t.Skip("subprocess helper; run by TestBindRecursiveStructForm")
	}

	debug.SetMaxStack(8 << 20)
	got, err := bindFormParameter(reflect.TypeFor[bindTestRecursiveNode](), "node", &nameSources{})
	if err != nil {
		t.Fatalf("missing recursive struct must bind to its zero value: %v", err)
	}
	want := reflect.Zero(reflect.TypeFor[bindTestRecursiveNode]()).Interface()
	if value := bindTestInterface(t, got); !reflect.DeepEqual(value, want) {
		t.Fatalf("missing recursive struct = %#v, want %#v", value, want)
	}
	fmt.Println("GBL_SUBPROCESS_OK:TestBindRecursiveStructFormSubprocess")
}

// CorrectnessEmbedded is an exported embedding fixture so promoted fields are
// settable through reflection just as they are for application handlers.
type CorrectnessEmbedded struct {
	Value   int    `json:"value"`
	Default string `json:",omitempty"`
	Ignored string `json:"-"`
}

// CorrectnessEmbedding exercises promotion through an embedded struct value.
type CorrectnessEmbedding struct {
	CorrectnessEmbedded
}

// CorrectnessNoTagEmbedded supplies default bind names without JSON tags.
type CorrectnessNoTagEmbedded struct {
	Value int
	Label string
}

// CorrectnessNoTagEmbedding promotes untagged embedded fields.
type CorrectnessNoTagEmbedding struct {
	CorrectnessNoTagEmbedded
}

// CorrectnessPointerEmbedding exercises promotion through an embedded pointer.
type CorrectnessPointerEmbedding struct {
	*CorrectnessEmbedded
}

// CorrectnessNamedEmbedding gives an anonymous struct its own object member.
type CorrectnessNamedEmbedding struct {
	CorrectnessEmbedded `json:"boxed"`
}

// CorrectnessIgnoredEmbedding suppresses an anonymous struct and its fields.
type CorrectnessIgnoredEmbedding struct {
	CorrectnessEmbedded `json:"-"`
}

// CorrectnessLeft and CorrectnessRight claim the same JSON member at one depth.
type CorrectnessLeft struct {
	Left   int    `json:"left"`
	Shared string `json:"shared"`
}

// CorrectnessRight conflicts with CorrectnessLeft.Shared.
type CorrectnessRight struct {
	Right  int `json:"right"`
	Shared int `json:"shared"`
}

// CorrectnessBindCaseConflict has distinct exact names in one SimpleFold cycle.
type CorrectnessBindCaseConflict struct {
	Name string
	NAME string
}

// CorrectnessBindUnicodeFoldConflict uses the Kelvin sign's ASCII fold cycle.
type CorrectnessBindUnicodeFoldConflict struct {
	K      string `json:"k"`
	Kelvin string `json:"K"`
}

// CorrectnessBindDirectTagConflict is ambiguous in the flat form namespace even
// though JSON alone would give the explicit tag priority.
type CorrectnessBindDirectTagConflict struct {
	Value int
	Other string `json:"value"`
}

// CorrectnessBindFoldLeft contributes one member of a Unicode fold cycle.
type CorrectnessBindFoldLeft struct {
	K int `json:"k"`
}

// CorrectnessBindFoldRight contributes the other member of that fold cycle.
type CorrectnessBindFoldRight struct {
	Kelvin int `json:"K"`
}

// CorrectnessBindEmbeddedFoldConflict has equal-depth promoted fold collisions.
type CorrectnessBindEmbeddedFoldConflict struct {
	CorrectnessBindFoldLeft
	CorrectnessBindFoldRight
}

// CorrectnessBindRecursiveEmbedding exercises cycle detection in promotion.
type CorrectnessBindRecursiveEmbedding struct {
	Value int
	*CorrectnessBindRecursiveEmbedding
}

// correctnessBindDuplicateType builds duplicate exact tags dynamically so vet
// does not reject the intentionally ambiguous fixture.
func correctnessBindDuplicateType() reflect.Type {
	return reflect.StructOf([]reflect.StructField{
		{Name: "First", Type: reflect.TypeFor[int](), Tag: `json:"shared"`},
		{Name: "Second", Type: reflect.TypeFor[string](), Tag: `json:"shared"`},
	})
}

// correctnessConflictType builds two equally shallow tagged claims dynamically
// so the fixture does not trip the structtag vet analyzer.
func correctnessConflictType() reflect.Type {
	return reflect.StructOf([]reflect.StructField{
		{Name: "CorrectnessLeft", Type: reflect.TypeFor[CorrectnessLeft](), Anonymous: true},
		{Name: "CorrectnessRight", Type: reflect.TypeFor[CorrectnessRight](), Anonymous: true},
	})
}

// CorrectnessShallow lets its direct member dominate an embedded claim.
type CorrectnessShallow struct {
	Shared bool `json:"shared"`
	CorrectnessLeft
}

// CorrectnessPromotedEmbedded contributes fields without claiming its own form key.
type CorrectnessPromotedEmbedded struct {
	Value int `json:"value"`
}

// CorrectnessEmbeddedNameCollision has a direct tag matching the embedded type name.
type CorrectnessEmbeddedNameCollision struct {
	CorrectnessPromotedEmbedded
	Other string `json:"correctnessPromotedEmbedded"`
}

// CorrectnessDeep carries the embedded value through another struct level.
type CorrectnessDeep struct {
	CorrectnessEmbedding
}

// CorrectnessMiddle adds one more promotion level.
type CorrectnessMiddle struct {
	CorrectnessDeep
}

// CorrectnessShallowDeep lets a direct member dominate a deeper promoted one.
type CorrectnessShallowDeep struct {
	Value int `json:"value"`
	CorrectnessMiddle
}

// CorrectnessUntaggedLeft contributes an untagged value member.
type CorrectnessUntaggedLeft struct {
	Value int
}

// CorrectnessTaggedRight contributes a tagged value member at the same depth.
type CorrectnessTaggedRight struct {
	Other string `json:"value"`
}

// CorrectnessTagPriority gives the tagged same-depth claim priority.
type CorrectnessTagPriority struct {
	CorrectnessUntaggedLeft
	CorrectnessTaggedRight
}

// correctnessHiddenInt is an unexported anonymous non-struct embedding.
type correctnessHiddenInt int

type correctnessHiddenEmbedded struct {
	Value int `json:"value"`
}

// CorrectnessHiddenPointerEmbedding cannot allocate its unexported embedded pointer.
type CorrectnessHiddenPointerEmbedding struct {
	*correctnessHiddenEmbedded
}

// correctnessDeepHiddenPointerEmbedding reaches the same unexported embedded
// pointer through another anonymous struct, one level below the candidate root.
type correctnessDeepHiddenPointerEmbedding struct {
	correctnessDeepHiddenMiddle
}

// correctnessDeepHiddenMiddle is the deeper anonymous struct holding the
// unexported embedded pointer.
type correctnessDeepHiddenMiddle struct {
	*correctnessHiddenEmbedded
}

type correctnessEndlessPointer *correctnessEndlessPointer

type correctnessEndlessPointerHolder struct {
	Next correctnessEndlessPointer
}

// CorrectnessHiddenFields mixes unexported fields with one visible member.
type CorrectnessHiddenFields struct {
	correctnessHiddenInt
	hidden  int
	Visible int `json:"visible"`
}

// CorrectnessPromotionShared is reached at two different promotion depths.
type CorrectnessPromotionShared struct {
	Value int `json:"value"`
}

// CorrectnessPromotionLeft reaches the shared type at the shallower depth.
type CorrectnessPromotionLeft struct {
	CorrectnessPromotionShared
}

// CorrectnessPromotionMiddle reaches the same type through another level.
type CorrectnessPromotionMiddle struct {
	CorrectnessPromotionShared
}

// CorrectnessPromotionRight delays the second path to the shared type.
type CorrectnessPromotionRight struct {
	CorrectnessPromotionMiddle
}

// correctnessPromotionRevisitType builds two promotion paths dynamically so the
// intentional duplicate JSON tag does not trip the structtag vet analyzer.
func correctnessPromotionRevisitType() reflect.Type {
	return reflect.StructOf([]reflect.StructField{
		{Name: "CorrectnessPromotionLeft", Type: reflect.TypeFor[CorrectnessPromotionLeft](), Anonymous: true},
		{Name: "CorrectnessPromotionRight", Type: reflect.TypeFor[CorrectnessPromotionRight](), Anonymous: true},
	})
}

// CorrectnessRepeatedShared is embedded through two equally shallow paths.
type CorrectnessRepeatedShared struct {
	Value int `json:"value"`
}

// CorrectnessRepeatedLeft supplies the first path to the repeated type.
type CorrectnessRepeatedLeft struct {
	CorrectnessRepeatedShared
}

// CorrectnessRepeatedRight supplies the second path to the repeated type.
type CorrectnessRepeatedRight struct {
	CorrectnessRepeatedShared
}

// correctnessRepeatedEmbeddingType builds the intentionally ambiguous repeated
// paths dynamically so vet does not reject the fixture's duplicate JSON tag.
func correctnessRepeatedEmbeddingType() reflect.Type {
	return reflect.StructOf([]reflect.StructField{
		{Name: "CorrectnessRepeatedLeft", Type: reflect.TypeFor[CorrectnessRepeatedLeft](), Anonymous: true},
		{Name: "CorrectnessRepeatedRight", Type: reflect.TypeFor[CorrectnessRepeatedRight](), Anonymous: true},
	})
}

// correctnessDeepRepeatedEmbeddingType builds the ambiguous paths dynamically for vet.
func correctnessDeepRepeatedEmbeddingType() reflect.Type {
	type Leaf struct {
		Value int `json:"value"`
	}
	type Mid struct{ Leaf }
	type Left struct{ Mid }
	type Right struct{ Mid }
	return reflect.StructOf([]reflect.StructField{
		{Name: "Left", Type: reflect.TypeFor[Left](), Anonymous: true},
		{Name: "Right", Type: reflect.TypeFor[Right](), Anonymous: true},
	})
}

// CorrectnessJSONItem is the leaf shape used by container filtering tests.
type CorrectnessJSONItem struct {
	Value int `json:"value"`
}

type correctnessFlatExact struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Active bool    `json:"active"`
	Score  float64 `json:"score"`
	Count  uint16  `json:"count"`
}

type correctnessFlatStringTag struct {
	Value int `json:"value,string"`
}

type correctnessFlatText string

func (v *correctnessFlatText) UnmarshalText(data []byte) error {
	*v = correctnessFlatText(data)
	return nil
}

type correctnessFlatTextUnmarshal struct {
	Value correctnessFlatText `json:"value"`
}

// CorrectnessJSONCustom owns its case-sensitive JSON representation.
type CorrectnessJSONCustom struct {
	Seen map[string]json.RawMessage
}

// correctnessJSONPathCustomAndValue combines a custom-decoder leaf with a
// ordinary text leaf for path-override branch coverage.
type correctnessJSONPathCustomAndValue struct {
	Custom CorrectnessJSONCustom `json:"custom"`
	Value  int                   `json:"value"`
}

type correctnessJSONPathDeepHolder struct {
	Nested *CorrectnessJSONItem `json:"nested"`
}

type correctnessJSONPathEndlessHolder struct {
	Endless correctnessEndlessJSONPointer `json:"endless"`
}

// UnmarshalJSON records the original member names for the custom-decoder check.
func (v *CorrectnessJSONCustom) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &v.Seen)
}

type correctnessEndlessJSONPointer *correctnessEndlessJSONPointer

type correctnessRecursiveJSONSlice []correctnessRecursiveJSONSlice

// CorrectnessJSONContainers covers every recursive container binder shape.
type CorrectnessJSONContainers struct {
	Map    map[string]CorrectnessJSONItem `json:"map"`
	Slice  []CorrectnessJSONItem          `json:"slice"`
	Array  [2]CorrectnessJSONItem         `json:"array"`
	Custom CorrectnessJSONCustom          `json:"custom"`
	Bytes  []byte                         `json:"bytes"`
}

// CorrectnessRecursiveNode is a recursive form-binding target with a leaf.
type CorrectnessRecursiveNode struct {
	Value int                       `json:"value"`
	Next  *CorrectnessRecursiveNode `json:"next"`
}

// CorrectnessRecursiveFileNode has an uploaded-file leaf and a recursive edge.
type CorrectnessRecursiveFileNode struct {
	Upload multipart.FileHeader          `json:"upload"`
	Next   *CorrectnessRecursiveFileNode `json:"next"`
}

// CorrectnessLeafBranch supplies a non-recursive nested leaf for allocation probes.
type CorrectnessLeafBranch struct {
	Value int `json:"value"`
}

// CorrectnessNestedRecursiveNode reaches its leaf through another struct.
type CorrectnessNestedRecursiveNode struct {
	Branch CorrectnessLeafBranch           `json:"branch"`
	Next   *CorrectnessNestedRecursiveNode `json:"next"`
}

// CorrectnessDeepNode is recursively nested for filter correctness and benchmarks.
type CorrectnessDeepNode struct {
	Value int                  `json:"value"`
	Next  *CorrectnessDeepNode `json:"next"`
}

// correctnessFilteredSink keeps benchmark rewrite results observable.
var correctnessFilteredSink []byte

// correctnessNeedsExactSink keeps allocation-test detection results observable.
var correctnessNeedsExactSink bool

// TestJSONVisitorsLeadingWhitespaceAndEmptyContainers guards the scanner start
// offsets, including empty containers surrounded by JSON whitespace.
func TestJSONVisitorsLeadingWhitespaceAndEmptyContainers(t *testing.T) {
	data := []byte(" \t\r\n { \"value\" : 1, \"nested\" : { \"flag\": true }, \"empty\": {} } \n")
	var names []string
	var values []string
	stopped := visitJSONObject(data, func(name string, _, value []byte) bool {
		names = append(names, name)
		values = append(values, string(value))
		return false
	})
	if stopped {
		t.Fatal("complete object visit reported an early stop")
	}
	if want := []string{"value", "nested", "empty"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("visited names = %#v, want %#v", names, want)
	}
	if want := []string{"1", `{ "flag": true }`, `{}`}; !reflect.DeepEqual(values, want) {
		t.Fatalf("visited values = %#v, want %#v", values, want)
	}

	visits := 0
	stopped = visitJSONObject(data, func(string, []byte, []byte) bool {
		visits++
		return visits == 2
	})
	if !stopped || visits != 2 {
		t.Fatalf("object early stop = (%v, %d), want (true, 2)", stopped, visits)
	}

	for _, tc := range []struct {
		input  string
		object bool
	}{
		{input: " \n\t {} \r", object: true},
		{input: " \t\r\n[] \n"},
	} {
		visits = 0
		if tc.object {
			stopped = visitJSONObject([]byte(tc.input), func(string, []byte, []byte) bool {
				visits++
				return false
			})
		} else {
			stopped = visitJSONArray([]byte(tc.input), func([]byte) bool {
				visits++
				return false
			})
		}
		if stopped || visits != 0 {
			t.Fatalf("empty container %q = (%v, %d), want (false, 0)", tc.input, stopped, visits)
		}
	}

	if got := string(filterExactJSONValue([]byte(" \n {} \t"), reflect.TypeFor[CorrectnessJSONItem]())); got != `{}` {
		t.Fatalf("filtered empty object = %q, want {}", got)
	}
	if got := string(filterExactJSONValue([]byte(" \n [ ] \t"), reflect.TypeFor[[]CorrectnessJSONItem]())); got != `[]` {
		t.Fatalf("filtered empty array = %q, want []", got)
	}
	if !jsonNeedsExactFilter(data, reflect.TypeFor[CorrectnessJSONItem]()) {
		t.Fatal("leading-whitespace object with unknown members did not request filtering")
	}
}

// TestJSONWalkersRejectOtherShapes checks empty, scalar and opposite-container
// inputs without invoking either visitor.
func TestJSONWalkersRejectOtherShapes(t *testing.T) {
	visits := 0
	for _, input := range []string{"", " \t\r\n", "null", "[]"} {
		if walkJSONObject([]byte(input), func([]byte, []byte) bool {
			visits++
			return false
		}) {
			t.Fatalf("walkJSONObject(%q) accepted a non-object", input)
		}
	}
	for _, input := range []string{"", " \t\r\n", "null", "{}"} {
		if walkJSONArray([]byte(input), func([]byte) bool {
			visits++
			return false
		}) {
			t.Fatalf("walkJSONArray(%q) accepted a non-array", input)
		}
	}
	if visits != 0 {
		t.Fatalf("rejected inputs invoked visitors %d times", visits)
	}
	for _, tc := range []struct {
		input string
		want  byte
	}{
		{input: " \n\t", want: 0},
		{input: " \n {", want: '{'},
		{input: "\r [", want: '['},
		{input: " null", want: 'n'},
	} {
		if got := jsonFirstNonSpace([]byte(tc.input)); got != tc.want {
			t.Errorf("jsonFirstNonSpace(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// TestJSONExactParserScalarsAndShapeMismatch checks raw-value retention and the
// parser offset after scalars, mismatched containers and trailing whitespace.
func TestFlatExactJSONDecoderMatchesSlowPath(t *testing.T) {
	typ := reflect.TypeFor[correctnessFlatExact]()
	plan := flatExactPlanOf(typ)
	if !plan.ok {
		t.Fatal("flat scalar struct did not get a fast plan")
	}
	for _, tc := range []struct {
		name    string
		body    string
		fastOK  bool
		wantErr bool
	}{
		{name: "exact", body: ` {"id":7,"name":"alice","active":true,"score":1.5,"count":9} `, fastOK: true},
		{name: "empty object", body: `{}`, fastOK: true},
		{name: "false bool", body: `{"id":7,"name":"alice","active":false,"score":1.5,"count":9}`, fastOK: true},
		{name: "unknown wrong case", body: `{"ID":99,"id":7,"Name":"ignored","name":"alice","active":true,"score":1.5,"count":9}`, fastOK: true},
		{name: "unknown nested value", body: `{"other":{"a":[1,true,null]},"id":7,"name":"alice","active":true,"score":1.5,"count":9}`, fastOK: true},
		{name: "escaped key", body: `{"\u0069d":7,"name":"alice","active":true,"score":1.5,"count":9}`, fastOK: true},
		{name: "null scalar", body: `{"id":null,"name":"alice","active":true,"score":1.5,"count":9}`, fastOK: true},
		{name: "duplicate exact key", body: `{"id":1,"id":2,"name":"alice","active":true,"score":1.5,"count":9}`},
		{name: "type error before valid duplicate", body: `{"id":"bad","id":2,"name":"alice","active":true,"score":1.5,"count":9}`, wantErr: true},
		{name: "string type mismatch", body: `{"id":7,"name":1,"active":true,"score":1.5,"count":9}`, wantErr: true},
		{name: "bool type mismatch", body: `{"id":7,"name":"alice","active":"yes","score":1.5,"count":9}`, wantErr: true},
		{name: "int invalid number", body: `{"id":x,"name":"alice","active":true,"score":1.5,"count":9}`, wantErr: true},
		{name: "int overflow", body: `{"id":999999999999999999999999,"name":"alice","active":true,"score":1.5,"count":9}`, wantErr: true},
		{name: "uint invalid number", body: `{"id":7,"name":"alice","active":true,"score":1.5,"count":x}`, wantErr: true},
		{name: "uint overflow", body: `{"id":7,"name":"alice","active":true,"score":1.5,"count":70000}`, wantErr: true},
		{name: "float invalid number", body: `{"id":7,"name":"alice","active":true,"score":x,"count":9}`, wantErr: true},
		{name: "float overflow", body: `{"id":7,"name":"alice","active":true,"score":1e9999,"count":9}`, wantErr: true},
		{name: "missing colon", body: `{"id" 1}`, wantErr: true},
		{name: "invalid delimiter", body: `{"id":1 "name":"alice"}`, wantErr: true},
		{name: "truncated object", body: `{"id":1`, wantErr: true},
		{name: "trailing data", body: `{}x`, wantErr: true},
		{name: "invalid UTF-8 key", body: "{\"\xff\":1}"},
		{name: "invalid JSON", body: `{"id":`, wantErr: true},
		{name: "truncated unknown value", body: `{"unknown":`, wantErr: true},
		{name: "truncated unknown array", body: `{"unknown":[`, wantErr: true},
		{name: "truncated unknown object", body: `{"unknown":{"x":`, wantErr: true},
		{name: "shape mismatch", body: `[]`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.body)
			_, fastOK := decodeFlatJSONExact(plan, data)
			if fastOK != tc.fastOK {
				t.Fatalf("fast decoder success = %t, want %t", fastOK, tc.fastOK)
			}
			got, gotErr := decodeJSONExactStruct(typ, data)
			filtered := filterJSONExactForType(typ, data)
			want := reflect.New(typ)
			wantErr := json.Unmarshal(filtered, want.Interface())
			if (gotErr != nil) != tc.wantErr || (wantErr != nil) != tc.wantErr {
				t.Fatalf("errors = (%v, %v), want error = %t", gotErr, wantErr, tc.wantErr)
			}
			if gotErr != nil {
				if gotErr.Error() != wantErr.Error() {
					t.Fatalf("error = %v, want %v", gotErr, wantErr)
				}
				return
			}
			if !reflect.DeepEqual(got.Interface(), want.Elem().Interface()) {
				t.Fatalf("value = %#v, want %#v", got.Interface(), want.Elem().Interface())
			}
		})
	}

	depthParser := jsonExactParser{data: []byte("{}"), depth: maxJSONNestingDepth}
	if depthParser.decodeFlatObject(plan, reflect.New(typ).Elem()) {
		t.Fatal("flat decoder accepted excessive nesting")
	}
	if (&jsonExactParser{data: []byte("[1]")}).decodeFlatScalar(reflect.TypeFor[[]int](), reflect.Value{}) {
		t.Fatal("flat scalar decoder accepted an unsupported kind")
	}
	if (&jsonExactParser{data: []byte("{}"), index: 2}).validRawValue() {
		t.Fatal("raw JSON value decoder accepted EOF")
	}
	if (&jsonExactParser{}).decodeFlatScalar(reflect.TypeFor[int](), reflect.New(reflect.TypeFor[int]()).Elem()) {
		t.Fatal("flat scalar decoder accepted EOF")
	}

	for _, unsupported := range []reflect.Type{
		reflect.TypeFor[correctnessFlatStringTag](),
		reflect.TypeFor[correctnessFlatTextUnmarshal](),
		reflect.TypeFor[CorrectnessJSONCustom](),
		reflect.TypeFor[struct {
			Value json.Number `json:"value"`
		}](),
		reflect.StructOf([]reflect.StructField{
			{Name: "First", Type: reflect.TypeFor[string](), Tag: `json:"value"`},
			{Name: "Second", Type: reflect.TypeFor[string](), Tag: `json:"value"`},
		}),
		reflect.TypeFor[struct {
			Nested CorrectnessJSONItem `json:"nested"`
		}](),
	} {
		if flatExactPlanOf(unsupported).ok {
			t.Fatalf("unsupported type %v got a flat fast plan", unsupported)
		}
	}
}

func TestJSONExactParserScalarsAndShapeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		typ   reflect.Type
		want  string
	}{
		{name: "number", input: " \n -12.5e+2 \t\r\n", typ: reflect.TypeFor[int](), want: "-12.5e+2"},
		{name: "string", input: " \n \"a,b:}]\" \t", typ: reflect.TypeFor[string](), want: `"a,b:}]"`},
		{name: "null", input: " null \r\n", typ: reflect.TypeFor[*int](), want: "null"},
		{name: "object for slice", input: " \t { \"Value\" : 1 } \r\n", typ: reflect.TypeFor[[]CorrectnessJSONItem](), want: `{ "Value" : 1 }`},
		{name: "array for struct", input: " [ {\"Value\":1} ] ", typ: reflect.TypeFor[CorrectnessJSONItem](), want: `[ {"Value":1} ]`},
		{name: "custom decoder", input: " {\"Value\":1} ", typ: reflect.TypeFor[CorrectnessJSONCustom](), want: `{"Value":1}`},
		{name: "byte slice", input: " [1,2] ", typ: reflect.TypeFor[[]byte](), want: `[1,2]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.input)
			var out bytes.Buffer
			parser := jsonExactParser{data: data}
			if parser.parse(tc.typ, &out) {
				t.Fatal("raw value requested exact filtering")
			}
			if parser.index != len(data) {
				t.Fatalf("parser index = %d, want %d", parser.index, len(data))
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("parsed value = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestJSONExactParserDefensiveBoundaries checks that empty input and a nil target
// return without advancing or writing, rather than indexing past the input.
func TestJSONExactParserDefensiveBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		typ  reflect.Type
	}{
		{name: "empty input", typ: reflect.TypeFor[int]()},
		{name: "nil target", data: []byte(`{"value":1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			parser := jsonExactParser{data: tc.data}
			if parser.value(tc.typ, &out) {
				t.Fatal("defensive boundary requested filtering")
			}
			if parser.index != 0 || out.Len() != 0 {
				t.Fatalf("defensive boundary advanced to %d and wrote %q", parser.index, out.String())
			}
		})
	}
}

// TestJSONExactParserUnterminatedKey covers the scanner's direct-call fallback;
// validated request input always takes the closing-quote path instead.
func TestJSONExactParserUnterminatedKey(t *testing.T) {
	data := []byte(`"unterminated`)
	parser := jsonExactParser{data: data}
	rawKey, escaped := parser.scanKey()
	if escaped || string(rawKey) != string(data) || parser.index != len(data) {
		t.Fatalf("unterminated key = (%q, %t, %d), want (%q, false, %d)",
			rawKey, escaped, parser.index, data, len(data))
	}
}

// TestJSONExactParserContainerBoundaries checks whitespace around commas and
// colons, including commas after discarded members and shape-mismatched elements.
func TestJSONTypeNeedsExactFilterBoundaries(t *testing.T) {
	tests := []struct {
		name string
		typ  reflect.Type
		want bool
	}{
		{name: "struct", typ: reflect.TypeFor[CorrectnessJSONItem](), want: true},
		{name: "slice of structs", typ: reflect.TypeFor[[]CorrectnessJSONItem](), want: true},
		{name: "map of structs", typ: reflect.TypeFor[map[string]CorrectnessJSONItem](), want: true},
		{name: "bytes", typ: reflect.TypeFor[[]byte](), want: false},
		{name: "scalar", typ: reflect.TypeFor[int](), want: false},
		{name: "custom decoder", typ: reflect.TypeFor[CorrectnessJSONCustom](), want: false},
		{name: "endless pointer", typ: reflect.TypeFor[correctnessEndlessJSONPointer](), want: false},
		{name: "recursive slice", typ: reflect.TypeFor[correctnessRecursiveJSONSlice](), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jsonTypeNeedsExactFilter(tt.typ); got != tt.want {
				t.Fatalf("jsonTypeNeedsExactFilter(%s) = %t, want %t", tt.typ, got, tt.want)
			}
		})
	}
	if got := jsonKeyIndexString([]string{"name"}, "missing"); got != -1 {
		t.Fatalf("jsonKeyIndexString miss = %d, want -1", got)
	}
}

func TestJSONKeyTableRawLookupAllocations(t *testing.T) {
	keys := []string{"id", "name", "enabled", "city", "country", "email", "phone", "status", "role"}
	table := buildJSONKeyTable(keys)
	raw := []byte("role")
	var index int
	allocations := testing.AllocsPerRun(100, func() {
		index = jsonKeyIndexTable(table, raw)
	})
	if index != len(keys)-1 {
		t.Fatalf("raw JSON key lookup = %d, want %d", index, len(keys)-1)
	}
	if allocations != 0 {
		t.Fatalf("string(rawKey) map lookup allocations = %.0f, want 0", allocations)
	}
}

func TestJSONPathOverrideHelperBranches(t *testing.T) {
	intType := reflect.TypeFor[int]()
	itemType := reflect.TypeFor[CorrectnessJSONItem]()
	dummyFields := []structField{{index: []int{0}, name: "value", typ: intType}}
	path := nameSources{path: testPathValues(map[string]string{"value": "8"})}

	if err := applyJSONPathOverrides(itemType, reflect.New(itemType).Elem(), nil, &path); err != nil {
		t.Fatalf("empty field list: %v", err)
	}
	if err := applyJSONPathOverrides(itemType, reflect.New(itemType).Elem(), dummyFields, &nameSources{}); err != nil {
		t.Fatalf("empty path: %v", err)
	}
	if err := applyJSONPathOverrides(intType, reflect.New(intType).Elem(), dummyFields, &path); err != nil {
		t.Fatalf("non-struct target: %v", err)
	}
	endlessType := reflect.TypeFor[correctnessEndlessJSONPointer]()
	if err := applyJSONPathOverrides(endlessType, reflect.New(endlessType).Elem(), dummyFields, &path); err != nil {
		t.Fatalf("endless pointer target: %v", err)
	}
	customType := reflect.TypeFor[CorrectnessJSONCustom]()
	if err := applyJSONPathOverrides(customType, reflect.New(customType).Elem(),
		structFieldsOf(customType), &nameSources{path: testPathValues(map[string]string{"seen": "x"})}); err != nil {
		t.Fatalf("custom-decoder target: %v", err)
	}
	if _, err := jsonPathStructValue(reflect.ValueOf(1)); err == nil {
		t.Fatal("non-struct path value succeeded")
	}
	if _, err := jsonPathStructValue(reflect.New(endlessType).Elem()); err == nil {
		t.Fatal("endless pointer path value succeeded")
	}
	if err := applyJSONPathOverrides(itemType, reflect.ValueOf(1), structFieldsOf(itemType), &path); err == nil {
		t.Fatal("mismatched root path value succeeded")
	}
	if err := applyJSONPathOverrides(itemType, reflect.New(itemType).Elem(), structFieldsOf(itemType),
		&nameSources{path: testPathValues(map[string]string{"missing": "x"})}); err != nil {
		t.Fatalf("unmatched root path: %v", err)
	}
	deepType := itemType
	for range maxTypePointerDepth {
		deepType = reflect.StructOf([]reflect.StructField{{Name: "Nested", Type: deepType}})
	}
	if err := applyJSONPathOverrides(deepType, reflect.New(deepType).Elem(), structFieldsOf(deepType), &path); err == nil {
		t.Fatal("root target depth overflow succeeded")
	}

	t.Run("target recursion and bounds", func(t *testing.T) {
		recursiveType := reflect.TypeFor[CorrectnessRecursiveNode]()
		state := &formBindState{}
		matched, err := jsonPathTargetsStruct(recursiveType, structFieldsOf(recursiveType),
			&nameSources{path: testPathValues(map[string]string{"missing": "x"})}, state)
		if err != nil || matched {
			t.Fatalf("recursive target probe = (%t, %v), want (false, nil)", matched, err)
		}

		full := &formBindState{size: maxTypePointerDepth}
		for i := range full.active {
			full.active[i] = intType
		}
		if _, err := jsonPathTargetsStruct(itemType, structFieldsOf(itemType), &path, full); err == nil {
			t.Fatal("target depth overflow succeeded")
		}

		deepType := reflect.TypeFor[correctnessJSONPathDeepHolder]()
		deepState := &formBindState{size: maxTypePointerDepth - 1}
		for i := range deepState.active[:deepState.size] {
			deepState.active[i] = intType
		}
		if _, err := jsonPathTargetsStruct(deepType, structFieldsOf(deepType), &path, deepState); err == nil {
			t.Fatal("nested target depth overflow succeeded")
		}
	})

	t.Run("target skips custom and endless fields", func(t *testing.T) {
		customHolderType := reflect.TypeFor[correctnessJSONPathCustomAndValue]()
		matched, err := jsonPathTargetsStruct(customHolderType, structFieldsOf(customHolderType),
			&nameSources{path: testPathValues(map[string]string{"seen": "x"})}, &formBindState{})
		if err != nil || matched {
			t.Fatalf("custom target probe = (%t, %v), want (false, nil)", matched, err)
		}
		endlessHolderType := reflect.TypeFor[correctnessJSONPathEndlessHolder]()
		matched, err = jsonPathTargetsStruct(endlessHolderType, structFieldsOf(endlessHolderType),
			&nameSources{path: testPathValues(map[string]string{"endless": "x"})}, &formBindState{})
		if err != nil || matched {
			t.Fatalf("endless-field target probe = (%t, %v), want (false, nil)", matched, err)
		}
	})

	t.Run("apply skips custom and endless fields", func(t *testing.T) {
		customHolderType := reflect.TypeFor[correctnessJSONPathCustomAndValue]()
		value := reflect.New(customHolderType).Elem()
		if err := applyJSONPathFields(value, structFieldsOf(customHolderType), &path, &formBindState{}); err != nil {
			t.Fatalf("apply custom-holder path: %v", err)
		}
		if value.FieldByName("Value").Int() != 8 {
			t.Fatalf("custom-holder value = %d, want 8", value.FieldByName("Value").Int())
		}
		endlessHolderType := reflect.TypeFor[correctnessJSONPathEndlessHolder]()
		if err := applyJSONPathFields(reflect.New(endlessHolderType).Elem(),
			structFieldsOf(endlessHolderType), &nameSources{path: testPathValues(map[string]string{"endless": "x"})}, &formBindState{}); err != nil {
			t.Fatalf("apply endless-field path: %v", err)
		}
	})

	t.Run("apply state bounds", func(t *testing.T) {
		value := reflect.New(itemType).Elem()
		fields := structFieldsOf(itemType)
		active := &formBindState{}
		if err := active.push(itemType); err != nil {
			t.Fatal(err)
		}
		if err := applyJSONPathFields(value, fields, &path, active); err != nil {
			t.Fatalf("active recursive apply: %v", err)
		}
		active.pop()

		full := &formBindState{size: maxTypePointerDepth}
		for i := range full.active {
			full.active[i] = intType
		}
		if err := applyJSONPathFields(value, fields, &path, full); err == nil {
			t.Fatal("apply depth overflow succeeded")
		}
		if err := applyJSONPathFields(value, fields, &path, &formBindState{allocations: maxFormPointerExpansion}); err == nil {
			t.Fatal("apply allocation overflow succeeded")
		}

		deepType := reflect.TypeFor[correctnessJSONPathDeepHolder]()
		deepState := &formBindState{size: maxTypePointerDepth - 1}
		for i := range deepState.active[:deepState.size] {
			deepState.active[i] = intType
		}
		if err := applyJSONPathFields(reflect.New(deepType).Elem(), structFieldsOf(deepType), &path, deepState); err == nil {
			t.Fatal("nested apply target overflow succeeded")
		}
	})

	t.Run("mismatched nested metadata", func(t *testing.T) {
		rootType := reflect.StructOf([]reflect.StructField{{Name: "Nested", Type: intType}})
		fields := []structField{{index: []int{0}, name: "nested", typ: itemType}}
		if err := applyJSONPathFields(reflect.New(rootType).Elem(), fields, &path, &formBindState{}); err == nil {
			t.Fatal("mismatched nested path value succeeded")
		}

		deepType := reflect.TypeFor[correctnessJSONPathDeepHolder]()
		deepValue := reflect.New(deepType).Elem()
		deepValue.Field(0).Set(reflect.New(itemType))
		badLeaf := &nameSources{path: testPathValues(map[string]string{"value": "bad"})}
		if err := applyJSONPathFields(deepValue, structFieldsOf(deepType), badLeaf, &formBindState{}); err == nil {
			t.Fatal("nested path conversion error was not propagated")
		}
	})
}

func TestJSONExactParserContainerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		typ   reflect.Type
		want  string
	}{
		{
			name:  "object",
			input: " \n { \"value\" \t : \r\n 1 , \"unknown\" : { \"items\" : [1, 2] } , \"next\" : { \"Value\" : 9 , \"value\" : 2 } } \t",
			typ:   reflect.TypeFor[CorrectnessDeepNode](),
			want:  `{"value":1,"next":{"value":2}}`,
		},
		{
			name:  "array",
			input: " \n [ {\"value\":1,\"Value\":9} , 2 , {\"value\":3} ] \t",
			typ:   reflect.TypeFor[[]CorrectnessJSONItem](),
			want:  `[{"value":1},2,{"value":3}]`,
		},
		{
			name:  "map",
			input: ` {"a" : {"value":1,"Value":2},"b":[{"value":3}]} `,
			typ:   reflect.TypeFor[map[string]CorrectnessJSONItem](),
			want:  `{"a":{"value":1},"b":[{"value":3}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.input)
			var out bytes.Buffer
			parser := jsonExactParser{data: data}
			if !parser.parse(tc.typ, &out) {
				t.Fatal("nested wrong-case member did not request filtering")
			}
			if parser.index != len(data) {
				t.Fatalf("parser index = %d, want %d", parser.index, len(data))
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("parsed containers = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestJSONStructFieldsPromotionAndConflicts checks the exact-member lookup used
// before encoding/json applies its broader case-insensitive matching.
func TestJSONStructFieldsPromotionAndConflicts(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[CorrectnessEmbedding](),
		reflect.TypeFor[CorrectnessPointerEmbedding](),
	} {
		fields := jsonStructFieldsOf(typ)
		if len(fields) != 2 {
			t.Fatalf("promoted fields for %v = %#v, want value and default", typ, fields)
		}
		if fields["value"] != reflect.TypeFor[int]() || fields["default"] != reflect.TypeFor[string]() {
			t.Fatalf("promoted field types for %v = %#v", typ, fields)
		}
		if _, exists := fields["Ignored"]; exists {
			t.Fatalf("ignored field survived for %v", typ)
		}

		value, err := decodeJSONExactStruct(typ, []byte(` {"Value":99,"value":1,"default":"bound","Ignored":"no"} `))
		if err != nil {
			t.Fatalf("decode promoted %v: %v", typ, err)
		}
		embedded := value.FieldByName("CorrectnessEmbedded")
		if typ == reflect.TypeFor[CorrectnessPointerEmbedding]() {
			if embedded.IsNil() {
				t.Fatal("embedded pointer was not allocated")
			}
			embedded = embedded.Elem()
		}
		if embedded.FieldByName("Value").Int() != 1 || embedded.FieldByName("Default").String() != "bound" {
			t.Fatalf("bound promoted %v = %#v", typ, embedded.Interface())
		}
	}

	named := jsonStructFieldsOf(reflect.TypeFor[CorrectnessNamedEmbedding]())
	if len(named) != 1 || named["boxed"] != reflect.TypeFor[CorrectnessEmbedded]() {
		t.Fatalf("named embedding fields = %#v, want only boxed", named)
	}
	if fields := jsonStructFieldsOf(reflect.TypeFor[CorrectnessIgnoredEmbedding]()); len(fields) != 0 {
		t.Fatalf("ignored embedding fields = %#v, want none", fields)
	}

	conflict := jsonStructFieldsOf(correctnessConflictType())
	if _, exists := conflict["shared"]; exists {
		t.Fatalf("equal-depth conflict survived: %#v", conflict)
	}
	if conflict["left"] != reflect.TypeFor[int]() || conflict["right"] != reflect.TypeFor[int]() {
		t.Fatalf("non-conflicting promoted fields = %#v", conflict)
	}
	if fields := jsonStructFieldsOf(reflect.TypeFor[CorrectnessShallow]()); fields["shared"] != reflect.TypeFor[bool]() {
		t.Fatalf("shallow dominance fields = %#v, want shared bool", fields)
	}
	if fields := jsonStructFieldsOf(reflect.TypeFor[CorrectnessShallowDeep]()); fields["value"] != reflect.TypeFor[int]() {
		t.Fatalf("shallow-over-deep fields = %#v, want value int", fields)
	}
	if fields := jsonStructFieldsOf(reflect.TypeFor[CorrectnessTagPriority]()); fields["value"] != reflect.TypeFor[string]() {
		t.Fatalf("tagged same-depth priority fields = %#v, want value string", fields)
	}
}

// TestJSONStructFieldsEmbeddingEdgeCases checks skipped fields, repeated types
// and a type that is queued again after its first breadth-first visit.
func TestJSONStructFieldsEmbeddingEdgeCases(t *testing.T) {
	hidden := jsonStructFieldsOf(reflect.TypeFor[CorrectnessHiddenFields]())
	if len(hidden) != 1 || hidden["visible"] != reflect.TypeFor[int]() {
		t.Fatalf("hidden embedding fields = %#v, want only visible", hidden)
	}

	revisited := jsonStructFieldsOf(correctnessPromotionRevisitType())
	if len(revisited) != 1 || revisited["value"] != reflect.TypeFor[int]() {
		t.Fatalf("revisited embedding fields = %#v, want one value", revisited)
	}

	repeated := jsonStructFieldsOf(correctnessRepeatedEmbeddingType())
	if len(repeated) != 0 {
		t.Fatalf("repeated embedding fields = %#v, want all members ambiguous", repeated)
	}

	invalidTag := reflect.StructOf([]reflect.StructField{{
		Name: "Value",
		Type: reflect.TypeFor[int](),
		Tag:  reflect.StructTag(`json:"bad\name"`),
	}})
	fallback := jsonStructFieldsOf(invalidTag)
	if len(fallback) != 1 || fallback["value"] != reflect.TypeFor[int]() {
		t.Fatalf("invalid-tag fallback fields = %#v, want value", fallback)
	}
}

func TestStructBindNameValidationUsesFormNamesForPromotedFields(t *testing.T) {
	left := reflect.StructOf([]reflect.StructField{{
		Name: "First",
		Type: reflect.TypeFor[string](),
		Tag:  reflect.StructTag(`json:"bad\name"`),
	}})
	right := reflect.StructOf([]reflect.StructField{{
		Name: "Second",
		Type: reflect.TypeFor[string](),
		Tag:  reflect.StructTag(`json:"bad\name"`),
	}})
	root := reflect.StructOf([]reflect.StructField{
		{Name: "Left", Type: left, Anonymous: true},
		{Name: "Right", Type: right, Anonymous: true},
	})
	if err := validateStructBindNames(root); err == nil || !strings.Contains(err.Error(), "duplicate exact bind name") {
		t.Fatalf("promoted invalid-tag conflict = %v, want duplicate exact bind name", err)
	}
}

func TestNestedStructPathNameBindsLeafFormValue(t *testing.T) {
	type nested struct {
		Value string
	}
	type root struct {
		Nested nested
	}
	src := &nameSources{
		path: testPathValues(map[string]string{"nested": "container-name"}),
		form: url.Values{"value": {"leaf-value"}},
	}
	typ := reflect.TypeFor[root]()
	value, err := bindStructFields(typ, structFieldsOf(typ), src)
	if err != nil {
		t.Fatalf("nested struct binding failed: %v", err)
	}
	if got := value.Interface().(root).Nested.Value; got != "leaf-value" {
		t.Fatalf("nested leaf = %q, want leaf-value", got)
	}
}

// TestBuildBindPlanRejectsAmbiguousStructFields checks startup validation for
// direct fields, promoted fields and structs reached through every container.
func TestBuildBindPlanRejectsAmbiguousStructFields(t *testing.T) {
	duplicate := correctnessBindDuplicateType()
	tests := []struct {
		name string
		typ  reflect.Type
		want []string
	}{
		{
			name: "top-level case fold",
			typ:  reflect.TypeFor[CorrectnessBindCaseConflict](),
			want: []string{"gbl.CorrectnessBindCaseConflict", "Name", "NAME", "case-folding"},
		},
		{
			name: "duplicate exact tag",
			typ:  duplicate,
			want: []string{`"shared"`, "First", "Second", "duplicate exact bind name"},
		},
		{
			name: "direct tagged and untagged claims",
			typ:  reflect.TypeFor[CorrectnessBindDirectTagConflict](),
			want: []string{"gbl.CorrectnessBindDirectTagConflict", "Value", "Other", "duplicate exact"},
		},
		{
			name: "top-level Unicode fold",
			typ:  reflect.TypeFor[CorrectnessBindUnicodeFoldConflict](),
			want: []string{"gbl.CorrectnessBindUnicodeFoldConflict", "K", "Kelvin", "case-folding"},
		},
		{
			name: "nested pointer",
			typ:  reflect.PointerTo(duplicate),
			want: []string{duplicate.String(), "First", "Second"},
		},
		{
			name: "nested slice",
			typ:  reflect.SliceOf(duplicate),
			want: []string{duplicate.String(), "First", "Second"},
		},
		{
			name: "nested map",
			typ:  reflect.MapOf(reflect.TypeFor[string](), duplicate),
			want: []string{duplicate.String(), "First", "Second"},
		},
		{
			name: "nested array",
			typ:  reflect.ArrayOf(2, duplicate),
			want: []string{duplicate.String(), "First", "Second"},
		},
		{
			name: "anonymous embedding",
			typ:  correctnessConflictType(),
			want: []string{"shared", "CorrectnessLeft.Shared", "CorrectnessRight.Shared"},
		},
		{
			name: "repeated embedding paths",
			typ:  correctnessRepeatedEmbeddingType(),
			want: []string{
				"value",
				"CorrectnessRepeatedLeft.CorrectnessRepeatedShared.Value",
				"CorrectnessRepeatedRight.CorrectnessRepeatedShared.Value",
			},
		},
		{
			name: "deep repeated embedding paths",
			typ:  correctnessDeepRepeatedEmbeddingType(),
			want: []string{
				"value",
				"Left.Mid.Leaf.Value",
				"Right.Mid.Leaf.Value",
			},
		},
		{
			name: "embedded Unicode fold",
			typ:  reflect.TypeFor[CorrectnessBindEmbeddedFoldConflict](),
			want: []string{
				"gbl.CorrectnessBindEmbeddedFoldConflict",
				"CorrectnessBindFoldLeft.K",
				"CorrectnessBindFoldRight.Kelvin",
				"case-folding",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fnType := reflect.FuncOf([]reflect.Type{tt.typ}, nil, false)
			_, err := buildBindPlan(fnType)
			if err == nil {
				t.Fatalf("buildBindPlan(%s) accepted an ambiguous struct", tt.typ)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want substring %q", err, want)
				}
			}
		})
	}
}

func TestBindStructEmbeddedTypeNameDoesNotConflictWithDirectTag(t *testing.T) {
	typ := reflect.TypeFor[CorrectnessEmbeddedNameCollision]()
	if _, err := buildBindPlan(reflect.FuncOf([]reflect.Type{typ}, nil, false)); err != nil {
		t.Fatalf("embedded type name caused a false conflict: %v", err)
	}
	value, err := bindStruct(typ, &nameSources{form: url.Values{
		"value":                       {"9"},
		"correctnessPromotedEmbedded": {"label"},
	}})
	if err != nil {
		t.Fatalf("bind embedded name collision: %v", err)
	}
	got := value.Interface().(CorrectnessEmbeddedNameCollision)
	if got.Value != 9 || got.Other != "label" {
		t.Fatalf("bound embedded name collision = %#v", got)
	}
}

func TestBindStructPointerEmbeddingAllocatesPromotedPath(t *testing.T) {
	value, err := bindStruct(reflect.TypeFor[CorrectnessPointerEmbedding](), &nameSources{
		form: url.Values{"value": {"9"}, "default": {"bound"}},
	})
	if err != nil {
		t.Fatalf("bind pointer embedding: %v", err)
	}
	got := value.Interface().(CorrectnessPointerEmbedding)
	if got.CorrectnessEmbedded == nil || got.Value != 9 || got.Default != "bound" {
		t.Fatalf("bound pointer embedding = %#v", got)
	}
}

func TestBindStructShallowFieldDominatesEmbeddedMember(t *testing.T) {
	value, err := bindStruct(reflect.TypeFor[CorrectnessShallow](), &nameSources{
		form: url.Values{"shared": {"true"}, "left": {"7"}},
	})
	if err != nil {
		t.Fatalf("bind shallow dominance: %v", err)
	}
	got := value.Interface().(CorrectnessShallow)
	if !got.Shared || got.Left != 7 {
		t.Fatalf("bound shallow struct = %#v, want Shared=true Left=7", got)
	}
}

// TestBuildBindPlanAllowsUnambiguousStructs checks normal name derivation,
// recursive types and the existing shallow/tagged JSON dominance rules.
func TestBuildBindPlanAllowsUnambiguousStructs(t *testing.T) {
	defaults := reflect.TypeFor[CorrectnessJSONItem]()
	defaultPlan, err := buildBindPlan(reflect.FuncOf([]reflect.Type{defaults}, nil, false))
	if err != nil {
		t.Fatalf("build default field name: %v", err)
	}
	if got := defaultPlan.structFields[0][0].name; got != "value" {
		t.Fatalf("Value bind name = %q, want value", got)
	}

	nameType := reflect.StructOf([]reflect.StructField{
		{Name: "Name", Type: reflect.TypeFor[string]()},
		{Name: "CODE", Type: reflect.TypeFor[string]()},
	})
	namePlan, err := buildBindPlan(reflect.FuncOf([]reflect.Type{nameType}, nil, false))
	if err != nil {
		t.Fatalf("build ordinary field names: %v", err)
	}
	var names []string
	for _, field := range namePlan.structFields[0] {
		names = append(names, field.name)
	}
	if want := []string{"name", "cODE"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("ordinary bind names = %#v, want %#v", names, want)
	}

	acronymType := reflect.StructOf([]reflect.StructField{{Name: "NAME", Type: reflect.TypeFor[int]()}})
	acronymPlan, err := buildBindPlan(reflect.FuncOf([]reflect.Type{acronymType}, nil, false))
	if err != nil {
		t.Fatalf("build acronym field name: %v", err)
	}
	if got := acronymPlan.structFields[0][0].name; got != "nAME" {
		t.Fatalf("NAME bind name = %q, want nAME", got)
	}

	explicitType := reflect.StructOf([]reflect.StructField{
		{Name: "Value", Type: reflect.TypeFor[int](), Tag: `json:"NAME"`},
	})
	explicitPlan, err := buildBindPlan(reflect.FuncOf([]reflect.Type{explicitType}, nil, false))
	if err != nil {
		t.Fatalf("build explicit uppercase name: %v", err)
	}
	if got := explicitPlan.structFields[0][0].name; got != "NAME" {
		t.Fatalf("explicit bind name = %q, want NAME", got)
	}

	for _, typ := range []reflect.Type{
		reflect.TypeFor[CorrectnessEmbedding](),
		reflect.TypeFor[CorrectnessPointerEmbedding](),
		reflect.TypeFor[CorrectnessNamedEmbedding](),
		reflect.TypeFor[CorrectnessIgnoredEmbedding](),
		reflect.TypeFor[CorrectnessHiddenFields](),
		reflect.TypeFor[CorrectnessShallow](),
		reflect.TypeFor[CorrectnessShallowDeep](),
		reflect.TypeFor[CorrectnessTagPriority](),
		reflect.TypeFor[CorrectnessRecursiveNode](),
		reflect.TypeFor[CorrectnessBindRecursiveEmbedding](),
		reflect.TypeFor[[]CorrectnessJSONItem](),
		reflect.TypeFor[map[string]CorrectnessJSONItem](),
		reflect.TypeFor[[2]CorrectnessJSONItem](),
	} {
		t.Run(typ.String(), func(t *testing.T) {
			if _, err := buildBindPlan(reflect.FuncOf([]reflect.Type{typ}, nil, false)); err != nil {
				t.Fatalf("buildBindPlan(%s) rejected a legal struct: %v", typ, err)
			}
		})
	}
}

// TestBuildBindPlanCachesStructValidation checks that both accepted and rejected
// struct results are reused by later startup plans.
func TestBuildBindPlanCachesStructValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		typ     reflect.Type
		wantErr bool
	}{
		{name: "valid", typ: reflect.TypeFor[CorrectnessJSONItem]()},
		{name: "invalid", typ: correctnessBindDuplicateType(), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			structBindCache.Delete(tt.typ)
			fnType := reflect.FuncOf([]reflect.Type{tt.typ}, nil, false)
			_, firstErr := buildBindPlan(fnType)
			_, secondErr := buildBindPlan(fnType)
			if (firstErr != nil) != tt.wantErr || (secondErr != nil) != tt.wantErr {
				t.Fatalf("cached build errors = (%v, %v), want error = %t", firstErr, secondErr, tt.wantErr)
			}
			if firstErr != secondErr {
				t.Fatalf("validation was not reused: first %v, second %v", firstErr, secondErr)
			}
			cached, ok := structBindCache.Load(tt.typ)
			if !ok {
				t.Fatal("validation result was not cached")
			}
			if got := cached.(structBindPlan).err; got != firstErr {
				t.Fatalf("cached error = %v, want %v", got, firstErr)
			}
		})
	}
}

// TestFoldBindNameSimpleFoldCycles checks complete Unicode cycles rather than
// relying on lowercase or upper case alone.
func TestFoldBindNameSimpleFoldCycles(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  string
	}{
		{input: "", want: ""},
		{input: "Name", want: "NAME"},
		{input: "nAME", want: "NAME"},
		{input: "kK", want: "KK"},
		{input: "Σςσ", want: "ΣΣΣ"},
		{input: "ſ", want: "S"},
		{input: "é", want: "É"},
		{input: "-_12", want: "-_12"},
	} {
		if got := foldBindName(tt.input); got != tt.want {
			t.Errorf("foldBindName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestCompareJSONFieldCandidates exercises both comparison directions directly,
// independently of the sorting algorithm's choice of argument order.
func TestCompareJSONFieldCandidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    jsonFieldCandidate
		b    jsonFieldCandidate
		want int
	}{
		{
			name: "different names",
			a:    jsonFieldCandidate{name: "alpha"},
			b:    jsonFieldCandidate{name: "beta"},
			want: -1,
		},
		{
			name: "shallower index",
			a:    jsonFieldCandidate{name: "value", index: []int{0}},
			b:    jsonFieldCandidate{name: "value", index: []int{0, 0}},
			want: -1,
		},
		{
			name: "deeper index",
			a:    jsonFieldCandidate{name: "value", index: []int{0, 0}},
			b:    jsonFieldCandidate{name: "value", index: []int{0}},
			want: 1,
		},
		{
			name: "tagged first",
			a:    jsonFieldCandidate{name: "value", index: []int{0}, tagged: true},
			b:    jsonFieldCandidate{name: "value", index: []int{0}},
			want: -1,
		},
		{
			name: "untagged after tagged",
			a:    jsonFieldCandidate{name: "value", index: []int{0}},
			b:    jsonFieldCandidate{name: "value", index: []int{0}, tagged: true},
			want: 1,
		},
		{
			name: "field index",
			a:    jsonFieldCandidate{name: "value", index: []int{0, 1}},
			b:    jsonFieldCandidate{name: "value", index: []int{0, 2}},
			want: -1,
		},
		{
			name: "identical candidates",
			a:    jsonFieldCandidate{name: "value", index: []int{0}, tagged: true},
			b:    jsonFieldCandidate{name: "value", index: []int{0}, tagged: true},
			want: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareJSONFieldCandidates(tc.a, tc.b); got != tc.want {
				t.Fatalf("candidate comparison = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestValidJSONFieldName covers the accepted punctuation set and invalid runes.
func TestValidJSONFieldName(t *testing.T) {
	for _, name := range []string{
		"value", "Value2", "éclair", "two words", "!#$%&()*+-./:;<=>?@[]^_{|}~",
	} {
		if !validJSONFieldName(name) {
			t.Errorf("validJSONFieldName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", `bad\name`, `bad"name`, "bad\nname"} {
		if validJSONFieldName(name) {
			t.Errorf("validJSONFieldName(%q) = true, want false", name)
		}
	}
}

// TestFilterExactJSONValueContainersAndOrder verifies one-pass rewriting keeps
// duplicate order and the standard decoder's map, slice, array and custom rules.
func TestJSONStructFieldsWithoutTags(t *testing.T) {
	typ := reflect.TypeFor[CorrectnessNoTagEmbedding]()
	fields := jsonStructFieldsOf(typ)
	if len(fields) != 2 || fields["value"] != reflect.TypeFor[int]() ||
		fields["label"] != reflect.TypeFor[string]() {
		t.Fatalf("untagged promoted fields = %#v", fields)
	}
	value, err := decodeJSONExactStruct(typ, []byte(`{"value":7,"label":"ok","Value":99}`))
	if err != nil {
		t.Fatalf("decode untagged embedded struct: %v", err)
	}
	got := value.Interface().(CorrectnessNoTagEmbedding)
	if got.Value != 7 || got.Label != "ok" {
		t.Fatalf("untagged embedded struct = %#v", got)
	}
	if _, err := buildBindPlan(reflect.FuncOf([]reflect.Type{typ}, nil, false)); err != nil {
		t.Fatalf("buildBindPlan rejected untagged embedded struct: %v", err)
	}
}

func TestDecodeJSONFieldsIntoStateSinglePassValidation(t *testing.T) {
	for _, body := range []string{
		``, `{`, `{}x`, `nullx`, `{"a" 1}`, `{"a":}`, `{"a":01}`, `{"a":[1,]}`,
		`{"a":"unterminated}`, `{"a":1`, `{"a":1,}`, `{"a":1}x`, `{"a":{"b":}}`,
	} {
		t.Run(body, func(t *testing.T) {
			fields := make(map[string]json.RawMessage)
			_, err := decodeJSONFieldsIntoState([]byte(body), []string{"a"}, nil, fields)
			if err == nil {
				t.Fatal("invalid JSON succeeded")
			}
			var raw json.RawMessage
			wantErr := json.Unmarshal([]byte(body), &raw)
			var wantSyntax *json.SyntaxError
			if !errors.As(wantErr, &wantSyntax) {
				t.Fatalf("standard error = %v, want *json.SyntaxError", wantErr)
			}
			var gotSyntax *json.SyntaxError
			if !errors.As(err, &gotSyntax) || gotSyntax.Offset != wantSyntax.Offset {
				t.Fatalf("error = %v, want syntax offset %d", err, wantSyntax.Offset)
			}
			if err.Error() != "invalid JSON body: "+wantErr.Error() {
				t.Fatalf("error = %q, want %q", err, "invalid JSON body: "+wantErr.Error())
			}
		})
	}

	for _, body := range []string{`[]`, `"text"`, `42`, `true`} {
		t.Run(body, func(t *testing.T) {
			_, err := decodeJSONFieldsIntoState([]byte(body), []string{"a"}, nil, make(map[string]json.RawMessage))
			if err == nil || err.Error() != "invalid JSON body: expected an object" {
				t.Fatalf("error = %v, want expected-object error", err)
			}
		})
	}

	t.Run("null with whitespace", func(t *testing.T) {
		_, err := decodeJSONFieldsIntoState([]byte(" \nnull\t"), []string{"a"}, nil, make(map[string]json.RawMessage))
		if !errors.Is(err, errMultipleRequire) {
			t.Fatalf("error = %v, want errMultipleRequire", err)
		}
	})

	t.Run("selected values and duplicates", func(t *testing.T) {
		body := []byte(` {"\u0061":1,"nested":{"x":[true,null,"text"]},"a":2} `)
		fields := make(map[string]json.RawMessage)
		duplicates, err := decodeJSONFieldsIntoState(body, []string{"a", "nested"}, nil, fields)
		if err != nil {
			t.Fatalf("decode JSON fields: %v", err)
		}
		if string(fields["a"]) != "2" || string(fields["nested"]) != `{"x":[true,null,"text"]}` {
			t.Fatalf("selected fields = %#v", fields)
		}
		if len(duplicates["a"]) != 2 || string(duplicates["a"][0]) != "1" || string(duplicates["a"][1]) != "2" {
			t.Fatalf("duplicates = %#v", duplicates)
		}
	})
}

func TestDecodeJSONFieldsIntoStateDuplicateLimitKeepsSyntaxPrecedence(t *testing.T) {
	valid := strings.Repeat(`"a":1,`, maxJSONDuplicateValues+1) + `"a":1}`
	_, err := decodeJSONFieldsIntoState([]byte("{"+valid), []string{"a"}, nil, make(map[string]json.RawMessage))
	if !errors.Is(err, errJSONDuplicateLimit) {
		t.Fatalf("valid duplicate-heavy JSON error = %v, want duplicate limit", err)
	}

	invalid := strings.Repeat(`"a":1,`, maxJSONDuplicateValues+1) + `"a":1,}`
	_, err = decodeJSONFieldsIntoState([]byte("{"+invalid), []string{"a"}, nil, make(map[string]json.RawMessage))
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("invalid duplicate-heavy JSON error = %v, want syntax error", err)
	}
	if errors.Is(err, errJSONDuplicateLimit) {
		t.Fatalf("syntax error unexpectedly wraps duplicate limit: %v", err)
	}
}

func TestFilterExactJSONValueContainersAndOrder(t *testing.T) {
	input := []byte(` {"map":{"Key":{"Value":9,"value":1}},"slice":[{"Value":8,"value":2},null],"array":[{"value":3},{"Value":7,"value":4}],"custom":{"Value":5},"bytes":"YQ==","unknown":true} `)
	typ := reflect.TypeFor[CorrectnessJSONContainers]()
	if !jsonNeedsExactFilter(input, typ) {
		t.Fatal("container payload did not request exact filtering")
	}
	filtered := filterExactJSONValue(input, typ)
	want := `{"map":{"Key":{"value":1}},"slice":[{"value":2},null],"array":[{"value":3},{"value":4}],"custom":{"Value":5},"bytes":"YQ=="}`
	if string(filtered) != want {
		t.Fatalf("filtered containers = %s, want %s", filtered, want)
	}

	value, err := decodeJSONExactStruct(typ, filtered)
	if err != nil {
		t.Fatalf("decode filtered containers: %v", err)
	}
	got := value.Interface().(CorrectnessJSONContainers)
	if got.Map["Key"].Value != 1 || len(got.Slice) != 2 || got.Slice[0].Value != 2 || got.Slice[1].Value != 0 {
		t.Fatalf("decoded map/slice = %#v", got)
	}
	if got.Array != [2]CorrectnessJSONItem{{Value: 3}, {Value: 4}} {
		t.Fatalf("decoded array = %#v", got.Array)
	}
	if string(got.Custom.Seen["Value"]) != "5" || string(got.Bytes) != "a" {
		t.Fatalf("decoded custom/bytes = %#v", got)
	}

	duplicates := []byte(` {"value":"bad","value":1,"value":2} `)
	if got := string(filterExactJSONValue(duplicates, reflect.TypeFor[CorrectnessJSONItem]())); got != `{"value":"bad","value":1,"value":2}` {
		t.Fatalf("filtered duplicates = %s", got)
	}
	if _, err := decodeJSONExactStruct(reflect.TypeFor[CorrectnessJSONItem](), duplicates); err == nil {
		t.Fatal("earlier duplicate type error was lost")
	}

	escaped := []byte(`{"\u0076alue":1,"Value":9}`)
	if got := string(filterExactJSONValue(escaped, reflect.TypeFor[CorrectnessJSONItem]())); got != `{"\u0076alue":1}` {
		t.Fatalf("filtered escaped exact key = %s", got)
	}
	value, err = decodeJSONExactStruct(reflect.TypeFor[CorrectnessJSONItem](), escaped)
	if err != nil || value.Interface().(CorrectnessJSONItem).Value != 1 {
		t.Fatalf("decoded escaped exact key = (%v, %v)", value, err)
	}
}

// TestRecursivePointerAllocatesForLeafSources distinguishes a missing recursive
// pointer from one whose struct has a bindable leaf in any request source.
func TestRecursivePointerAllocatesForLeafSources(t *testing.T) {
	typ := reflect.TypeFor[*CorrectnessRecursiveNode]()
	for _, tc := range []struct {
		name    string
		src     nameSources
		want    int
		wantNil bool
	}{
		{name: "form leaf", src: nameSources{form: url.Values{"value": {"7"}}}, want: 7},
		{name: "zero leaf is still present", src: nameSources{form: url.Values{"value": {"0"}}}},
		{name: "path leaf", src: nameSources{path: testPathValues(map[string]string{"value": "8"})}, want: 8},
		{name: "no leaf", wantNil: true},
		{name: "recursive edge is not a leaf", src: nameSources{form: url.Values{"next": {"present"}}}, wantNil: true},
		{name: "cycle is stopped", src: nameSources{form: url.Values{"value": {"9"}, "next": {"present"}}}, want: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := bindFormParameter(typ, "node", &tc.src)
			if err != nil {
				t.Fatalf("bind recursive pointer: %v", err)
			}
			if tc.wantNil {
				if !value.IsNil() {
					t.Fatalf("recursive pointer without a leaf = %#v, want nil", value.Interface())
				}
				return
			}
			if value.IsNil() {
				t.Fatal("recursive pointer with a leaf was not allocated")
			}
			got := value.Interface().(*CorrectnessRecursiveNode)
			if got.Value != tc.want || got.Next != nil {
				t.Fatalf("recursive pointer = %#v, want Value=%d and nil Next", got, tc.want)
			}
		})
	}

	header := &multipart.FileHeader{Filename: "leaf.txt"}
	fileValue, err := bindFormParameter(reflect.TypeFor[*CorrectnessRecursiveFileNode](), "node", &nameSources{
		files: filesMap{"upload": {header}},
	})
	if err != nil {
		t.Fatalf("bind recursive file pointer: %v", err)
	}
	if fileValue.IsNil() {
		t.Fatal("recursive pointer with a file leaf was not allocated")
	}
	gotFile := fileValue.Interface().(*CorrectnessRecursiveFileNode)
	if gotFile.Upload.Filename != "leaf.txt" || gotFile.Next != nil {
		t.Fatalf("recursive file pointer = %#v", gotFile)
	}

	missingFile, err := bindFormParameter(reflect.TypeFor[*CorrectnessRecursiveFileNode](), "node",
		&nameSources{})
	if err != nil || !missingFile.IsNil() {
		t.Fatalf("recursive file pointer without upload = (%v, %v), want nil", missingFile, err)
	}

	nested, err := bindFormParameter(reflect.TypeFor[*CorrectnessNestedRecursiveNode](), "node",
		&nameSources{form: url.Values{"value": {"11"}}})
	if err != nil {
		t.Fatalf("bind nested recursive pointer: %v", err)
	}
	if nested.IsNil() {
		t.Fatal("recursive pointer with a nested leaf was not allocated")
	}
	gotNested := nested.Interface().(*CorrectnessNestedRecursiveNode)
	if gotNested.Branch.Value != 11 || gotNested.Next != nil {
		t.Fatalf("nested recursive pointer = %#v, want Branch.Value=11 and nil Next", gotNested)
	}
}

// TestHasStructLeafSourceEdgeBranches directly checks file, pointer-depth,
// nested-success and nested-error paths in the recursive allocation probe.
func TestHasStructLeafSourceEdgeBranches(t *testing.T) {
	t.Run("missing file is not a leaf", func(t *testing.T) {
		present, err := hasStructLeafSource(reflect.TypeFor[CorrectnessRecursiveFileNode](),
			&nameSources{}, &formBindState{})
		if err != nil || present {
			t.Fatalf("missing file leaf = (%v, %v), want (false, nil)", present, err)
		}
	})

	t.Run("over-deep field pointer is skipped", func(t *testing.T) {
		deep := reflect.TypeFor[int]()
		for range maxTypePointerDepth + 1 {
			deep = reflect.PointerTo(deep)
		}
		typ := reflect.StructOf([]reflect.StructField{{Name: "Deep", Type: deep}})
		present, err := hasStructLeafSource(typ, &nameSources{}, &formBindState{})
		if err != nil || present {
			t.Fatalf("over-deep field leaf = (%v, %v), want (false, nil)", present, err)
		}
	})

	t.Run("nested leaf is present", func(t *testing.T) {
		src := &nameSources{form: url.Values{"value": {"12"}}}
		present, err := hasStructLeafSource(reflect.TypeFor[CorrectnessNestedRecursiveNode](),
			src, &formBindState{})
		if err != nil || !present {
			t.Fatalf("nested leaf = (%v, %v), want (true, nil)", present, err)
		}
	})

	t.Run("nested depth error propagates", func(t *testing.T) {
		src := &nameSources{form: url.Values{"value": {"13"}}}
		state := formBindState{size: maxTypePointerDepth - 1}
		present, err := hasStructLeafSource(reflect.TypeFor[CorrectnessNestedRecursiveNode](),
			src, &state)
		wantErr := "struct nesting exceeds " + strconv.Itoa(maxTypePointerDepth) + " levels"
		if present || err == nil || err.Error() != wantErr {
			t.Fatalf("nested depth error = (%v, %v), want (false, %q)", present, err, wantErr)
		}
		if state.size != maxTypePointerDepth-1 {
			t.Fatalf("state size after nested error = %d, want %d", state.size, maxTypePointerDepth-1)
		}
	})
}

// TestRecursivePointerPropagatesLeafDepthError checks the binder's error path
// when its allocation probe cannot push another struct onto the active branch.
func TestRecursivePointerPropagatesLeafDepthError(t *testing.T) {
	state := formBindState{size: maxTypePointerDepth}
	_, err := bindFormParameterState(reflect.TypeFor[*CorrectnessNestedRecursiveNode](), "node",
		&nameSources{form: url.Values{"value": {"14"}}}, &state)
	wantErr := "struct nesting exceeds " + strconv.Itoa(maxTypePointerDepth) + " levels"
	if err == nil || err.Error() != wantErr {
		t.Fatalf("recursive leaf depth error = %v, want %q", err, wantErr)
	}
	if state.size != maxTypePointerDepth {
		t.Fatalf("state size after binder error = %d, want %d", state.size, maxTypePointerDepth)
	}
}

// correctnessDeepJSON builds equal-width nested objects with one wrong-case
// member per level, so both the input and rewrite result grow linearly.
func correctnessDeepJSON(depth int) ([]byte, []byte) {
	const prefix = `{"Value":0,"next":`
	body := make([]byte, 0, depth*len(prefix)+32)
	want := make([]byte, 0, depth*len(`{"next":`)+16)
	body = append(body, " \n"...)
	for range depth - 1 {
		body = append(body, prefix...)
		want = append(want, `{"next":`...)
	}
	body = append(body, `{"Value":0,"value":7}`...)
	want = append(want, `{"value":7}`...)
	for range depth - 1 {
		body = append(body, '}')
		want = append(want, '}')
	}
	body = append(body, '\n', ' ')
	return body, want
}

// TestFilterExactJSONValueDeep checks recursive filtering well beyond the
// pointer-type guard while retaining the exact leaf at the bottom.
func TestFilterExactJSONValueDeep(t *testing.T) {
	const depth = 256
	body, want := correctnessDeepJSON(depth)
	filtered := filterExactJSONValue(body, reflect.TypeFor[*CorrectnessDeepNode]())
	if string(filtered) != string(want) {
		index := 0
		for index < len(filtered) && index < len(want) && filtered[index] == want[index] {
			index++
		}
		t.Fatalf("deep filtered JSON differs at %d: got %d bytes, want %d", index, len(filtered), len(want))
	}
	value, err := decodeJSONExactStruct(reflect.TypeFor[*CorrectnessDeepNode](), filtered)
	if err != nil {
		t.Fatalf("decode deep filtered JSON: %v", err)
	}
	current := value.Interface().(*CorrectnessDeepNode)
	for level := 0; level < depth; level++ {
		if current == nil {
			t.Fatalf("deep JSON ended at level %d, want %d", level, depth)
		}
		if level == depth-1 {
			if current.Value != 7 || current.Next != nil {
				t.Fatalf("deep leaf = %#v", current)
			}
		} else if current.Value != 0 {
			t.Fatalf("deep level %d Value = %d, want 0", level, current.Value)
		}
		current = current.Next
	}
	if current != nil {
		t.Fatal("deep JSON has an extra level")
	}
}

// BenchmarkFilterExactJSONValueDeep reports rewrite allocations and throughput
// for increasing depths; allocation count should stay flat after the fix.
func BenchmarkFilterExactJSONValueDeep(b *testing.B) {
	typ := reflect.TypeFor[*CorrectnessDeepNode]()
	_ = jsonStructFieldsOf(reflect.TypeFor[CorrectnessDeepNode]())
	for _, depth := range []int{16, 64, 256, 1024} {
		b.Run(strconv.Itoa(depth), func(b *testing.B) {
			body, _ := correctnessDeepJSON(depth)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for b.Loop() {
				correctnessFilteredSink = filterExactJSONValue(body, typ)
			}
		})
	}
}

// These fixtures are shared with request_bench_test.go. Each binding benchmark
// times only injection/binding: parsed values or the JSON/multipart payload are
// constructed once before the timer, outside measured allocations.
const (
	bindTestBenchFormPayload = "id=42&name=alice&active=true&tags=go&tags=http&pair=1&pair=2&raw=hello"
	bindTestBenchJSONPayload = `{"id":42,"name":"alice","active":true,"tags":["go","http"],"pair":[1,2],"raw":"aGVsbG8="}`
)

type bindTestBenchStruct struct {
	ID     int      `json:"id"`
	Name   string   `json:"name"`
	Active bool     `json:"active"`
	Tags   []string `json:"tags"`
	Pair   [2]int   `json:"pair"`
	Raw    []byte   `json:"raw"`
}

func bindTestBenchContext(typ reflect.Type, name string) (*Context, []reflect.Value) {
	fnType := reflect.FuncOf([]reflect.Type{typ}, nil, false)
	plan, err := buildBindPlan(fnType)
	if err != nil {
		panic(err)
	}
	names := []string{name}
	plan.prepareKeys(names)
	c := &Context{rh: &routeHandler{plan: plan, paramNames: names}}
	return c, make([]reflect.Value, 1)
}

func bindTestBenchCheck(b *testing.B, c *Context, params []reflect.Value, form url.Values, files filesMap, body []byte, jsonMedia bool) {
	b.Helper()
	if err := injectedParameters(c, form, files, body, jsonMedia, params); err != nil {
		b.Fatalf("inject benchmark parameters: %v", err)
	}
}

func BenchmarkBindScalar(b *testing.B) {
	form, err := url.ParseQuery(bindTestBenchFormPayload)
	if err != nil {
		b.Fatal(err)
	}
	c, params := bindTestBenchContext(reflect.TypeFor[int](), "id")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bindTestBenchCheck(b, c, params, form, nil, nil, false)
		if params[0].Int() != 42 {
			b.Fatalf("bound scalar = %v, want 42", params[0].Interface())
		}
	}
}

func BenchmarkBindStruct(b *testing.B) {
	form, err := url.ParseQuery(bindTestBenchFormPayload)
	if err != nil {
		b.Fatal(err)
	}
	c, params := bindTestBenchContext(reflect.TypeFor[bindTestBenchStruct](), "payload")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bindTestBenchCheck(b, c, params, form, nil, nil, false)
		got := params[0].Addr().Interface().(*bindTestBenchStruct)
		if got.Name != "alice" {
			b.Fatalf("bound struct = %#v", got)
		}
	}
}

// BenchmarkFrameworkJSONFieldExtraction measures pooled multi-parameter member
// selection through both the small linear list and the large map table.
func BenchmarkFrameworkJSONFieldExtraction(b *testing.B) {
	for _, tc := range []struct {
		name string
		body string
		keys []string
	}{
		{
			name: "small-linear",
			body: `{"id":42,"name":"alice","enabled":true,"noise":"ignored"}`,
			keys: []string{"id", "name", "enabled"},
		},
		{
			name: "large-map",
			body: `{"id":42,"name":"alice","enabled":true,"city":"GZ","country":"CN","email":"a@example.com","phone":"1","status":"ok","role":"user","noise":"ignored"}`,
			keys: []string{"id", "name", "enabled", "city", "country", "email", "phone", "status", "role"},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			table := buildJSONKeyTable(tc.keys)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for range b.N {
				fields := acquireJSONFields(len(tc.keys))
				if err := decodeJSONFieldsInto(body, tc.keys, table, fields.values); err != nil {
					releaseJSONFields(fields)
					b.Fatalf("select JSON fields: %v", err)
				}
				if len(fields.values) != len(tc.keys) {
					releaseJSONFields(fields)
					b.Fatalf("selected JSON fields = %#v", fields.values)
				}
				releaseJSONFields(fields)
			}
		})
	}
}

func BenchmarkBindJSONExactStruct(b *testing.B) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "exact", body: bindTestBenchJSONPayload},
		{name: "wrong-case", body: `{"ID":99,` + bindTestBenchJSONPayload[1:]},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			typ := reflect.TypeFor[bindTestBenchStruct]()
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for range b.N {
				value, err := decodeJSONExactStruct(typ, body)
				if err != nil || value.Interface().(bindTestBenchStruct).ID != 42 {
					b.Fatalf("decode exact JSON struct: (%v, %v)", value, err)
				}
			}
		})
	}
}

func BenchmarkBindJSONFlatExactStruct(b *testing.B) {
	body := []byte(`{"id":42,"name":"alice","active":true,"score":1.5,"count":7}`)
	typ := reflect.TypeFor[correctnessFlatExact]()
	b.Run("fast", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(body)))
		b.ResetTimer()
		for range b.N {
			value, err := decodeJSONExactStruct(typ, body)
			if err != nil || value.Interface().(correctnessFlatExact).ID != 42 {
				b.Fatalf("decode flat exact JSON struct: (%v, %v)", value, err)
			}
		}
	})
	b.Run("slow", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(body)))
		b.ResetTimer()
		for range b.N {
			filtered := filterJSONExactForType(typ, body)
			value := reflect.New(typ)
			if err := json.Unmarshal(filtered, value.Interface()); err != nil || value.Elem().Interface().(correctnessFlatExact).ID != 42 {
				b.Fatalf("decode slow exact JSON struct: (%v, %v)", value, err)
			}
		}
	})
}

func BenchmarkBindMultipart(b *testing.B) {
	b.StopTimer()
	r, _ := testNewMultipart(b, "/bench", url.Values{"name": {"alice"}},
		testUpload{field: "upload", filename: "bench.txt", body: []byte("hello")})
	form, files, body, jsonMedia, err := parseRequestParameters(nil, r, methodPost, newRequestKeySet([]string{"name", "upload"}))
	if err != nil {
		b.Fatalf("prepare multipart benchmark: %v", err)
	}
	if body != nil {
		releaseBodyBuffer(body)
	}
	c, params := bindTestBenchContext(reflect.TypeFor[multipart.FileHeader](), "upload")
	b.Cleanup(func() {
		releasePooledForm(form)
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	})
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		bindTestBenchCheck(b, c, params, form.urlValues(), files, nil, jsonMedia)
		if params[0].Interface().(multipart.FileHeader).Filename != "bench.txt" {
			b.Fatalf("bound file = %#v", params[0].Interface())
		}
	}
	b.StopTimer()
}
