// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mwTestNewEngine(t *testing.T, handler any, middleware ...HandlerFunc) *engine {
	t.Helper()
	e := testNewEngine(t)
	e.use(middleware...)
	e.register(methodGet, "/test", handler)
	e.generateRoute()
	return e
}

// mwTestCompress builds the production compression middleware with its default
// gzip seam. Tests that need to inject a gzip failure use compress directly with
// the engine seam they want to exercise.
func mwTestCompress(level int) HandlerFunc {
	return compress(level, writeGzipAndClose)
}

func mwTestGzipResponse(e http.Handler, encodings ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://example.test/test", nil)
	for _, encoding := range encodings {
		req.Header.Add(acceptEncoding, encoding)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func mwTestRequireGzipBody(t *testing.T, rec *httptest.ResponseRecorder, want []byte) {
	t.Helper()
	if got := rec.Header().Get(contentEncoding); got != encodingGzip {
		t.Fatalf("Content-Encoding = %q, want %q", got, encodingGzip)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("open gzip body: %v", err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if err := zr.Close(); err != nil {
		t.Fatalf("close gzip body: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("decompressed body differs: got %d bytes, want %d", len(got), len(want))
	}
}

func mwTestRequirePlainBody(t *testing.T, rec *httptest.ResponseRecorder, want []byte) {
	t.Helper()
	if got := rec.Header().Get(contentEncoding); got != empty {
		t.Fatalf("Content-Encoding = %q, want no encoding", got)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("body differs: got %q, want %q", got, want)
	}
}

func mwTestHeaderHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, comma) {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func mwTestRequireVary(t *testing.T, header http.Header, tokens ...string) {
	t.Helper()
	for _, token := range tokens {
		if !mwTestHeaderHasToken(header, vary, token) {
			t.Errorf("Vary %q does not contain %q; all values: %q", header.Values(vary), token, header.Values(vary))
		}
	}
}

// mwTestCompressResponse drives the post-handler middleware contract directly.
// stagedType and wireType are separate so the test can distinguish the
// serialization result's MIME type from the header actually sent to the client.
func mwTestCompressResponse(level int, stagedType, wireType string, body []byte, encoding string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rw := &pooledResponseWriter{w: rec}
	req := httptest.NewRequest(http.MethodGet, "http://example.test/test", nil)
	req.Header.Set(acceptEncoding, encoding)
	c := &Context{
		request:     req,
		writer:      rw,
		bytes:       body,
		contentType: stagedType,
		handled:     true,
	}
	if wireType != empty {
		rw.Header().Set(contentType, wireType)
	}
	mwTestCompress(level)(c)
	if bodyAllowedForStatus(rw.status()) {
		rw.writeHeader()
		_, _ = rw.Write(c.bytes)
	}
	if c.responseBuf != nil {
		releaseResponseBuffer(c.responseBuf)
		c.responseBuf = nil
	}
	return rec
}

func TestAcceptsGzip(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   bool
	}{
		{name: "absent", header: empty, want: false},
		{name: "gzip", header: "gzip", want: true},
		{name: "legacy x-gzip", header: "x-gzip", want: true},
		{name: "case and whitespace", header: " br ;q=0.2, GZip ; q=0.7 ", want: true},
		{name: "quality zero", header: "gzip;q=0", want: false},
		{name: "fractional zero", header: "gzip;q=0.000", want: false},
		{name: "quality parameter case", header: "gzip; Q = 0 ; version=1", want: false},
		{name: "positive quality", header: "gzip;q=0.001", want: true},
		{name: "unrelated coding", header: "br, deflate", want: false},
		{name: "wildcard", header: "*", want: true},
		{name: "weighted wildcard", header: "*;q=0.4", want: true},
		{name: "wildcard refused", header: "*;q=0", want: false},
		{name: "explicit refusal beats wildcard", header: "*;q=1, gzip;q=0", want: false},
		{name: "legacy refusal beats wildcard", header: "x-gzip;q=0, *;q=1", want: false},
		{name: "explicit acceptance beats wildcard refusal", header: "*;q=0, gzip;q=0.5", want: true},
		{name: "explicit refusal with other codings", header: "gzip;q=0, br;q=1", want: false},
		{name: "invalid quality text", header: "gzip;q=foo", want: false},
		{name: "NaN quality", header: "gzip;q=NaN", want: false},
		{name: "infinite quality", header: "gzip;q=Inf", want: false},
		{name: "quality above one", header: "gzip;q=2", want: false},
		{name: "negative quality", header: "gzip;q=-1", want: false},
		{name: "too many decimals", header: "gzip;q=0.1234", want: false},
		{name: "one with nonzero decimals", header: "gzip;q=1.001", want: false},
		{name: "missing integer", header: "gzip;q=.5", want: false},
		{name: "missing quality value", header: "gzip;q", want: false},
		{name: "duplicate quality", header: "gzip;q=0;q=1", want: false},
		{name: "invalid explicit beats wildcard", header: "*;q=1, gzip;q=foo", want: false},
		{name: "conflicting explicit entries", header: "gzip;q=0, gzip;q=1", want: false},
		{name: "invalid wildcard", header: "*;q=NaN", want: false},
		{name: "zero without fraction digits", header: "gzip;q=0.", want: false},
		{name: "one without fraction digits", header: "gzip;q=1.", want: true},
		{name: "one with zero decimals", header: "gzip;q=1.000", want: true},
		{name: "unknown parameter", header: "gzip;version=1", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := acceptsGzip(tt.header); got != tt.want {
				t.Fatalf("acceptsGzip(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}

func TestParseEncodingQuality(t *testing.T) {
	tests := []struct {
		params string
		want   float64
		ok     bool
	}{
		{params: empty, want: 1, ok: true},
		{params: ";version=1", want: 1, ok: true},
		{params: ";q=0.5", want: 0.5, ok: true},
		{params: ";q=1.000", want: 1, ok: true},
		{params: ";q=0.", want: 0, ok: true},
		{params: ";q=", ok: false},
		{params: ";q", ok: false},
		{params: ";q=0;q=1", ok: false},
		{params: ";q=0.0000", ok: false},
		{params: ";q=0.a", ok: false},
		{params: ";q=1.0a", ok: false},
		{params: ";q=1.001", ok: false},
		{params: ";q=+1", ok: false},
		{params: ";q=1e-1", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.params, func(t *testing.T) {
			got, ok := parseEncodingQuality(tt.params)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("parseEncodingQuality(%q) = (%v, %t), want (%v, %t)",
					tt.params, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestCompressQualityLevels(t *testing.T) {
	body := []byte(strings.Repeat("compressible payload\n", 80))
	valid := []struct {
		name  string
		level int
	}{
		{name: "store only", level: NoCompression},
		{name: "best speed", level: BestSpeed},
		{name: "huffman only", level: HuffmanOnly},
		{name: "default", level: DefaultCompression},
		{name: "best compression", level: BestCompression},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(tt.level))
			rec := mwTestGzipResponse(e, "gzip")
			mwTestRequireGzipBody(t, rec, body)
			mwTestRequireVary(t, rec.Header(), acceptEncoding)
			if got := rec.Header().Get("Content-Length"); got != empty {
				t.Errorf("Content-Length = %q, want it removed after compression", got)
			}
		})
	}

	for _, level := range []int{HuffmanOnly - 1, BestCompression + 1} {
		t.Run(fmt.Sprintf("invalid level %d", level), func(t *testing.T) {
			e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(level))
			rec := mwTestGzipResponse(e, "gzip")
			mwTestRequirePlainBody(t, rec, body)
		})
	}
}

func TestSetCompressInstallsGlobalPolicy(t *testing.T) {
	body := []byte(strings.Repeat("compressible payload\n", 80))
	e := testNewEngine(t)
	e.setCompress(DefaultCompression)
	e.register(methodGet, "/test", func() string { return string(body) })
	e.generateRoute()

	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	mwTestRequireVary(t, rec.Header(), acceptEncoding)
}

func TestSetCompressUsesEngineGzipSeam(t *testing.T) {
	calls := 0
	e := testNewEngine(t)
	e.gzipWriteAndClose = func(io.WriteCloser, []byte) (error, error) {
		calls++
		return nil, nil
	}
	e.setCompress(DefaultCompression)
	e.register(methodGet, "/test", func() string { return strings.Repeat("compressible payload\n", 80) })
	e.generateRoute()

	_ = mwTestGzipResponse(e, encodingGzip)
	if calls != 1 {
		t.Fatalf("engine gzip seam calls = %d, want 1", calls)
	}
}

func TestPublicSetCompressInstallsPolicy(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	SetCompress(DefaultCompression)
	body := []byte(strings.Repeat("compressible payload\n", 80))
	Get("/test", func() string { return string(body) })
	e.generateRoute()

	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	testRequirePanic(t, func() { SetCompress(BestSpeed) })
}

func TestSetCompressRejectsSecondCall(t *testing.T) {
	e := testNewEngine(t)
	e.setCompress(DefaultCompression)
	testRequirePanic(t, func() { e.setCompress(BestSpeed) })
}

func TestSetCompressRejectsInvalidLevel(t *testing.T) {
	e := testNewEngine(t)
	testRequirePanic(t, func() { e.setCompress(BestCompression + 1) })
}

func TestCompressNoCompressionKeepsGzipForLargerOutput(t *testing.T) {
	body := make([]byte, minCompressSize+128)
	var state uint32 = 1
	for i := range body {
		state = state*1664525 + 1013904223
		body[i] = byte(state >> 24)
	}
	e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(NoCompression))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
}

func TestCompressThreshold(t *testing.T) {
	for _, size := range []int{minCompressSize - 1, minCompressSize, minCompressSize + 1} {
		t.Run(fmt.Sprintf("body size %d", size), func(t *testing.T) {
			body := bytes.Repeat([]byte("x"), size)
			e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression))
			rec := mwTestGzipResponse(e, "gzip")
			mwTestRequireVary(t, rec.Header(), acceptEncoding)
			if size < minCompressSize {
				mwTestRequirePlainBody(t, rec, body)
				return
			}
			mwTestRequireGzipBody(t, rec, body)
		})
	}
}

func TestCompressSkipsLargerOutput(t *testing.T) {
	body := make([]byte, 4096)
	state := uint32(1)
	for i := range body {
		state = state*1664525 + 1013904223
		body[i] = byte(state >> 24)
	}
	e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequirePlainBody(t, rec, body)
	mwTestRequireVary(t, rec.Header(), acceptEncoding)
}

func TestCompressWeakensStrongETag(t *testing.T) {
	body := []byte(strings.Repeat("etag payload\n", 100))
	e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
		w.Header().Set("Etag", `"strong"`)
		return string(body)
	}, mwTestCompress(DefaultCompression))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	if got := rec.Header().Get("Etag"); got != `W/"strong"` {
		t.Fatalf("ETag = %q, want weak gzip variant", got)
	}
}

func TestCompressClearsPlaintextRepresentationHeaders(t *testing.T) {
	body := []byte(strings.Repeat("representation payload\n", 80))
	headers := []string{
		"Content-Length",
		"Content-MD5",
		"Digest",
		"Content-Digest",
		"Repr-Digest",
		"Content-Range",
	}
	e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
		for _, name := range headers {
			w.Header().Set(name, "plaintext-bound-value")
		}
		return string(body)
	}, mwTestCompress(DefaultCompression))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	for _, name := range headers {
		if values := rec.Header().Values(name); len(values) != 0 {
			t.Errorf("%s = %q, want removed after compression", name, values)
		}
	}
}

func TestCompressPreservesContentRangeForRequestedRangeNotSatisfiable(t *testing.T) {
	body := []byte(strings.Repeat("range payload\n", 100))
	e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
		w.Header().Set("Content-Range", "bytes */2048")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return string(body)
	}, mwTestCompress(DefaultCompression))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	if got := rec.Header().Get("Content-Range"); got != "bytes */2048" {
		t.Fatalf("Content-Range = %q, want preserved 416 range", got)
	}
}

func TestCompressSkipsPartialContent(t *testing.T) {
	body := strings.Repeat("partial content payload\n", 80)
	e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
		w.Header().Set("Content-Range", "bytes 0-1023/2048")
		w.WriteHeader(http.StatusPartialContent)
		return body
	}, mwTestCompress(DefaultCompression))
	rec := mwTestGzipResponse(e, "gzip")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != body {
		t.Fatalf("partial content response = (%d, %d bytes), want uncompressed 206 body", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 0-1023/2048" {
		t.Fatalf("Content-Range = %q, want preserved range", got)
	}
	if got := rec.Header().Get(contentEncoding); got != empty {
		t.Fatalf("Content-Encoding = %q, want no compression for 206", got)
	}
}

