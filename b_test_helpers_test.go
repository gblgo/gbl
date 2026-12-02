// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net"

	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"
)

const (
	testAsyncTimeout      = 3 * time.Second
	testMultipartBoundary = "testMultipartBoundary"
)

type testDiscardLogger struct{}

func (testDiscardLogger) Info(string, ...any)  {}
func (testDiscardLogger) Warn(string, ...any)  {}
func (testDiscardLogger) Error(string, ...any) {}
func (testDiscardLogger) Print(string, ...any) {}

func testNewEngine(tb testing.TB) *engine {
	tb.Helper()
	e := newEngine()
	tb.Cleanup(e.cancelStreams)
	tb.Cleanup(e.hijacks.closeAll)
	return e
}

func bindStruct(t reflect.Type, src *nameSources) (reflect.Value, error) {
	return bindStructFields(t, structFieldsOf(t), src)
}

func writeSSEData(w http.ResponseWriter, data []byte) error {
	var buf bytes.Buffer
	frameSSEData(&buf, data)
	_, err := w.Write(buf.Bytes())
	return err
}

func buildDWARFIndex() map[string]dwarfParamNames {
	index, _ := buildDWARFIndexFor(nil)
	return index
}

func jsonNeedsExactFilter(data []byte, t reflect.Type) bool {
	parser := jsonExactParser{data: data}
	return parser.parse(t, nil)
}

func jsonFirstNonSpace(data []byte) byte {
	index := skipJSONSpace(data, 0)
	if index == len(data) {
		return 0
	}
	return data[index]
}

func walkJSONObject(data []byte, visit func(rawKey, value []byte) bool) bool {
	index := skipJSONSpace(data, 0)
	if index == len(data) || data[index] != '{' {
		return false
	}
	index = skipJSONSpace(data, index+1)
	for index < len(data) && data[index] != '}' {
		keyStart := index
		keyEnd := scanJSONStringEnd(data, keyStart)
		index = skipJSONSpace(data, keyEnd)
		valueStart := skipJSONSpace(data, index+1)
		valueEnd := skipJSONValueEnd(data, valueStart)
		if visit(data[keyStart:keyEnd], data[valueStart:valueEnd]) {
			return true
		}
		index = skipJSONSpace(data, valueEnd)
		if index < len(data) && data[index] == ',' {
			index = skipJSONSpace(data, index+1)
		}
	}
	return false
}

func visitJSONObject(data []byte, visit func(name string, rawKey, value []byte) bool) bool {
	return walkJSONObject(data, func(rawKey, value []byte) bool {
		var name string
		_ = json.Unmarshal(rawKey, &name)
		return visit(name, rawKey, value)
	})
}

func walkJSONArray(data []byte, visit func(value []byte) bool) bool {
	index := skipJSONSpace(data, 0)
	if index == len(data) || data[index] != '[' {
		return false
	}
	index = skipJSONSpace(data, index+1)
	for index < len(data) && data[index] != ']' {
		valueEnd := skipJSONValueEnd(data, index)
		if visit(data[index:valueEnd]) {
			return true
		}
		index = skipJSONSpace(data, valueEnd)
		if index < len(data) && data[index] == ',' {
			index = skipJSONSpace(data, index+1)
		}
	}
	return false
}

func visitJSONArray(data []byte, visit func(value []byte) bool) bool {
	return walkJSONArray(data, visit)
}

func decodeJSONFields(body []byte, keys []string) (map[string]json.RawMessage, error) {
	return decodeJSONFieldsList(body, keys)
}

