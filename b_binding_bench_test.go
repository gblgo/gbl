// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding/json"
	"mime/multipart"
	"net/url"
	"reflect"
	"testing"
)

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