func TestCompressMIME(t *testing.T) {
	body := bytes.Repeat([]byte("mime payload"), 100)
	tests := []struct {
		mime string
		want bool
	}{
		{mime: empty, want: false},
		{mime: applicationJsonCharset, want: true},
		{mime: " Application/JSON ; charset=UTF-8", want: true},
		{mime: "application/xml", want: true},
		{mime: "text/html", want: true},
		{mime: textPlainCharset, want: true},
		{mime: "text/xml", want: true},
		{mime: "text/css", want: true},
		{mime: "text/javascript", want: true},
		{mime: "application/javascript", want: true},
		{mime: "application/x-javascript", want: true},
		{mime: "application/xhtml+xml", want: true},
		{mime: "application/rss+xml", want: true},
		{mime: "application/atom+xml", want: true},
		{mime: "application/svg+xml", want: true},
		{mime: "image/svg+xml", want: true},
		{mime: "text/custom; charset=utf-8", want: true},
		{mime: "image/png", want: false},
		{mime: "image/jpeg", want: false},
		{mime: "video/mp4", want: false},
		{mime: "audio/mpeg", want: false},
		{mime: "application/pdf", want: false},
		{mime: "application/zip", want: false},
		{mime: "application/octet-stream", want: false},
	}
	for _, tt := range tests {
		name := tt.mime
		if name == empty {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			rec := mwTestCompressResponse(DefaultCompression, tt.mime, tt.mime, body, "gzip")
			mwTestRequireVary(t, rec.Header(), acceptEncoding)
			if tt.want {
				mwTestRequireGzipBody(t, rec, body)
			} else {
				mwTestRequirePlainBody(t, rec, body)
			}
		})
	}
}

func TestCompressUsesActualResponseMIME(t *testing.T) {
	body := []byte(strings.Repeat("actual mime\n", 100))
	t.Run("binary wire header prevents compression", func(t *testing.T) {
		setBinary := func(c *Context) {
			c.Next()
			c.writer.Header().Set(contentType, "image/png")
		}
		e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression), setBinary)
		rec := mwTestGzipResponse(e, "gzip")
		if got := rec.Header().Get(contentType); got != "image/png" {
			t.Fatalf("Content-Type = %q, want image/png", got)
		}
		mwTestRequirePlainBody(t, rec, body)
	})

	t.Run("text wire header permits compression", func(t *testing.T) {
		rec := mwTestCompressResponse(DefaultCompression, "image/png", "text/plain; charset=utf-8", body, "gzip")
		mwTestRequireGzipBody(t, rec, body)
	})
}

func TestCompressVary(t *testing.T) {
	body := []byte(strings.Repeat("vary", 400))
	t.Run("present for small response", func(t *testing.T) {
		e := mwTestNewEngine(t, func() string { return "small" }, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		mwTestRequireVary(t, rec.Header(), acceptEncoding)
	})

	t.Run("present when gzip refused", func(t *testing.T) {
		e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip;q=0")
		mwTestRequireVary(t, rec.Header(), acceptEncoding)
		mwTestRequirePlainBody(t, rec, body)
	})

	t.Run("preserves existing values", func(t *testing.T) {
		addVary := func(c *Context) {
			c.Next()
			c.writer.Header().Add(vary, headerOrigin)
		}
		e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression), addVary)
		rec := mwTestGzipResponse(e, "gzip")
		mwTestRequireVary(t, rec.Header(), acceptEncoding, headerOrigin)
	})

	t.Run("handler cannot overwrite it", func(t *testing.T) {
		e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
			w.Header().Set(vary, headerOrigin)
			return string(body)
		}, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		mwTestRequireVary(t, rec.Header(), acceptEncoding, headerOrigin)
	})
}

func TestCompressStackedMiddleware(t *testing.T) {
	body := []byte(strings.Repeat("stacked gzip\n", 100))
	e := mwTestNewEngine(t, func() string { return string(body) },
		mwTestCompress(DefaultCompression), mwTestCompress(BestSpeed))
	rec := mwTestGzipResponse(e, "gzip")
	mwTestRequireGzipBody(t, rec, body)
	if got := rec.Header().Values(contentEncoding); len(got) != 1 || got[0] != encodingGzip {
		t.Fatalf("Content-Encoding values = %q, want exactly [gzip]", got)
	}
	mwTestRequireVary(t, rec.Header(), acceptEncoding)
}

