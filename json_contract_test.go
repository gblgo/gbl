// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
)

func postJSON(t *testing.T, standard bool, path, target string, args []string, fn any, value any) string {
	t.Helper()
	e := newEngine()
	defer e.cancelStreams()
	e.cfg.StandardJSONBinding = standard
	e.registerRoute(methodPost, path, fn, args)
	e.generateRoute()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	t.Logf("input=%s result=%q", body, w.Body.String())
	return w.Body.String()
}

func TestJSONBodyContracts(t *testing.T) {
	type User struct{ Name string }
	fn := func(u User) string { return u.Name }
	for _, standard := range []bool{false, true} {
		if got := postJSON(t, standard, "/u", "/u", []string{"u"}, fn, map[string]string{"name": "Ada"}); got != "Ada" {
			t.Fatal(got)
		}
		got := postJSON(t, standard, "/u", "/u", []string{"u"}, fn, User{"Ada"})
		if (got == "Ada") != standard {
			t.Fatalf("standard=%t got %q", standard, got)
		}
	}
	type Tagged struct {
		Name string `json:"name"`
	}
	handler := func(id int, user Tagged) string { return fmt.Sprintf("%d/%s", id, user.Name) }
	got := postJSON(t, false, "/u/{id}", "/u/7", []string{"id", "user"}, handler, map[string]any{"user": Tagged{"Ada"}})
	if got != "7/Ada" {
		t.Fatal(got)
	}
}
