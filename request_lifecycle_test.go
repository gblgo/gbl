// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestMiddlewareBodyReplay(t *testing.T) {
	type marker struct{}
	type payload struct{ Name string }
	const body = `{"u":{"name":"Ada"}}`
	for _, size := range []int{0, 4, len(body) + 1} {
		e := newEngine()
		defer e.cancelStreams()
		calls := 0
		e.use(func(c *Context) {
			if c.Method() != "POST" || c.Path() != "/users/7" || c.RoutePattern() != "/users/{id}" || c.PathParam("id") != "7" || c.RequestURI() != "/users/7?q=one&q=two" || c.Host() == "" || c.RemoteAddr() == "" {
				t.Error("request metadata missing")
			}
			if c.ContentLength() != int64(len(body)) || c.ContentType() != "application/json" {
				t.Error("body metadata")
			}
			if v, ok := c.Cookie("sid"); !ok || v != "abc" {
				t.Error("cookie")
			}
			h, q := c.HeaderValues("X-Id"), c.QueryValues("q")
			if !slices.Equal(h, []string{"a", "b"}) || !slices.Equal(q, []string{"one", "two"}) {
				t.Fatalf("multi values: %q, %q", h, q)
			}
			h[0], q[0] = "bad", "bad"
			if c.Header("X-Id") != "a" || c.Query("q") != "one" {
				t.Error("slices alias request data")
			}
			c.Set("key", 42)
			c.Set("nil", nil)
			if _, ok := c.Get[string]("key"); ok {
				t.Error("incorrect type accepted")
			}
			if _, ok := c.Get[any]("nil"); !ok {
				t.Error("explicit nil missing")
			}
			c.WithContext(context.WithValue(c.Context(), marker{}, true))
			b := c.Body()
			if b != c.Body() {
				t.Error("body wrapped twice")
			}
			prefix, err := io.ReadAll(io.LimitReader(b, int64(size)))
			if err != nil || string(prefix) != body[:min(size, len(body))] {
				t.Fatalf("prefix %q: %v", prefix, err)
			}
			c.Next()
			if first := c.Result(); first != "Ada" || c.Result() != first || c.StatusCode() != 200 || c.Size() != 3 || c.IsWritten() {
				t.Errorf("staged response result=%v status=%d size=%d written=%v", c.Result(), c.StatusCode(), c.Size(), c.IsWritten())
			}
		})
		e.registerRoute(methodPost, "/users/{id}", func(c *Context, id int, u payload) string {
			calls++
			if id != 7 || c.Context().Value(marker{}) != true || c.Value[int]("key") != 42 {
				t.Error("handler state")
			}
			return u.Name
		}, []string{"c", "id", "u"})
		e.generateRoute()
		r := httptest.NewRequest("POST", "/users/7?q=one&q=two", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header["X-Id"] = []string{"a", "b"}
		r.AddCookie(&http.Cookie{Name: "sid", Value: "abc"})
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if calls != 1 || w.Code != 200 || w.Body.String() != "Ada" {
			t.Errorf("prefix=%d calls=%d status=%d body=%q", size, calls, w.Code, w.Body.String())
		}
	}
}

type replayFault struct{ reads, closes int }

func (f *replayFault) Read(b []byte) (int, error) {
	f.reads++
	return copy(b, "ab"), io.ErrUnexpectedEOF
}
func (f *replayFault) Close() error { f.closes++; return nil }

