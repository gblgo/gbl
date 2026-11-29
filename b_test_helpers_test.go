// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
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