func TestCompressSkipsIneligibleResponses(t *testing.T) {
	body := []byte(strings.Repeat("ineligible", 200))
	for _, status := range []int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified} {
		t.Run(fmt.Sprintf("status %d", status), func(t *testing.T) {
			e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
				w.WriteHeader(status)
				return string(body)
			}, mwTestCompress(DefaultCompression))
			rec := mwTestGzipResponse(e, "gzip")
			if rec.Code != status {
				t.Fatalf("status = %d, want %d", rec.Code, status)
			}
			if got := rec.Header().Get(contentEncoding); got != empty {
				t.Errorf("Content-Encoding = %q, want no encoding", got)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("body has %d bytes, want none", rec.Body.Len())
			}
			mwTestRequireVary(t, rec.Header(), acceptEncoding)
		})
	}

	t.Run("already encoded", func(t *testing.T) {
		e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
			w.Header().Set(contentEncoding, "br")
			return string(body)
		}, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		if got := rec.Body.Bytes(); !bytes.Equal(got, body) {
			t.Fatalf("body differs: got %d bytes, want %d", len(got), len(body))
		}
		if got := rec.Header().Get(contentEncoding); got != "br" {
			t.Errorf("Content-Encoding = %q, want br", got)
		}
	})

	t.Run("direct write", func(t *testing.T) {
		e := mwTestNewEngine(t, func(w http.ResponseWriter) {
			_, _ = w.Write(body)
		}, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		mwTestRequirePlainBody(t, rec, body)
	})

	t.Run("flushed response", func(t *testing.T) {
		e := mwTestNewEngine(t, func(w http.ResponseWriter) string {
			w.(http.Flusher).Flush()
			return string(body)
		}, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		mwTestRequirePlainBody(t, rec, body)
	})

	t.Run("aborted handler", func(t *testing.T) {
		e := mwTestNewEngine(t, func(c *Context) { c.AbortWithStatusString(http.StatusNoContent, "") }, mwTestCompress(DefaultCompression))
		rec := mwTestGzipResponse(e, "gzip")
		if got := rec.Header().Get(contentEncoding); got != empty {
			t.Errorf("Content-Encoding = %q, want no encoding", got)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("body has %d bytes, want none", rec.Body.Len())
		}
		mwTestRequireVary(t, rec.Header(), acceptEncoding)
	})
}

func TestCompressMultiLineAcceptEncoding(t *testing.T) {
	body := []byte(strings.Repeat("multi-line encoding\n", 80))
	tests := []struct {
		name      string
		encodings []string
		wantGzip  bool
	}{
		{name: "gzip on second line", encodings: []string{"br", "gzip"}, wantGzip: true},
		{name: "wildcard on second line", encodings: []string{"deflate", "*;q=0.5"}, wantGzip: true},
		{name: "refusal on second line", encodings: []string{"*;q=1", "gzip;q=0"}, wantGzip: false},
		{name: "explicit acceptance on first line", encodings: []string{"gzip;q=1", "*;q=0"}, wantGzip: true},
		{name: "explicit refusal on first line", encodings: []string{"gzip;q=0", "*;q=1"}, wantGzip: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := mwTestNewEngine(t, func() string { return string(body) }, mwTestCompress(DefaultCompression))
			rec := mwTestGzipResponse(e, tt.encodings...)
			mwTestRequireVary(t, rec.Header(), acceptEncoding)
			if tt.wantGzip {
				mwTestRequireGzipBody(t, rec, body)
			} else {
				mwTestRequirePlainBody(t, rec, body)
			}
		})
	}
}

func mwTestCORSConfig() *CorsConfig {
	return &CorsConfig{
		AllowedOrigins:   []string{"https://app.example.test", "https://admin.example.test"},
		AllowedMethods:   []string{"GET", "POST"},
		AllowedHeaders:   []string{"Content-Type", "X-Trace-Id"},
		ExposedHeaders:   []string{"X-Response-Id", "X-Rate-Limit"},
		AllowCredentials: true,
		MaxAge:           90 * time.Second,
	}
}

func mwTestCORSHandler(t *testing.T, config *CorsConfig) http.Handler {
	t.Helper()
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	e.register(methodGet, "/test", func() string { return "ok" })
	e.register(methodPost, "/test", func() string { return "ok" })
	e.useCors(config)
	e.generateRoute()
	return e.buildHandler()
}

