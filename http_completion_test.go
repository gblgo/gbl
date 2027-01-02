// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

func TestHTTPHeadBytes(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	counts := make(chan int, 2)
	e.httpHooks = []lifecycle.Hook{func(x *lifecycle.HTTP) func() {
		return func() { counts <- x.Bytes }
	}}
	e.registerRoute(methodGet, "/size", func() string { return "hello" }, nil)
	e.generateRoute()
	s := httptest.NewServer(e)
	defer s.Close()
	client := s.Client()
	client.Timeout = 3 * time.Second
	for _, method := range []string{"GET", "HEAD"} {
		req, err := http.NewRequest(method, s.URL+"/size", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("status=%d err=%v", res.StatusCode, err)
		}
		select {
		case size := <-counts:
			t.Logf("%s response bytes=%d hook=%d", method, n, size)
			if int64(size) != n {
				t.Errorf("%s hook counts bytes not transferred", method)
			}
		case <-time.After(time.Second):
			t.Fatal("no completion event")
		}
	}
}

func TestHTTPHookCleanup(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	cleaned := false
	e.httpHooks = []lifecycle.Hook{
		func(*lifecycle.HTTP) func() { return func() { cleaned = true } },
		func(*lifecycle.HTTP) func() { return func() { panic("callback error") } },
	}
	e.registerRoute(methodGet, "/probe", func() string { return "ok" }, nil)
	e.generateRoute()
	defer func() {
		v := recover()
		if !cleaned || v != nil {
			t.Errorf("earlier cleanup skipped, panic leaving ServeHTTP=%v", v)
		}
	}()
	e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/probe", nil))
}

func TestServerStartHookPanic(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	var statuses []int
	e.httpHooks = []lifecycle.Hook{
		func(x *lifecycle.HTTP) func() {
			return func() {
				if !x.Panicked {
					t.Error("hook panic missing from exchange")
				}
				statuses = append(statuses, x.Status)
			}
		},
		func(*lifecycle.HTTP) func() { panic("start") },
	}
	e.registerRoute(methodGet, "/probe", func() string { return "ok" }, nil)
	e.generateRoute()
	for path, want := range map[string]int{"/probe": 500, "/missing": 404} {
		statuses = nil
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want || len(statuses) != 1 || statuses[0] != want {
			t.Fatalf("%s: response %d, observer %v", path, w.Code, statuses)
		}
	}
	statuses = nil
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/probe", nil)
	req.Header.Set("Origin", "https://example.org")
	req.Header.Set("Access-Control-Request-Method", "GET")
	newCorsHandler(e, &CorsConfig{}).ServeHTTP(w, req)
	if w.Code != 500 || len(statuses) != 1 || statuses[0] != 500 {
		t.Fatalf("preflight: response %d, observer %v", w.Code, statuses)
	}
}
