// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
	"github.com/gblgo/gbl/requestscope"
)

func TestHTTPObservation(t *testing.T) {
	type marker struct{}
	e := newEngine()
	e.clientScope = true
	var completed, handled int
	var status, size int
	var route, method string
	var crashed bool
	var task func()
	e.httpHooks = []lifecycle.Hook{func(x *lifecycle.HTTP) func() {
		x.Context = context.WithValue(x.Context, marker{}, "server")
		x.Trace = context.WithValue(context.Background(), marker{}, "trace")
		x.Blocked = x.Route == "/blocked"
		return func() {
			completed++
			status, size, route, method, crashed = x.Status, x.Bytes, x.Route, x.Method, x.Panicked
			if x.Started.IsZero() || x.Duration < 0 || (x.Route == "/items/{id}" && x.Duration < time.Millisecond) {
				t.Error("missing duration")
			}
		}
	}}
	e.middlewares = append(e.middlewares, func(c *Context) {
		if c.Context().Value(marker{}) != "server" {
			t.Error("no observer context")
		}
		c.WithContext(context.WithValue(c.Context(), marker{}, "middleware"))
		if c.RoutePattern() == "/items/{id}" && c.Path() != "/items/74" {
			t.Error(c.Path())
		}
		c.Next()
	})
	e.registerRoutes([]Route{
		{Method: "GET", Path: "/items/{id}", ParamNames: []string{"id"}, Handler: func(id int) string {
			handled++
			time.Sleep(2 * time.Millisecond)
			if requestscope.Context().Value(marker{}) != "middleware" || requestscope.Current() != nil {
				t.Error("scope")
			}
			task = requestscope.Wrap(func() {
				if requestscope.Context().Value(marker{}) != nil || requestscope.TraceContext().Value(marker{}) != "trace" {
					t.Error("detached trace")
				}
			})
			return "result"
		}},
		{Method: "GET", Path: "/blocked", Handler: func() { t.Error("blocked handler ran") }},
		{Method: "GET", Path: "/fail", Handler: func() { panic("fail") }},
	})
	e.generateRoute()
	h := e.buildHandler()
	for i, tc := range []struct {
		verb, path, label string
		code              int
	}{
		{"GET", "/items/74", "/items/{id}", 200},
		{"GET", "/blocked", "/blocked", 429},
		{"GET", "/fail", "/fail", 500},
		{"GET", "/unknown/12", "<unmatched>", 404},
		{"POST", "/items/12", "<unmatched>", 405},
		{"CUSTOM", "/x", "<unmatched>", 501},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.verb, tc.path, nil))
		if completed != i+1 || route != tc.label || w.Code != tc.code || status != w.Code || size != w.Body.Len() || crashed != (tc.path == "/fail") {
			t.Errorf("%s %s (%s) got %d/%d bytes %d/%d route=%q panic=%v", tc.verb, tc.path, method, status, w.Code, size, w.Body.Len(), route, crashed)
		}
		if tc.verb == "CUSTOM" && method != "_OTHER" {
			t.Error("unbounded method")
		}
	}
	if handled != 1 || requestscope.TraceContext() != nil || task == nil {
		t.Fatal("scope not released")
	}
	task()
	if requestscope.TraceContext() != nil {
		t.Fatal("trace leaked")
	}
	cors := newCorsHandler(e, &CorsConfig{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}})
	for _, verb := range []string{"GET", "DELETE"} {
		before := completed
		w := httptest.NewRecorder()
		req := httptest.NewRequest("OPTIONS", "/items/234", nil)
		req.Header.Set("Origin", "https://example.org")
		req.Header.Set("Access-Control-Request-Method", verb)
		cors.ServeHTTP(w, req)
		if completed != before+1 || route != "<preflight>" || status != w.Code || size != w.Body.Len() || verb == "DELETE" && status != 403 {
			t.Fatalf("preflight %s status %d/%d bytes %d/%d route %s", verb, status, w.Code, size, w.Body.Len(), route)
		}
	}
}
