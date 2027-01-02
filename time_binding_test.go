// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestTimestampBinding(t *testing.T) {
	type Filter struct{ When time.Time }
	e := newEngine()
	defer e.cancelStreams()
	e.registerRoute(methodGet, "/find", func(f Filter) string { return f.When.Format(time.RFC3339) }, []string{"f"})
	e.registerRoute(methodGet, "/date", func(when *time.Time) string {
		if when == nil {
			return "missing"
		}
		return when.Format(time.RFC3339)
	}, []string{"when"})
	e.generateRoute()
	for _, path := range []string{"/date", "/find"} {
		for _, value := range []string{"2026-12-31T10:00:00Z", "invalid"} {
			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequest("GET", path+"?when="+value, nil))
			if value == "invalid" {
				if w.Code != 400 {
					t.Errorf("invalid input: %d %s", w.Code, w.Body)
				}
				continue
			}
			if w.Code != 200 || w.Body.String() != value {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
		}
	}
}