func decodeJSONFieldsList(body []byte, keys []string) (map[string]json.RawMessage, error) {
	fields := make(map[string]json.RawMessage, len(keys))
	if err := decodeJSONFieldsListInto(body, keys, fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func decodeJSONFieldsSet(body []byte, keys requestKeySet) (map[string]json.RawMessage, error) {
	list := make([]string, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	fields := make(map[string]json.RawMessage, len(keys))
	if err := decodeJSONFieldsListInto(body, list, fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func decodeJSONFieldsListInto(body []byte, keys []string,
	fields map[string]json.RawMessage) error {
	return decodeJSONFieldsInto(body, keys, nil, fields)
}

func decodeJSONFieldsInto(body []byte, keys []string, table map[string]int,
	fields map[string]json.RawMessage) error {
	_, err := decodeJSONFieldsIntoState(body, keys, table, fields)
	return err
}

func queryValuesFor(r *http.Request, keys []string) url.Values {
	return queryValuesForSet(r, newRequestKeySet(keys))
}

func queryValuesForSet(r *http.Request, keys requestKeySet) url.Values {
	if len(keys) == 0 || r.URL.RawQuery == empty || !queryWithinParameterLimit(r.URL.RawQuery) {
		return nil
	}
	var values url.Values
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok, err := iterator.nextSelected(keys)
		if err != nil {
			return nil
		}
		if !ok {
			break
		}
		if values == nil {
			values = make(url.Values)
		}
		values[key] = append(values[key], value)
	}
	return values
}

func formValuesForSet(data []byte, keys requestKeySet) (*pooledForm, error) {
	form := acquirePooledForm(len(keys))
	if err := form.parse(data, keys); err != nil {
		releasePooledForm(form)
		return nil, err
	}
	return form, nil
}

func requestKeySource(source any) (int, requestKeySet, bool) {
	switch keys := source.(type) {
	case requestKeySet:
		return len(keys), keys, true
	case []string:
		if keys == nil {
			return 0, nil, false
		}
		return len(keys), newRequestKeySet(keys), true
	default:
		return 0, nil, false
	}
}

func testPathValues(values map[string]string) *pathValueSource {
	params := make([]pathParam, 0, len(values))
	ordered := make([]string, 0, len(values))
	for name, value := range values {
		params = append(params, pathParam{name: name, index: len(params)})
		ordered = append(ordered, value)
	}
	return &pathValueSource{params: params, values: ordered}
}

func testCapturePanic(fn func()) (recovered any) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

func testRequirePanic(t *testing.T, fn func()) any {
	t.Helper()
	value := testCapturePanic(fn)
	if value == nil {
		t.Fatal("expected a panic")
	}
	return value
}

func testWait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(testAsyncTimeout)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func testWithLimits(t *testing.T, body, memory, upload int64) {
	t.Helper()
	oldBody, oldMemory, oldUpload := maxBodySize.Load(), maxFileMemory.Load(), maxUploadFileSize.Load()
	maxBodySize.Store(body)
	maxFileMemory.Store(memory)
	maxUploadFileSize.Store(upload)
	t.Cleanup(func() {
		maxBodySize.Store(oldBody)
		maxFileMemory.Store(oldMemory)
		maxUploadFileSize.Store(oldUpload)
	})
}

type testUpload struct {
	field    string
	filename string
	body     []byte
}

func testMultipartBody(tb testing.TB, fields url.Values, uploads ...testUpload) []byte {
	tb.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.SetBoundary(testMultipartBoundary); err != nil {
		tb.Fatalf("set deterministic multipart boundary: %v", err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		for _, value := range fields[key] {
			if err := writer.WriteField(key, value); err != nil {
				tb.Fatalf("write multipart field %q: %v", key, err)
			}
		}
	}
	for _, upload := range uploads {
		part, err := writer.CreateFormFile(upload.field, upload.filename)
		if err != nil {
			tb.Fatalf("create multipart file %q: %v", upload.filename, err)
		}
		if _, err := part.Write(upload.body); err != nil {
			tb.Fatalf("write multipart file %q: %v", upload.filename, err)
		}
	}
	if err := writer.Close(); err != nil {
		tb.Fatalf("close multipart writer: %v", err)
	}
	return body.Bytes()
}

func testNewMultipart(tb testing.TB, target string, fields url.Values, uploads ...testUpload) (*http.Request, []byte) {
	tb.Helper()
	body := testMultipartBody(tb, fields, uploads...)
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	r.Header.Set(contentType, multipartFormData+"; boundary="+testMultipartBoundary)
	return r, body
}

var bannerTestBenchmarkSink string

func BenchmarkBannerVersion(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		bannerTestBenchmarkSink = bannerVersion()
	}
}

func BenchmarkDisplayHost(b *testing.B) {
	values := []struct {
		name string
		addr net.Addr
	}{
		{name: "nil", addr: nil},
		{name: "IPv4", addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}},
		{name: "IPv4Wildcard", addr: &net.TCPAddr{IP: net.IPv4zero, Port: 9801}},
		{name: "IPv6", addr: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 8080}},
		{name: "IPv6Wildcard", addr: &net.TCPAddr{IP: net.IPv6zero, Port: 9801}},
		{name: "unparsed", addr: bannerTestAddr("/tmp/gbl.sock")},
	}

	for _, tt := range values {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				bannerTestBenchmarkSink = displayHost(tt.addr)
			}
		})
	}
}