func mwTestCORSRequest(handler http.Handler, method, origin string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://example.test/test", nil)
	if origin != empty {
		req.Header.Set(headerOrigin, origin)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestCORSDeepCopy(t *testing.T) {
	config := &CorsConfig{
		AllowedOrigins:   []string{"https://one.example", "https://two.example"},
		AllowedMethods:   []string{" get ", "post"},
		AllowedHeaders:   []string{"Content-Type", "X-One"},
		ExposedHeaders:   []string{"X-Result", "X-Count"},
		AllowCredentials: false,
		MaxAge:           time.Minute,
	}
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	e.register(methodGet, "/test", func() string { return "ok" })
	e.register(methodPost, "/test", func() string { return "ok" })
	e.useCors(config)
	owned := e.cors
	if owned == config {
		t.Fatal("engine retained the caller's CorsConfig pointer")
	}
	wantMethods := []string{"GET", "POST"}
	if !reflect.DeepEqual(owned.AllowedMethods, wantMethods) {
		t.Fatalf("installed methods = %q, want normalized %q", owned.AllowedMethods, wantMethods)
	}

	config.AllowedOrigins[0] = "https://attacker.example"
	config.AllowedMethods[0] = "DELETE"
	config.AllowedHeaders[0] = "X-Attacker"
	config.ExposedHeaders[0] = "X-Attacker"
	config.AllowCredentials = true
	config.MaxAge = 24 * time.Hour

	if got, want := owned.AllowedOrigins, []string{"https://one.example", "https://two.example"}; !reflect.DeepEqual(got, want) {
		t.Errorf("installed origins changed to %q, want %q", got, want)
	}
	if !reflect.DeepEqual(owned.AllowedMethods, wantMethods) {
		t.Errorf("installed methods changed to %q, want %q", owned.AllowedMethods, wantMethods)
	}
	if got, want := owned.AllowedHeaders, []string{"Content-Type", "X-One"}; !reflect.DeepEqual(got, want) {
		t.Errorf("installed headers changed to %q, want %q", got, want)
	}
	if got, want := owned.ExposedHeaders, []string{"X-Result", "X-Count"}; !reflect.DeepEqual(got, want) {
		t.Errorf("installed exposed headers changed to %q, want %q", got, want)
	}
	if owned.AllowCredentials {
		t.Error("installed AllowCredentials changed to true")
	}
	if owned.MaxAge != time.Minute {
		t.Errorf("installed MaxAge = %v, want 1m", owned.MaxAge)
	}

	e.generateRoute()
	handler := e.buildHandler()
	actual := mwTestCORSRequest(handler, http.MethodGet, "https://one.example", nil)
	if got := actual.Header().Get(accessControlAllowOrigin); got != "https://one.example" {
		t.Errorf("Allow-Origin = %q, want original allowed origin", got)
	}
	if got := actual.Header().Get(accessControlExposeHeaders); got != "X-Result, X-Count" {
		t.Errorf("Expose-Headers = %q, want original list", got)
	}
	if got := actual.Header().Get(accessControlAllowCredentials); got != empty {
		t.Errorf("Allow-Credentials = %q, want absent", got)
	}
	preflight := mwTestCORSRequest(handler, http.MethodOptions, "https://one.example", map[string]string{
		accessControlRequestMethod:  "POST",
		accessControlRequestHeaders: "content-type, x-one",
	})
	if preflight.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", preflight.Code)
	}
	if got := preflight.Header().Get(accessControlMaxAge); got != "60" {
		t.Errorf("Max-Age = %q, want 60", got)
	}
	attacker := mwTestCORSRequest(handler, http.MethodOptions, "https://attacker.example", map[string]string{
		accessControlRequestMethod: "POST",
	})
	if attacker.Code != http.StatusForbidden {
		t.Errorf("mutated origin status = %d, want 403", attacker.Code)
	}
}

func TestCORSActualRequests(t *testing.T) {
	t.Run("allowed credentialed origin", func(t *testing.T) {
		handler := mwTestCORSHandler(t, mwTestCORSConfig())
		origin := "https://APP.example.test"
		rec := mwTestCORSRequest(handler, http.MethodGet, origin, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != origin {
			t.Errorf("Allow-Origin = %q, want echoed %q", got, origin)
		}
		if got := rec.Header().Get(accessControlAllowCredentials); got != headerTrue {
			t.Errorf("Allow-Credentials = %q, want true", got)
		}
		if got := rec.Header().Get(accessControlExposeHeaders); got != "X-Response-Id, X-Rate-Limit" {
			t.Errorf("Expose-Headers = %q", got)
		}
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("disallowed simple request passes through", func(t *testing.T) {
		handler := mwTestCORSHandler(t, mwTestCORSConfig())
		rec := mwTestCORSRequest(handler, http.MethodGet, "https://other.example", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != empty {
			t.Errorf("Allow-Origin = %q, want absent", got)
		}
		if got := rec.Header().Get(accessControlAllowCredentials); got != empty {
			t.Errorf("Allow-Credentials = %q, want absent", got)
		}
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("simple request method is enforced", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedMethods = []string{http.MethodGet}
		handler := mwTestCORSHandler(t, config)
		rec := mwTestCORSRequest(handler, http.MethodPost, "https://APP.example.test", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != empty {
			t.Errorf("Allow-Origin = %q, want absent for disallowed method", got)
		}
	})

	t.Run("same-origin request has no allow headers", func(t *testing.T) {
		handler := mwTestCORSHandler(t, mwTestCORSConfig())
		rec := mwTestCORSRequest(handler, http.MethodGet, empty, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != empty {
			t.Errorf("Allow-Origin = %q, want absent", got)
		}
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("wildcard without credentials", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedOrigins = []string{asterisk}
		config.AllowCredentials = false
		handler := mwTestCORSHandler(t, config)
		rec := mwTestCORSRequest(handler, http.MethodGet, "https://any.example", nil)
		if got := rec.Header().Get(accessControlAllowOrigin); got != asterisk {
			t.Errorf("Allow-Origin = %q, want *", got)
		}
		if got := rec.Header().Get(accessControlAllowCredentials); got != empty {
			t.Errorf("Allow-Credentials = %q, want absent", got)
		}
		if mwTestHeaderHasToken(rec.Header(), vary, headerOrigin) {
			t.Errorf("wildcard response unnecessarily varies on Origin: %q", rec.Header().Values(vary))
		}
	})

	t.Run("wildcard whitespace is normalized", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedOrigins = []string{" \t*\r\n"}
		config.AllowCredentials = false
		handler := mwTestCORSHandler(t, config)
		rec := mwTestCORSRequest(handler, http.MethodGet, "https://any.example", nil)
		if got := rec.Header().Get(accessControlAllowOrigin); got != asterisk {
			t.Errorf("Allow-Origin = %q, want *", got)
		}
	})

	t.Run("explicit origin whitespace is normalized", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedOrigins = []string{" https://APP.example.test "}
		handler := mwTestCORSHandler(t, config)
		origin := "https://APP.example.test"
		rec := mwTestCORSRequest(handler, http.MethodGet, origin, nil)
		if got := rec.Header().Get(accessControlAllowOrigin); got != origin {
			t.Errorf("Allow-Origin = %q, want echoed %q", got, origin)
		}
	})
}

func TestCORSRejectedRequestsStripApplicationPolicyHeaders(t *testing.T) {
	policyHeaders := []string{
		accessControlAllowOrigin,
		accessControlAllowCredentials,
		accessControlExposeHeaders,
		accessControlAllowMethods,
		accessControlAllowHeaders,
		accessControlMaxAge,
	}
	newHandler := func(t *testing.T, config *CorsConfig) http.Handler {
		t.Helper()
		e := newEngine()
		t.Cleanup(e.cancelStreams)
		e.use(func(c *Context) {
			for _, field := range policyHeaders {
				c.writer.Header().Set(field, "forged")
			}
			c.Next()
		})
		e.register(methodGet, "/test", func() string { return "ok" })
		e.register(methodPost, "/test", func() string { return "ok" })
		e.useCors(config)
		e.generateRoute()
		return e.buildHandler()
	}
	assertAbsent := func(t *testing.T, header http.Header) {
		t.Helper()
		for _, field := range policyHeaders {
			if got := header.Get(field); got != empty {
				t.Errorf("%s = %q on rejected CORS response, want absent", field, got)
			}
		}
	}

	t.Run("origin denied", func(t *testing.T) {
		rec := mwTestCORSRequest(newHandler(t, mwTestCORSConfig()), http.MethodGet, "https://other.example", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		assertAbsent(t, rec.Header())
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("stopped chain still commits through policy writer", func(t *testing.T) {
		e := newEngine()
		t.Cleanup(e.cancelStreams)
		e.use(func(c *Context) {
			for _, field := range policyHeaders {
				c.writer.Header().Set(field, "forged")
			}
			c.Next()
			c.stopChain()
		})
		e.register(methodGet, "/test", func() {})
		e.useCors(mwTestCORSConfig())
		e.generateRoute()

		rec := mwTestCORSRequest(e.buildHandler(), http.MethodGet, "https://other.example", nil)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("response = %d %q, want empty 200", rec.Code, rec.Body.String())
		}
		assertAbsent(t, rec.Header())
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("method denied", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedMethods = []string{http.MethodGet}
		rec := mwTestCORSRequest(newHandler(t, config), http.MethodPost, "https://app.example.test", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		assertAbsent(t, rec.Header())
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})

	t.Run("wildcard method denied without vary writer", func(t *testing.T) {
		config := mwTestCORSConfig()
		config.AllowedOrigins = []string{asterisk}
		config.AllowCredentials = false
		config.AllowedMethods = []string{http.MethodGet}
		rec := mwTestCORSRequest(newHandler(t, config), http.MethodPost, "https://any.example", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		assertAbsent(t, rec.Header())
	})

	t.Run("prefilled preflight rejection", func(t *testing.T) {
		handler := newHandler(t, mwTestCORSConfig())
		req := httptest.NewRequest(http.MethodOptions, "http://example.test/test", nil)
		req.Header.Set(headerOrigin, "https://other.example")
		req.Header.Set(accessControlRequestMethod, http.MethodPost)
		rec := httptest.NewRecorder()
		for _, field := range policyHeaders {
			rec.Header().Set(field, "forged")
		}
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("preflight status = %d, want 403", rec.Code)
		}
		assertAbsent(t, rec.Header())
		mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
	})

	t.Run("allowed origin remains configuration owned", func(t *testing.T) {
		rec := mwTestCORSRequest(newHandler(t, mwTestCORSConfig()), http.MethodGet, "https://app.example.test", nil)
		if got := rec.Header().Get(accessControlAllowOrigin); got != "https://app.example.test" {
			t.Errorf("Allow-Origin = %q, want configured origin", got)
		}
		if got := rec.Header().Get(accessControlAllowCredentials); got != headerTrue {
			t.Errorf("Allow-Credentials = %q, want true", got)
		}
		if got := rec.Header().Get(accessControlExposeHeaders); got != "X-Response-Id, X-Rate-Limit" {
			t.Errorf("Expose-Headers = %q, want configured value", got)
		}
	})
}

func TestCORSDoesNotMaskUnsupportedFlush(t *testing.T) {
	sink := responseTestNewWriter()
	corsWriter := &corsResponseWriter{ResponseWriter: sink}
	writer := &pooledResponseWriter{w: corsWriter}
	if supportsFlush(writer.w) {
		t.Fatal("CORS wrapper masked an unsupported Flush capability")
	}
	if err := writer.FlushError(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("FlushError = %v, want ErrNotSupported", err)
	}
	if writer.flushed() || len(sink.statuses) != 0 {
		t.Fatalf("unsupported Flush committed a response: flushed=%t statuses=%v", writer.flushed(), sink.statuses)
	}
}

func TestCORSUnsupportedFlushPanicReturns500(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	e.setLogger(&responseTestLogger{})
	e.register(methodGet, "/flush", func(w http.ResponseWriter) {
		_ = http.NewResponseController(w).Flush()
		panic("flush failed")
	})
	e.useCors(&CorsConfig{
		AllowedOrigins: []string{"https://app.example.test"},
		AllowedMethods: []string{http.MethodGet},
	})
	e.generateRoute()
	sink := responseTestNewWriter()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/flush", nil)
	request.Header.Set(headerOrigin, "https://app.example.test")
	e.ServeHTTP(sink, request)
	if sink.finalStatus != http.StatusInternalServerError ||
		sink.body.String() != http.StatusText(http.StatusInternalServerError) {
		t.Fatalf("response = (%d, %q), want generic 500", sink.finalStatus, sink.body.String())
	}
}

func TestCORSResponseWriterUnwrap(t *testing.T) {
	sink := httptest.NewRecorder()
	writer := &corsResponseWriter{ResponseWriter: sink}
	if writer.Unwrap() != sink {
		t.Fatal("corsResponseWriter.Unwrap did not return the underlying writer")
	}
}

func TestCORSResponseWriterAppliesPolicyTo101(t *testing.T) {
	t.Run("denied origin strips forged policy", func(t *testing.T) {
		sink := responseTestNewWriter()
		sink.header.Set(accessControlAllowOrigin, asterisk)
		writer := &corsResponseWriter{ResponseWriter: sink, clearPolicy: true}
		writer.WriteHeader(http.StatusSwitchingProtocols)
		if got := sink.header.Get(accessControlAllowOrigin); got != empty {
			t.Fatalf("101 Allow-Origin = %q, want cleared", got)
		}
		if !writer.ensured || sink.finalStatus != http.StatusSwitchingProtocols {
			t.Fatalf("101 policy state = (%t, %d), want ensured final 101", writer.ensured, sink.finalStatus)
		}
	})

	t.Run("allowed origin keeps configured policy", func(t *testing.T) {
		sink := responseTestNewWriter()
		writer := &corsResponseWriter{
			ResponseWriter: sink,
			policySet:      true,
			allowOrigin:    "https://app.example.test",
		}
		writer.WriteHeader(http.StatusSwitchingProtocols)
		if got := sink.header.Get(accessControlAllowOrigin); got != "https://app.example.test" {
			t.Fatalf("101 Allow-Origin = %q, want configured origin", got)
		}
	})
}

func TestCORSResponseWriterReset(t *testing.T) {
	writer := &corsResponseWriter{
		ResponseWriter:   httptest.NewRecorder(),
		varyFields:       []string{headerOrigin, accessControlRequestMethod},
		allowOrigin:      "https://app.example.test",
		allowCredentials: true,
		exposeHeaders:    "X-Response-Id, X-Rate-Limit",
		policySet:        true,
		clearPolicy:      true,
		ensured:          true,
	}
	writer.reset()
	if writer.ResponseWriter != nil {
		t.Error("reset retained the response writer")
	}
	if writer.varyFields != nil {
		t.Errorf("reset retained Vary fields: %q", writer.varyFields)
	}
	if writer.allowOrigin != empty {
		t.Errorf("reset retained allow origin %q", writer.allowOrigin)
	}
	if writer.allowCredentials {
		t.Error("reset retained allowCredentials")
	}
	if writer.exposeHeaders != empty {
		t.Errorf("reset retained exposed headers %q", writer.exposeHeaders)
	}
	if writer.policySet {
		t.Error("reset retained policySet")
	}
	if writer.clearPolicy {
		t.Error("reset retained clearPolicy")
	}
	if writer.ensured {
		t.Error("reset retained ensured")
	}
}

func TestCORSResponseWriterReuseIsolation(t *testing.T) {
	explicit := mwTestCORSHandler(t, mwTestCORSConfig())
	allowed := mwTestCORSRequest(explicit, http.MethodGet, "https://app.example.test", nil)
	if got := allowed.Header().Get(accessControlAllowOrigin); got != "https://app.example.test" {
		t.Fatalf("initial Allow-Origin = %q, want configured origin", got)
	}
	if allowed.Header().Get(accessControlAllowCredentials) != headerTrue ||
		allowed.Header().Get(accessControlExposeHeaders) == empty {
		t.Fatalf("initial response did not populate pooled policy state: %v", allowed.Header())
	}

	wildcardConfig := mwTestCORSConfig()
	wildcardConfig.AllowedOrigins = []string{asterisk}
	wildcardConfig.AllowCredentials = false
	wildcardConfig.ExposedHeaders = nil
	wildcard := mwTestCORSHandler(t, wildcardConfig)
	rec := mwTestCORSRequest(wildcard, http.MethodGet, "https://any.example", nil)
	if got := rec.Header().Get(accessControlAllowOrigin); got != asterisk {
		t.Errorf("wildcard Allow-Origin = %q, want *", got)
	}
	if rec.Header().Get(accessControlAllowCredentials) != empty ||
		rec.Header().Get(accessControlExposeHeaders) != empty {
		t.Errorf("wildcard response inherited prior policy headers: %v", rec.Header())
	}
	if mwTestHeaderHasToken(rec.Header(), vary, headerOrigin) {
		t.Errorf("wildcard response inherited prior Vary fields: %q", rec.Header().Values(vary))
	}

	rec = mwTestCORSRequest(explicit, http.MethodGet, empty, nil)
	if rec.Header().Get(accessControlAllowOrigin) != empty ||
		rec.Header().Get(accessControlAllowCredentials) != empty ||
		rec.Header().Get(accessControlExposeHeaders) != empty {
		t.Errorf("same-origin response inherited prior policy headers: %v", rec.Header())
	}

	rec = mwTestCORSRequest(explicit, http.MethodOptions, "https://other.example", map[string]string{
		accessControlRequestMethod: http.MethodPost,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("rejected preflight status = %d, want 403", rec.Code)
	}
	if rec.Header().Get(accessControlAllowOrigin) != empty ||
		rec.Header().Get(accessControlAllowCredentials) != empty ||
		rec.Header().Get(accessControlExposeHeaders) != empty {
		t.Errorf("rejected preflight inherited prior policy headers: %v", rec.Header())
	}
	mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
}

// BenchmarkCORSResponseWriterReuse measures pooled acquisition, policy commit,
// and complete release without request or recorder setup in the timed loops.
func BenchmarkCORSResponseWriterReuse(b *testing.B) {
	varyFields := []string{headerOrigin}
	seed := func(writer *corsResponseWriter) {
		writer.varyFields = varyFields
		writer.policySet = true
		writer.allowOrigin = "https://app.example.test"
		writer.allowCredentials = true
		writer.exposeHeaders = "X-Response-Id"
	}
	b.Run("pool", func(b *testing.B) {
		sink := httptest.NewRecorder()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			writer := acquireCorsResponseWriter(sink)
			seed(writer)
			releaseCorsResponseWriter(writer)
		}
	})
	b.Run("policy", func(b *testing.B) {
		sink := httptest.NewRecorder()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			writer := acquireCorsResponseWriter(sink)
			seed(writer)
			writer.ensurePolicy()
			releaseCorsResponseWriter(writer)
		}
		b.StopTimer()
		if sink.Header().Get(accessControlAllowOrigin) != "https://app.example.test" {
			b.Fatalf("unexpected benchmark policy headers: %v", sink.Header())
		}
	})
}

func TestCORSVarySurvivesHandlerOverride(t *testing.T) {
	for _, mode := range []string{"write", "flush"} {
		t.Run(mode, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			e.use(func(c *Context) {
				c.writer.Header().Set(vary, acceptEncoding)
				if mode == "flush" {
					_ = http.NewResponseController(c.writer).Flush()
				}
				c.Next()
			})
			e.register(methodGet, "/test", func() string { return "ok" })
			e.useCors(mwTestCORSConfig())
			e.generateRoute()

			rec := mwTestCORSRequest(e.buildHandler(), http.MethodGet, "https://app.example.test", nil)
			mwTestRequireVary(t, rec.Header(), headerOrigin, acceptEncoding)
		})
	}
}

func TestCORSPolicyHeadersCannotBeOverriddenAtCommit(t *testing.T) {
	for _, mode := range []string{"writeback", "write", "write-string", "flush", "status"} {
		t.Run(mode, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			e.use(func(c *Context) {
				overwrite := func() {
					c.writer.Header().Set(accessControlAllowOrigin, "https://attacker.example")
					c.writer.Header().Set(accessControlAllowCredentials, "false")
					c.writer.Header().Set(accessControlExposeHeaders, "X-Attacker")
				}
				overwrite()
				c.Next()
				overwrite()
				switch mode {
				case "write":
					_, _ = c.writer.Write([]byte("direct"))
					c.AbortWithStatusString(http.StatusAccepted, "")
				case "write-string":
					_, _ = io.WriteString(c.writer, "direct")
					c.AbortWithStatusString(http.StatusAccepted, "")
				case "flush":
					_ = http.NewResponseController(c.writer).Flush()
					c.AbortWithStatusString(http.StatusAccepted, "")
				case "status":
					c.writer.WriteHeader(http.StatusAccepted)
					c.AbortWithStatusString(http.StatusAccepted, "")
				}
			})
			e.register(methodGet, "/test", func() string { return "ok" })
			e.useCors(mwTestCORSConfig())
			e.generateRoute()

			rec := mwTestCORSRequest(e.buildHandler(), http.MethodGet, "https://app.example.test", nil)
			if got := rec.Header().Get(accessControlAllowOrigin); got != "https://app.example.test" {
				t.Errorf("Allow-Origin = %q, want configured origin", got)
			}
			if got := rec.Header().Get(accessControlAllowCredentials); got != headerTrue {
				t.Errorf("Allow-Credentials = %q, want true", got)
			}
			if got := rec.Header().Get(accessControlExposeHeaders); got != "X-Response-Id, X-Rate-Limit" {
				t.Errorf("Expose-Headers = %q, want configured list", got)
			}
		})
	}

	t.Run("disabled policy headers are removed", func(t *testing.T) {
		e := newEngine()
		t.Cleanup(e.cancelStreams)
		e.use(func(c *Context) {
			c.Next()
			c.writer.Header().Set(accessControlAllowCredentials, headerTrue)
			c.writer.Header().Set(accessControlExposeHeaders, "X-Attacker")
			_, _ = io.WriteString(c.writer, "direct")
			c.AbortWithStatusString(http.StatusAccepted, "")
		})
		e.register(methodGet, "/test", func() string { return "ok" })
		config := mwTestCORSConfig()
		config.AllowCredentials = false
		config.ExposedHeaders = nil
		e.useCors(config)
		e.generateRoute()

		rec := mwTestCORSRequest(e.buildHandler(), http.MethodGet, "https://app.example.test", nil)
		if rec.Header().Get(accessControlAllowCredentials) != empty || rec.Header().Get(accessControlExposeHeaders) != empty {
			t.Fatalf("disabled policy headers survived commit: %v", rec.Header())
		}
	})
}

func TestCORSPreflightRepeatedHeaderLines(t *testing.T) {
	newRequest := func(handler http.Handler, lines ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, "http://example.test/test", nil)
		req.Header.Set(headerOrigin, "https://app.example.test")
		req.Header.Set(accessControlRequestMethod, http.MethodPost)
		for _, line := range lines {
			req.Header.Add(accessControlRequestHeaders, line)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("forbidden header on a later line", func(t *testing.T) {
		rec := newRequest(mwTestCORSHandler(t, mwTestCORSConfig()), "Content-Type", "X-Forbidden")
		if rec.Code != http.StatusForbidden || rec.Body.String() != corsHeaderNotAllowed+"\n" {
			t.Fatalf("repeated header response = %d %q, want 403 header rejection", rec.Code, rec.Body.String())
		}
	})

	allowed := make([]string, corsMaxPreflightHeaders+1)
	for i := range allowed {
		allowed[i] = fmt.Sprintf("X-Header-%d", i)
	}
	config := mwTestCORSConfig()
	config.AllowedHeaders = allowed
	handler := mwTestCORSHandler(t, config)
	split := corsMaxPreflightHeaders/2 + 1
	first := strings.Join(allowed[:split], ",")
	second := strings.Join(allowed[split:corsMaxPreflightHeaders], ",")

	t.Run("exactly 128 across lines", func(t *testing.T) {
		rec := newRequest(handler, first, second)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("128-header response = %d %q, want 204", rec.Code, rec.Body.String())
		}
	})

	t.Run("129 across lines", func(t *testing.T) {
		rec := newRequest(handler, first, second+","+allowed[corsMaxPreflightHeaders])
		if rec.Code != http.StatusForbidden || rec.Body.String() != corsHeaderNotAllowed+"\n" {
			t.Fatalf("129-header response = %d %q, want 403 header rejection", rec.Code, rec.Body.String())
		}
	})
}

func TestCORSPreflightAllowLists(t *testing.T) {
	for _, size := range []int{2, corsLinearScanLimit + 1} {
		t.Run(fmt.Sprintf("list size %d", size), func(t *testing.T) {
			origins := make([]string, size)
			methods := make([]string, size)
			headers := make([]string, size)
			for i := range size {
				origins[i] = fmt.Sprintf("https://origin-%d.example", i)
				methods[i] = fmt.Sprintf("METHOD-%d", i)
				headers[i] = fmt.Sprintf("X-Header-%d", i)
			}
			methods[0], methods[1] = "GET", "POST"
			headers[0], headers[1] = "Content-Type", "X-Trace-Id"
			config := &CorsConfig{
				AllowedOrigins: origins,
				AllowedMethods: methods,
				AllowedHeaders: headers,
				MaxAge:         1500 * time.Millisecond,
			}
			handler := mwTestCORSHandler(t, config)
			origin := origins[size-1]
			method := strings.ToLower(methods[size-1])
			header := strings.ToLower(headers[size-1])
			rec := mwTestCORSRequest(handler, http.MethodOptions, origin, map[string]string{
				accessControlRequestMethod:  method,
				accessControlRequestHeaders: " " + header + " , " + headers[0] + " ",
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204; body: %q", rec.Code, rec.Body.String())
			}
			if rec.Body.Len() != 0 {
				t.Errorf("preflight body = %q, want empty", rec.Body.String())
			}
			if got := rec.Header().Get(accessControlAllowOrigin); got != origin {
				t.Errorf("Allow-Origin = %q, want %q", got, origin)
			}
			if got, want := rec.Header().Get(accessControlAllowMethods), strings.Join(methods, ", "); got != want {
				t.Errorf("Allow-Methods = %q, want %q", got, want)
			}
			if got, want := rec.Header().Get(accessControlAllowHeaders), strings.Join(headers, ", "); got != want {
				t.Errorf("Allow-Headers = %q, want %q", got, want)
			}
			if got := rec.Header().Get(accessControlMaxAge); got != "2" {
				t.Errorf("Max-Age = %q, want rounded-up seconds 2", got)
			}
			mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
		})
	}
}

func TestCORSPreflightRejections(t *testing.T) {
	tests := []struct {
		name       string
		origin     string
		method     string
		headers    string
		wantStatus int
		wantBody   string
		wantOrigin string
	}{
		{
			name: "origin denied", origin: "https://other.example", method: "POST",
			wantStatus: http.StatusForbidden, wantBody: corsOriginNotAllowed + "\n",
		},
		{
			name: "method denied", origin: "https://app.example.test", method: "DELETE",
			wantStatus: http.StatusForbidden, wantBody: corsMethodNotAllowed + "\n", wantOrigin: "https://app.example.test",
		},
		{
			name: "header denied", origin: "https://app.example.test", method: "POST", headers: "Content-Type, X-Forbidden",
			wantStatus: http.StatusForbidden, wantBody: corsHeaderNotAllowed + "\n", wantOrigin: "https://app.example.test",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := mwTestCORSHandler(t, mwTestCORSConfig())
			rec := mwTestCORSRequest(handler, http.MethodOptions, tt.origin, map[string]string{
				accessControlRequestMethod:  tt.method,
				accessControlRequestHeaders: tt.headers,
			})
			if rec.Code != tt.wantStatus || rec.Body.String() != tt.wantBody {
				t.Fatalf("response = %d %q, want %d %q", rec.Code, rec.Body.String(), tt.wantStatus, tt.wantBody)
			}
			if got := rec.Header().Get(accessControlAllowOrigin); got != tt.wantOrigin {
				t.Errorf("Allow-Origin = %q, want %q", got, tt.wantOrigin)
			}
			if got := rec.Header().Get(accessControlAllowMethods); got != empty {
				t.Errorf("Allow-Methods = %q on rejection, want absent", got)
			}
			if got := rec.Header().Get(accessControlAllowHeaders); got != empty {
				t.Errorf("Allow-Headers = %q on rejection, want absent", got)
			}
			mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
		})
	}

	t.Run("too many requested headers", func(t *testing.T) {
		allowed := make([]string, corsMaxPreflightHeaders)
		requested := make([]string, corsMaxPreflightHeaders+1)
		for i := range allowed {
			allowed[i] = fmt.Sprintf("X-Header-%d", i)
		}
		for i := range requested {
			requested[i] = fmt.Sprintf("X-Header-%d", i)
		}
		config := mwTestCORSConfig()
		config.AllowedHeaders = allowed
		handler := mwTestCORSHandler(t, config)
		rec := mwTestCORSRequest(handler, http.MethodOptions, "https://app.example.test", map[string]string{
			accessControlRequestMethod:  "POST",
			accessControlRequestHeaders: strings.Join(requested, ","),
		})
		if rec.Code != http.StatusForbidden || rec.Body.String() != corsHeaderNotAllowed+"\n" {
			t.Fatalf("response = %d %q, want 403 header rejection", rec.Code, rec.Body.String())
		}
		mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
	})
}

func TestContainsFold(t *testing.T) {
	values := []string{"GET", "Post", "X-Trace-ID"}
	tests := []struct {
		target string
		want   bool
	}{
		{target: "get", want: true},
		{target: "POST", want: true},
		{target: "x-trace-id", want: true},
		{target: "GETTING", want: false},
		{target: " GET", want: false},
		{target: empty, want: false},
	}
	for _, tt := range tests {
		if got := containsFold(values, tt.target); got != tt.want {
			t.Errorf("containsFold(%q) = %v, want %v", tt.target, got, tt.want)
		}
	}
	if containsFold(nil, "GET") {
		t.Error("containsFold(nil, GET) = true, want false")
	}
}

func TestContainsInMap(t *testing.T) {
	long := strings.Repeat("A", 300)
	values := map[string]struct{}{
		"get": {}, "post": {}, "x-trace-id": {}, "äbc": {}, strings.ToLower(long): {},
	}
	tests := []struct {
		target string
		want   bool
	}{
		{target: "GET", want: true},
		{target: "Post", want: true},
		{target: "X-TRACE-ID", want: true},
		{target: "ÄBC", want: true},
		{target: long, want: true},
		{target: "GETTING", want: false},
		{target: " GET", want: false},
		{target: empty, want: false},
	}
	for _, tt := range tests {
		if got := containsInMap(values, tt.target); got != tt.want {
			t.Errorf("containsInMap(%q) = %v, want %v", tt.target, got, tt.want)
		}
	}
	if containsInMap(nil, "GET") {
		t.Error("containsInMap(nil, GET) = true, want false")
	}
}

type middlewareEdgeLockCheckingLogger struct {
	*logTestCaptureLogger
	t *testing.T
	e *engine
}

func (l *middlewareEdgeLockCheckingLogger) Error(msg string, kv ...any) {
	if !l.e.assemblyMu.TryLock() {
		l.t.Error("middleware failure ran while assemblyMu was held")
	} else {
		l.e.assemblyMu.Unlock()
	}
	l.logTestCaptureLogger.Error(msg, kv...)
}

func TestMiddlewareEdgeNilMiddlewareRejectedAtomically(t *testing.T) {
	tests := []struct {
		name    string
		reason  string
		prepare func(*engine) (func(...HandlerFunc), func() []HandlerFunc)
	}{
		{
			name:   "Use",
			reason: "gbl: Use middleware must not be nil",
			prepare: func(e *engine) (func(...HandlerFunc), func() []HandlerFunc) {
				return e.use, func() []HandlerFunc { return e.middlewares }
			},
		},
		{
			name:   "GroupUse",
			reason: "gbl: GroupUse middleware must not be nil",
			prepare: func(e *engine) (func(...HandlerFunc), func() []HandlerFunc) {
				group := e.group("/group")
				return func(middleware ...HandlerFunc) { group.GroupUse(middleware...) },
					func() []HandlerFunc { return group.(*routeGroup).middlewares }
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			capture := &logTestCaptureLogger{}
			logTestStoreLogger(e, &middlewareEdgeLockCheckingLogger{logTestCaptureLogger: capture, t: t, e: e})
			add, chain := tt.prepare(e)
			valid := func(*Context) {}
			add(valid)
			before := len(chain())

			recovered := logTestPanicValue(func() { add(valid, nil, valid) })
			if recovered != tt.reason {
				t.Fatalf("nil middleware panic = %#v, want %q", recovered, tt.reason)
			}
			if got := len(chain()); got != before {
				t.Fatalf("rejected batch changed middleware count from %d to %d", before, got)
			}
			if len(capture.records) != 1 {
				t.Fatalf("nil middleware logged %d records, want 1", len(capture.records))
			}
			record := capture.records[0]
			if record.level != "ERROR" || record.msg != "startup aborted" || len(record.kv) != 2 || record.kv[0] != "reason" || record.kv[1] != tt.reason {
				t.Fatalf("nil middleware log record = %#v", record)
			}

			add(valid)
			if got := len(chain()); got != before+1 {
				t.Fatalf("valid middleware after rejected batch count = %d, want %d", got, before+1)
			}
			before = len(chain())
			e.runState.Store(runStateStarting)
			recovered = logTestPanicValue(func() { add(nil) })
			frozen := "gbl: " + tt.name + " must be called before Run; the engine is read-only while serving"
			if recovered != frozen {
				t.Fatalf("frozen nil middleware panic = %#v, want %q", recovered, frozen)
			}
			if got := len(chain()); got != before {
				t.Fatalf("frozen middleware call changed count from %d to %d", before, got)
			}
		})
	}
}

func TestMiddlewareEdgeCompressSkipsAbortedResult(t *testing.T) {
	calls := 0
	writeAndClose := func(io.WriteCloser, []byte) (error, error) {
		calls++
		return nil, nil
	}
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible", 200) },
		compress(DefaultCompression, writeAndClose), func(c *Context) {
			c.Next()
			c.stopChain()
		})
	rec := mwTestGzipResponse(e, encodingGzip)
	if calls != 0 {
		t.Fatalf("gzip calls = %d, want 0 for aborted result", calls)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("aborted body = %q, want empty", rec.Body.String())
	}
}

func TestMiddlewareEdgeCompressDoesNotRetryFailedAttempt(t *testing.T) {
	calls := 0
	writeAndClose := func(io.WriteCloser, []byte) (error, error) {
		calls++
		return errors.New("injected gzip failure"), nil
	}
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible", 200) },
		compress(DefaultCompression, writeAndClose), compress(DefaultCompression, writeAndClose))
	rec := mwTestGzipResponse(e, encodingGzip)
	if calls != 1 {
		t.Fatalf("gzip calls = %d, want one shared attempt", calls)
	}
	if rec.Header().Get(contentEncoding) != empty {
		t.Fatalf("Content-Encoding = %q, want absent after failed attempt",
			rec.Header().Get(contentEncoding))
	}
}

func TestMiddlewareEdgeCompressSequentialResponsesStayIsolated(t *testing.T) {

	bodies := [][]byte{
		bytes.Repeat([]byte("first gzip response alpha\n"), 128),
		bytes.Repeat([]byte("second gzip response beta\n"), 96),
		bytes.Repeat([]byte("third gzip response gamma\n"), 160),
	}
	calls := 0
	e := mwTestNewEngine(t, func() string {
		body := bodies[calls]
		calls++
		return string(body)
	}, mwTestCompress(BestSpeed))

	for request, body := range bodies {
		rec := mwTestGzipResponse(e, encodingGzip)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", request, rec.Code)
		}
		mwTestRequireGzipBody(t, rec, body)
		if got := rec.Header().Values(vary); len(got) != 1 || got[0] != acceptEncoding {
			t.Fatalf("request %d Vary = %q, want exactly [Accept-Encoding]", request, got)
		}
	}
	if calls != len(bodies) {
		t.Fatalf("handler calls = %d, want %d", calls, len(bodies))
	}
}

func TestMiddlewareEdgeCompressResetsWriterBeforePooling(t *testing.T) {
	var captured *gzip.Writer
	var staged []byte
	writeAndClose := func(w io.WriteCloser, data []byte) (error, error) {
		captured = w.(*gzip.Writer)
		return writeGzipAndClose(w, data)
	}
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible reset payload\n", 128) },
		func(c *Context) {
			c.Next()
			staged = c.bytes
		},
		compress(DefaultCompression, writeAndClose),
	)
	rec := mwTestGzipResponse(e, encodingGzip)
	if rec.Header().Get(contentEncoding) != encodingGzip || captured == nil || len(staged) == 0 {
		t.Fatalf("compression did not produce a captured writer: header=%q writer=%p staged=%d", rec.Header().Get(contentEncoding), captured, len(staged))
	}
	before := bytes.Clone(staged)
	if _, err := captured.Write([]byte("after pooling")); err != nil {
		t.Fatalf("pooled gzip writer was not reset after Close: %v", err)
	}
	if err := captured.Close(); err != nil {
		t.Fatalf("close reset gzip writer: %v", err)
	}
	captured.Reset(io.Discard)
	if !bytes.Equal(staged, before) {
		t.Fatal("pooled gzip writer retained the released response buffer")
	}
}

func TestMiddlewareEdgeCompressWriterFailures(t *testing.T) {
	writeFailure := errors.New("injected gzip write failure")
	closeFailure := errors.New("injected gzip close failure")
	tests := []struct {
		name     string
		writeErr error
		closeErr error
	}{
		{name: "write failure", writeErr: writeFailure},
		{name: "close failure", closeErr: closeFailure},
		{name: "both failures", writeErr: writeFailure, closeErr: closeFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := bytes.Repeat([]byte("compressible failure payload"), 100)
			calls := 0
			writeAndClose := func(w io.WriteCloser, data []byte) (error, error) {
				if _, ok := w.(*gzip.Writer); !ok {
					t.Fatalf("gzip sink = %T, want *gzip.Writer", w)
				}
				calls++
				if !bytes.Equal(data, body) {
					t.Fatalf("gzip input differs: got %d bytes, want %d", len(data), len(body))
				}
				return tt.writeErr, tt.closeErr
			}
			e := mwTestNewEngine(t, func() string { return string(body) }, compress(DefaultCompression, writeAndClose))
			recorder := mwTestGzipResponse(e, encodingGzip)
			if calls != 1 {
				t.Fatalf("gzip seam calls = %d, want 1", calls)
			}
			mwTestRequirePlainBody(t, recorder, body)
			if got := recorder.Header().Values(vary); len(got) != 1 || got[0] != acceptEncoding {
				t.Fatalf("Vary = %q, want exactly [Accept-Encoding]", got)
			}
		})
	}
}

func TestMiddlewareEdgeCORSCredentialsWildcardRejected(t *testing.T) {
	for _, origin := range []string{"*", " * ", "\t*\r\n"} {
		t.Run("validation "+origin, func(t *testing.T) {
			config := &CorsConfig{
				AllowedOrigins:   []string{origin},
				AllowCredentials: true,
			}
			err := config.validate()
			if err == nil || !strings.Contains(err.Error(), "AllowCredentials") {
				t.Fatalf("validate() error = %v, want credentials/wildcard rejection", err)
			}
		})
	}

	e := newEngine()
	t.Cleanup(e.cancelStreams)
	capture := &logTestCaptureLogger{}
	e.setLogger(capture)
	recovered := logTestPanicValue(func() {
		e.useCors(&CorsConfig{AllowedOrigins: []string{"*"}, AllowCredentials: true})
	})
	err, ok := recovered.(error)
	if !ok || !strings.Contains(err.Error(), "AllowCredentials") {
		t.Fatalf("useCors panic = %#v, want credentials/wildcard error", recovered)
	}
	if e.cors != nil {
		t.Fatal("rejected CORS configuration was installed")
	}
	if len(capture.records) != 1 || capture.records[0].msg != "startup aborted" {
		t.Fatalf("startup records = %#v, want one startup abort", capture.records)
	}
	recovered = logTestPanicValue(func() {
		e.useCors(&CorsConfig{AllowedOrigins: []string{"https://valid.example"}})
	})
	if recovered != "gbl: SetCorsConfig may only be called once" {
		t.Fatalf("valid config after invalid config panic = %#v", recovered)
	}
	if e.cors != nil {
		t.Fatal("rejected second CORS configuration was installed")
	}

	handler := newCorsHandler(e, &CorsConfig{
		AllowedOrigins:   []string{"*"},
		AllowCredentials: true,
	})
	if origin, allowed := handler.matchOrigin("https://any.example"); allowed || origin != empty {
		t.Fatalf("defensive wildcard match = (%q, %t), want rejected", origin, allowed)
	}
}

func TestMiddlewareEdgeCORSConfigOnlyOnce(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	capture := &logTestCaptureLogger{}
	logTestStoreLogger(e, capture)
	e.useCors(&CorsConfig{AllowedOrigins: []string{"https://first.example"}})
	recovered := logTestPanicValue(func() {
		e.useCors(&CorsConfig{AllowedOrigins: []string{"https://second.example"}})
	})
	if recovered != "gbl: SetCorsConfig may only be called once" {
		t.Fatalf("second SetCorsConfig panic = %#v", recovered)
	}
	if e.cors == nil || len(e.cors.AllowedOrigins) != 1 || e.cors.AllowedOrigins[0] != "https://first.example" {
		t.Fatalf("rejected SetCorsConfig changed policy: %#v", e.cors)
	}
}

func TestMiddlewareEdgeCORSCaseAndTrim(t *testing.T) {
	for _, size := range []int{2, corsLinearScanLimit + 1} {
		t.Run(fmt.Sprintf("list size %d", size), func(t *testing.T) {
			origins := make([]string, size)
			methods := make([]string, size)
			headers := make([]string, size)
			for i := range size {
				origins[i] = fmt.Sprintf("https://origin-%d.example", i)
				methods[i] = fmt.Sprintf("METHOD-%d", i)
				headers[i] = fmt.Sprintf("X-Header-%d", i)
			}
			origins[0] = "HTTPS://APP.EXAMPLE.TEST"
			methods[0], methods[1] = " get ", " pOsT "
			headers[0], headers[1] = "Content-Type", "X-TRACE-ID"
			config := &CorsConfig{
				AllowedOrigins: origins,
				AllowedMethods: methods,
				AllowedHeaders: headers,
				MaxAge:         2500 * time.Millisecond,
			}
			handler := mwTestCORSHandler(t, config)
			rec := mwTestCORSRequest(handler, http.MethodOptions, "  https://app.example.test  ", map[string]string{
				accessControlRequestMethod:  "post",
				accessControlRequestHeaders: " x-trace-id , , CONTENT-TYPE , ",
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("preflight status = %d, want 204; body: %q", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get(accessControlAllowOrigin); got != "https://app.example.test" {
				t.Errorf("Allow-Origin = %q, want the trimmed request origin", got)
			}
			wantMethods := append([]string{"GET", "POST"}, methods[2:]...)
			if got := rec.Header().Get(accessControlAllowMethods); got != strings.Join(wantMethods, ", ") {
				t.Errorf("Allow-Methods = %q, want %q", got, strings.Join(wantMethods, ", "))
			}
			if got := rec.Header().Get(accessControlAllowHeaders); got != strings.Join(headers, ", ") {
				t.Errorf("Allow-Headers = %q, want %q", got, strings.Join(headers, ", "))
			}
			if got := rec.Header().Get(accessControlMaxAge); got != "3" {
				t.Errorf("Max-Age = %q, want 3", got)
			}
			mwTestRequireVary(t, rec.Header(), headerOrigin, accessControlRequestMethod, accessControlRequestHeaders)
		})
	}
}

func TestMiddlewareEdgeCORSNilConfigAndBlankOrigin(t *testing.T) {
	t.Run("nil public config", func(t *testing.T) {
		previous := defaultEngine
		e := newEngine()
		defaultEngine = e
		t.Cleanup(func() {
			e.cancelStreams()
			defaultEngine = previous
		})
		SetCorsConfig(nil)
		if e.cors != nil {
			t.Fatal("SetCorsConfig(nil) installed a CORS policy")
		}
		if recovered := logTestPanicValue(func() {
			SetCorsConfig(&CorsConfig{AllowedOrigins: []string{"https://example.com"}})
		}); recovered != "gbl: SetCorsConfig may only be called once" {
			t.Fatalf("second SetCorsConfig panic = %#v", recovered)
		}
	})

	t.Run("nil config leaves engine unwrapped", func(t *testing.T) {
		e := newEngine()
		t.Cleanup(e.cancelStreams)
		e.register(methodGet, "/test", func() string { return "ok" })
		e.useCors(nil)
		e.generateRoute()
		handler := e.buildHandler()
		if handler != e {
			t.Fatalf("buildHandler() = %T, want the unwrapped engine", handler)
		}
		rec := mwTestCORSRequest(handler, http.MethodGet, "https://any.example", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != empty {
			t.Errorf("Allow-Origin = %q with CORS disabled", got)
		}
	})

	t.Run("whitespace-only origin is non-cross-origin", func(t *testing.T) {
		handler := mwTestCORSHandler(t, mwTestCORSConfig())
		rec := mwTestCORSRequest(handler, http.MethodGet, " \t ", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response = %d %q, want 200 ok", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(accessControlAllowOrigin); got != empty {
			t.Errorf("Allow-Origin = %q for blank origin", got)
		}
		mwTestRequireVary(t, rec.Header(), headerOrigin)
	})
}

func TestMiddlewareEdgeCORSMaxAgeBoundaries(t *testing.T) {
	tests := []struct {
		name   string
		maxAge time.Duration
		want   string
	}{
		{name: "zero", maxAge: 0, want: empty},
		{name: "positive subsecond rounds up", maxAge: 999 * time.Millisecond, want: "1"},
		{name: "one second", maxAge: time.Second, want: "1"},
		{name: "fractional seconds round up", maxAge: 1999 * time.Millisecond, want: "2"},
		{name: "large duration", maxAge: 2 * time.Hour, want: "7200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := mwTestCORSHandler(t, &CorsConfig{
				AllowedOrigins: []string{"https://app.example.test"},
				AllowedMethods: []string{http.MethodGet},
				MaxAge:         tt.maxAge,
			})
			rec := mwTestCORSRequest(handler, http.MethodOptions, "https://app.example.test", map[string]string{
				accessControlRequestMethod: http.MethodGet,
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("preflight status = %d, want 204", rec.Code)
			}
			if got := rec.Header().Get(accessControlMaxAge); got != tt.want {
				t.Fatalf("Max-Age = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("negative rejected at startup", func(t *testing.T) {
		if err := (&CorsConfig{MaxAge: -time.Second}).validate(); err == nil ||
			!strings.Contains(err.Error(), "MaxAge") {
			t.Fatalf("negative MaxAge validation = %v, want rejection", err)
		}
	})
}

// middlewareBenchContains keeps benchmark lookup results observable.
var middlewareBenchContains bool

// BenchmarkCORSContains times scan and map lookups separately against the same
// allow-list, target, and last-element hit position. Sizes straddle the production
// scan threshold; even size 8 is mapped here for comparison. Each iteration
// performs exactly one lookup.
func BenchmarkCORSContains(b *testing.B) {
	for _, size := range []int{8, 9, 64} {
		values := make([]string, size)
		for i := range values {
			values[i] = fmt.Sprintf("X-ALLOWED-%02d", i)
		}
		allowedMap := make(map[string]struct{}, len(values))
		for _, value := range values {
			allowedMap[strings.ToLower(value)] = struct{}{}
		}
		targets := []struct {
			name  string
			value string
			want  bool
		}{
			{name: "hit", value: values[size-1], want: true},
			{name: "miss", value: "X-MISSING", want: false},
		}
		for _, target := range targets {
			b.Run(fmt.Sprintf("size=%d/%s/scan", size, target.name), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					middlewareBenchContains = containsFold(values, target.value)
				}
				b.StopTimer()
				if middlewareBenchContains != target.want {
					b.Fatalf("containsFold(%q) = %v, want %v", target.value,
						middlewareBenchContains, target.want)
				}
			})
			b.Run(fmt.Sprintf("size=%d/%s/map", size, target.name), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					middlewareBenchContains = containsInMap(allowedMap, target.value)
				}
				b.StopTimer()
				if middlewareBenchContains != target.want {
					b.Fatalf("containsInMap(%q) = %v, want %v", target.value,
						middlewareBenchContains, target.want)
				}
			})
		}
	}
}

// BenchmarkFrameworkAcceptEncodingValues measures repeated-header scanning without joining.
func BenchmarkFrameworkAcceptEncodingValues(b *testing.B) {
	values := []string{"br", "gzip;q=0.8, deflate;q=0.5"}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		middlewareBenchContains = acceptsGzipValues(values)
	}
	b.StopTimer()
	if !middlewareBenchContains {
		b.Fatal("gzip header values were rejected")
	}
}

// BenchmarkFrameworkCompressHeaders measures framework negotiation and Vary handling only.
func BenchmarkFrameworkCompressHeaders(b *testing.B) {
	header := make(http.Header, 8)
	header.Set(contentType, textPlainCharset)
	accept := "gzip, deflate;q=0.5"
	var accepted, compressible bool
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		header.Del(vary)
		ensureVaryAcceptEncoding(header)
		accepted = acceptsGzip(accept)
		compressible = isCompressible(header.Get(contentType))
	}
	b.StopTimer()
	if !accepted || !compressible || header.Get(vary) != acceptEncoding {
		b.Fatalf("unexpected compression headers: accept=%t compressible=%t vary=%q",
			accepted, compressible, header.Get(vary))
	}
}
