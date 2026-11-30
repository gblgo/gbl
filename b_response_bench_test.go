// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"net/http"
	"reflect"
	"testing"
)

type responseTestBenchWriter struct {
	header    http.Header
	status    int
	flushes   int
	lastWrite []byte
}

func responseTestNewBenchWriter() *responseTestBenchWriter {
	return &responseTestBenchWriter{header: make(http.Header)}
}

func (w *responseTestBenchWriter) Header() http.Header { return w.header }
func (w *responseTestBenchWriter) WriteHeader(status int) {
	if status >= http.StatusOK {
		w.status = status
	}
}
func (w *responseTestBenchWriter) Write(p []byte) (int, error) {
	w.lastWrite = p
	return len(p), nil
}
func (w *responseTestBenchWriter) Flush() { w.flushes++ }

var (
	responseTestBenchMediaType string
	responseTestBenchErr       error
	responseTestBenchN         int
	responseTestBenchStatus    int
	responseTestBenchView      http.ResponseWriter
)

func BenchmarkResponseScalarSerialization(b *testing.B) {
	value := reflect.ValueOf("responseTest scalar payload")
	buf := new(bytes.Buffer)
	b.ReportAllocs()
	b.SetBytes(int64(value.Len()))
	b.ResetTimer()
	for range b.N {
		buf.Reset()
		responseTestBenchMediaType, responseTestBenchErr = convertToBuffer(buf, value)
	}
	b.StopTimer()
	if responseTestBenchErr != nil || responseTestBenchMediaType != textPlainCharset ||
		buf.String() != "responseTest scalar payload" {
		b.Fatalf("scalar serialization = (%q, %q, %v)", responseTestBenchMediaType, buf.String(), responseTestBenchErr)
	}
}

func BenchmarkResponseWriterStatus(b *testing.B) {
	rw := &pooledResponseWriter{w: responseTestNewBenchWriter(), headedStatus: true, statusCode: http.StatusCreated}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		responseTestBenchStatus = rw.status()
	}
	b.StopTimer()
	if responseTestBenchStatus != http.StatusCreated {
		b.Fatalf("status = %d, want %d", responseTestBenchStatus, http.StatusCreated)
	}
}

func BenchmarkResponseWriterWriteHeader(b *testing.B) {
	sink := responseTestNewBenchWriter()
	rw := &pooledResponseWriter{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		*rw = pooledResponseWriter{w: sink}
		sink.status = 0
		rw.WriteHeader(http.StatusCreated)
	}
	b.StopTimer()
	if rw.status() != http.StatusCreated {
		b.Fatalf("WriteHeader status = %d, want %d", rw.status(), http.StatusCreated)
	}
}

func BenchmarkResponseWriterWrite(b *testing.B) {
	sink := responseTestNewBenchWriter()
	rw := &pooledResponseWriter{}
	payload := []byte("responseTest writer payload")
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		*rw = pooledResponseWriter{w: sink}
		sink.lastWrite = nil
		responseTestBenchN, responseTestBenchErr = rw.Write(payload)
	}
	b.StopTimer()
	if responseTestBenchErr != nil || responseTestBenchN != len(payload) ||
		string(sink.lastWrite) != string(payload) {
		b.Fatalf("Write = (%d, %v, %q), want (%d, nil, %q)",
			responseTestBenchN, responseTestBenchErr, string(sink.lastWrite), len(payload), payload)
	}
}

func BenchmarkResponseWriterFlush(b *testing.B) {
	sink := responseTestNewBenchWriter()
	rw := &pooledResponseWriter{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		*rw = pooledResponseWriter{w: sink, headedStatus: true, statusCode: http.StatusCreated}
		sink.flushes = 0
		rw.Flush()
	}
	b.StopTimer()
	if sink.flushes != 1 {
		b.Fatalf("Flush calls = %d, want 1", sink.flushes)
	}
}

func BenchmarkResponseWriterPublicView(b *testing.B) {
	sink := responseTestNewBenchWriter()
	writer := &pooledResponseWriter{w: sink}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		responseTestBenchView = writer.acquirePublicResponseWriter(0)
		releasePublicResponseWriter(responseTestBenchView)
	}
	b.StopTimer()
	if responseTestBenchView == nil {
		b.Fatal("public response writer view is nil")
	}
}

func BenchmarkResponseWriterReplaceStatus(b *testing.B) {
	sink := responseTestNewBenchWriter()
	rw := &pooledResponseWriter{}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		*rw = pooledResponseWriter{w: sink, headedStatus: true, statusCode: http.StatusCreated}
		rw.replaceStatus(http.StatusInternalServerError)
	}
	b.StopTimer()
	if rw.status() != http.StatusInternalServerError {
		b.Fatalf("replaced status = %d, want %d", rw.status(), http.StatusInternalServerError)
	}
}