func TestRecordedStreamError(t *testing.T) {
	src := new(replayFault)
	b := acquireRecordedRequestBody(src)
	defer releaseRecordedRequestBody(b)
	var buf [8]byte
	if n, err := b.Read(buf[:]); n != 2 || err != io.ErrUnexpectedEOF {
		t.Fatal(n, err)
	}
	if n, err := b.Read(buf[:]); n != 0 || err != io.ErrUnexpectedEOF {
		t.Fatal(n, err)
	}
	replay := b.replay()
	data, err := io.ReadAll(replay)
	if string(data) != "ab" || err != io.ErrUnexpectedEOF || src.reads != 1 {
		t.Fatal(string(data), err, src.reads)
	}
	if err := replay.Close(); err != nil || src.closes != 1 {
		t.Fatal(err, src.closes)
	}
	r := httptest.NewRequest("PATCH", "/", io.NopCloser(strings.NewReader("raw")))
	if err := replayUnsupportedRequestBody(r); err != nil || r.ContentLength != 3 {
		t.Fatal(err, r.ContentLength)
	}
	data, err = io.ReadAll(r.Body)
	if err != nil || string(data) != "raw" {
		t.Fatal(string(data), err)
	}
	if err = r.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRequestErrorClassification(t *testing.T) {
	disk := &os.PathError{Op: "write", Path: "private", Err: os.ErrPermission}
	for _, tc := range []struct {
		cause, errorClass error
		code              int
	}{
		{disk, classifyMultipartParseError(disk), 500},
		{disk, classifyBodyReadError(disk), 500},
		{io.ErrUnexpectedEOF, classifyBodyReadError(io.ErrUnexpectedEOF), 400},
		{io.ErrUnexpectedEOF, classifyMultipartParseError(io.ErrUnexpectedEOF), 400},
		{errRequestBodyTooLarge, classifyBodyReadError(&http.MaxBytesError{Limit: 1}), 413},
	} {
		status, msg := requestErrorResponse(tc.errorClass)
		if status != tc.code || !errors.Is(tc.errorClass, tc.cause) || strings.Contains(msg, "private") || tc.errorClass.Error() == "" {
			t.Errorf("status=%d text=%q cause=%v", status, msg, tc.errorClass)
		}
	}
	if !isRequestBodyTooLarge(&http.MaxBytesError{Limit: 3}) || isRequestBodyTooLarge(io.EOF) {
		t.Error("wrong size classification")
	}
	for _, major := range []int{1, 2} {
		w := httptest.NewRecorder()
		r := &http.Request{ProtoMajor: major}
		closeBodyLimitConnection(r, w)
		if r.Close != (major == 1) || (w.Header().Get("Connection") == "close") != (major == 1) {
			t.Fatal("connection close", major)
		}
	}
}

func TestAbortedMiddleware(t *testing.T) {
	for _, status := range []int{204, 403, 422} {
		e := newEngine()
		defer e.cancelStreams()
		e.use(func(c *Context) {
			if status == 403 {
				c.AbortWithStatusString(status, "no")
			}
			c.AbortWithStatusJSON(status, map[string]bool{"aborted": true})
		})
		e.registerRoute(methodGet, "/stop", func() string { t.Error("handler called"); return "oops" }, nil)
		e.generateRoute()
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", "/stop", nil))
		want := map[int]string{204: "", 403: "no", 422: `{"aborted":true}`}
		if w.Code != status || w.Body.String() != want[status] {
			t.Errorf("abort %d: %d %q", status, w.Code, w.Body.String())
		}
	}
}

func TestOptionalWriterInterfaces(t *testing.T) {
	for flags := writerCapability(0); flags < 8; flags++ {
		w := httptest.NewRecorder()
		rw := &pooledResponseWriter{w: struct{ http.ResponseWriter }{w}}
		view := rw.acquirePublicResponseWriter(flags)
		_, flush := view.(http.Flusher)
		_, hijack := view.(http.Hijacker)
		_, push := view.(http.Pusher)
		if flush != (flags&writerCapabilityFlush != 0) || hijack != (flags&writerCapabilityHijack != 0) || push != (flags&writerCapabilityPush != 0) {
			t.Errorf("flags %d", flags)
		}
		if unwrapResponseWriter(view) != rw {
			t.Fatal("incorrect nested writer")
		}
		if n, err := io.WriteString(view, "hi"); n != 2 || err != nil {
			t.Fatal(n, err)
		}
		if n, err := view.(io.ReaderFrom).ReadFrom(strings.NewReader("!")); n != 1 || err != nil || rw.size() != 3 || w.Body.String() != "hi!" {
			t.Fatal(n, err)
		}
		if f, ok := view.(http.Flusher); ok {
			f.Flush()
			if err := http.NewResponseController(view).Flush(); !errors.Is(err, http.ErrNotSupported) {
				t.Fatal("flush", err)
			}
		}
		if h, ok := view.(http.Hijacker); ok {
			if _, _, err := h.Hijack(); !errors.Is(err, http.ErrNotSupported) {
				t.Fatal("hijack", err)
			}
		}
		if p, ok := view.(http.Pusher); ok {
			if err := p.Push("/x", nil); !errors.Is(err, http.ErrNotSupported) {
				t.Fatal("push", err)
			}
		}
		releasePublicResponseWriter(view)
	}
}
