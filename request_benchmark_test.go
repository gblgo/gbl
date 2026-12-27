// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Reuse the request and a non-buffering writer to measure the regular Web
// path without allocating a new recorder or connecting to a real listener.
type benchmarkResponse struct {
	header http.Header
	status int
}

func (w *benchmarkResponse) Header() http.Header    { return w.header }
func (w *benchmarkResponse) WriteHeader(status int) { w.status = status }
func (w *benchmarkResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}

func BenchmarkWebRequest(b *testing.B) {
	for _, tc := range []struct {
		name, path string
		route      Route
	}{
		{"Static", "/ping", Route{Method: "GET", Path: "/ping", Handler: func() string { return "ok" }}},
		{"PathID", "/users/42", Route{Method: "GET", Path: "/users/{id}", ParamNames: []string{"id"}, Handler: func(id int) int { return id }}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			e := newEngine()
			e.registerRoutes([]Route{tc.route})
			e.generateRoute()
			h := e.buildHandler()
			req := httptest.NewRequest("GET", tc.path, nil)
			w := &benchmarkResponse{header: make(http.Header)}
			b.ReportAllocs()
			for b.Loop() {
				clear(w.header)
				w.status = 0
				h.ServeHTTP(w, req)
				if w.status != 200 {
					b.Fatalf("GET %s: %d", tc.path, w.status)
				}
			}
		})
	}
}
