// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net/http/httptest"
	"testing"

	"github.com/gblgo/gbl/requestscope"
)

func TestClientHeaders(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		e := newEngine()
		e.clientHeaders = enabled
		req := httptest.NewRequest("GET", "/orders/9", nil)
		req.Header.Set("Id", "inbound")
		var task func()
		check := func() {
			if !enabled {
				if requestscope.Current() != nil {
					t.Error("unexpected request binding")
				}
			} else if got := requestscope.Current().Get("Id"); got != "inbound" {
				t.Errorf("got %q, want original inbound value", got)
			}
		}
		e.middlewares = append(e.middlewares, func(c *Context) {
			check()
			c.request.Header["Id"][0] = "changed"
			c.Next()
			check()
		})
		e.registerRoutes([]Route{{Method: "GET", Path: "/orders/{id}", ParamNames: []string{"id"}, Handler: func(id int64) {
			if id != 9 {
				t.Errorf("unexpected id %d", id)
			}
			check()
			task = requestscope.Wrap(check)
		}}})
		e.generateRoute()
		w := httptest.NewRecorder()
		e.buildHandler().ServeHTTP(w, req)
		if task == nil {
			t.Fatalf("handler not called: %d %s", w.Code, w.Body.String())
		}
		if requestscope.Current() != nil {
			t.Fatal("headers retained after response")
		}
		task()
		if requestscope.Current() != nil {
			t.Fatal("headers retained after task")
		}
	}
}
