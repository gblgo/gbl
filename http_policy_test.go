// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompressionNegotiation(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	e.setCompress(DefaultCompression)
	payload := strings.Repeat("compressible text ", 200)
	e.registerRoute(methodGet, "/large", func() string { return payload }, nil)
	e.registerRoute(methodGet, "/small", func() string { return "hello" }, nil)
	e.generateRoute()
	for _, tc := range []struct {
		route, encoding string
		compressed      bool
		status          int
	}{
		{"/large", "x-gzip;q=0.5", true, 200},
		{"/large", "gzip;q=0,*;q=1", false, 200},
		{"/large", "gzip;q=1.1", false, 200},
		{"/large", "gzip;q=0.7;q=0.5", false, 200},
		{"/large", "gzip;Q=1.000", true, 200},
		{"/small", "gzip", false, 200},
		{"/small", "identity;q=0, gzip", true, 200},
		{"/small", "*;q=0", false, 406},
		{"/small", "*;q=0,identity", false, 200},
	} {
		req := httptest.NewRequest("GET", tc.route, nil)
		req.Header.Set("Accept-Encoding", tc.encoding)
		w := httptest.NewRecorder()
		w.Header().Set("Etag", `"tag"`)
		w.Header().Set("Digest", "old")
		e.ServeHTTP(w, req)
		if w.Code != tc.status || (w.Header().Get("Content-Encoding") == "gzip") != tc.compressed || !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("%s %s: %d %v", tc.route, tc.encoding, w.Code, w.Header())
			continue
		}
		data := w.Body.Bytes()
		if tc.compressed {
			if w.Header().Get("Etag") != `W/"tag"` || w.Header().Get("Digest") != "" {
				t.Errorf("stale headers %v", w.Header())
			}
			r, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			data, err = io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
		}
		want := payload
		if tc.route == "/small" {
			want = "hello"
		}
		if tc.status == 406 {
			want = ""
		}
		if string(data) != want {
			t.Errorf("%s: decoded %d bytes want %d", tc.encoding, len(data), len(want))
		}
	}
}

func TestPreflightPolicy(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	e.useCors(&CorsConfig{AllowedOrigins: []string{" https://app.test "}, AllowedMethods: []string{"post", "get"}, AllowedHeaders: []string{"X-ID", "X-Name"}, MaxAge: 1500 * time.Millisecond, AllowCredentials: true})
	h := newCorsHandler(e, e.cors)
	for _, tc := range []struct {
		origin, method, headers string
		status                  int
	}{
		{"https://app.test", "POST", "x-id, X-NAME", 204},
		{"https://app.test", "PATCH", "x-id", 403},
		{"https://app.test", "GET", "x-other", 403},
		{"https://other.test", "POST", "x-id", 403},
		{"https://app.test", "GET", "x-id, bad name", 403},
	} {
		r := httptest.NewRequest("OPTIONS", "/orders", nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set(accessControlRequestMethod, tc.method)
		r.Header.Set(accessControlRequestHeaders, tc.headers)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || len(w.Header().Values("Vary")) != 3 {
			t.Errorf("%+v -> %d %v", tc, w.Code, w.Header())
		}
		if tc.status == 204 && (w.Header().Get(accessControlAllowOrigin) != tc.origin || w.Header().Get(accessControlMaxAge) != "2" || w.Header().Get(accessControlAllowCredentials) != "true") {
			t.Error(w.Header())
		}
	}
}

func TestAmbiguousOrigin(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	e.registerRoute(methodGet, "/info", func() string { return "ok" }, nil)
	e.generateRoute()
	for _, origin := range []string{"https://app.test", "*"} {
		h := newCorsHandler(e, &CorsConfig{AllowedOrigins: []string{origin}, AllowedMethods: []string{"GET"}})
		for _, values := range [][]string{
			{"https://app.test", "https://other.test"},
			{"https://app.test, https://other.test"},
			{""},
		} {
			for _, method := range []string{"GET", "OPTIONS"} {
				req := httptest.NewRequest(method, "/info", nil)
				for _, v := range values {
					req.Header.Add("Origin", v)
				}
				if method == "OPTIONS" {
					req.Header.Set(accessControlRequestMethod, "GET")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Header().Get(accessControlAllowOrigin) != "" || method == "OPTIONS" && w.Code != http.StatusForbidden || method == "GET" && w.Code != http.StatusOK {
					t.Errorf("%s %s %q -> %d %v", origin, method, values, w.Code, w.Header())
				}
			}
		}
	}
}
