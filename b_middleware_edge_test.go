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
	"strings"
	"testing"
	"time"
)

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
			frozen := "gbl." + tt.name + " must be called before Run; the engine is read-only while serving"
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
	old := gzipWriteAndClose
	gzipWriteAndClose = func(io.WriteCloser, []byte) (error, error) {
		calls++
		return nil, nil
	}
	t.Cleanup(func() { gzipWriteAndClose = old })
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible", 200) },
		Compress(DefaultCompression), func(c *Context) {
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
	old := gzipWriteAndClose
	gzipWriteAndClose = func(io.WriteCloser, []byte) (error, error) {
		calls++
		return errors.New("injected gzip failure"), nil
	}
	t.Cleanup(func() { gzipWriteAndClose = old })
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible", 200) },
		Compress(DefaultCompression), Compress(DefaultCompression))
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
	// Different lengths and markers expose stale gzip or response-buffer bytes
	// without assuming sync.Pool reuses a particular object between requests.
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
	}, Compress(BestSpeed))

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
	coverageSeamReplace(t, &gzipWriteAndClose, func(w io.WriteCloser, data []byte) (error, error) {
		captured = w.(*gzip.Writer)
		return writeGzipAndClose(w, data)
	})
	e := mwTestNewEngine(t, func() string { return strings.Repeat("compressible reset payload\n", 128) },
		func(c *Context) {
			c.Next()
			staged = c.bytes
		},
		Compress(DefaultCompression),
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
			coverageSeamReplace(t, &gzipWriteAndClose, func(w io.WriteCloser, data []byte) (error, error) {
				if _, ok := w.(*gzip.Writer); !ok {
					t.Fatalf("gzip sink = %T, want *gzip.Writer", w)
				}
				calls++
				if !bytes.Equal(data, body) {
					t.Fatalf("gzip input differs: got %d bytes, want %d", len(data), len(body))
				}
				return tt.writeErr, tt.closeErr
			})
			e := mwTestNewEngine(t, func() string { return string(body) }, Compress(DefaultCompression))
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
	if recovered != "gbl.SetCorsConfig may only be called once" {
		t.Fatalf("valid config after invalid config panic = %#v", recovered)
	}
	if e.cors != nil {
		t.Fatal("rejected second CORS configuration was installed")
	}

	// Bypass validation only to exercise matchOrigin's defensive credentials
	// guard. Public configuration cannot construct this unsafe combination.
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
	if recovered != "gbl.SetCorsConfig may only be called once" {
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
			if got := rec.Header().Get(accessControlMaxAge); got != "2" {
				t.Errorf("Max-Age = %q, want 2", got)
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
		}); recovered != "gbl.SetCorsConfig may only be called once" {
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
		{name: "negative", maxAge: -time.Second, want: empty},
		{name: "positive subsecond truncates to zero", maxAge: 999 * time.Millisecond, want: "0"},
		{name: "one second", maxAge: time.Second, want: "1"},
		{name: "fractional seconds truncate", maxAge: 1999 * time.Millisecond, want: "1"},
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
}
