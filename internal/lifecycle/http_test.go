// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package lifecycle

import "testing"

func TestBeginPanicUnwindsOnlyOnce(t *testing.T) {
	x := HTTP{Client: true}
	cleaned := 0
	func() {
		defer func() {
			if recover() != "start" {
				t.Fatal("original failure lost")
			}
		}()
		x.Begin([]Hook{func(*HTTP) func() { return func() { cleaned++ } }, func(*HTTP) func() { panic("start") }})
	}()
	if cleaned != 1 {
		t.Fatal("begin failed before the caller could install cleanup")
	}
	x.End()
	if !x.Panicked || cleaned != 1 {
		t.Fatal("cleanup count", cleaned)
	}
}

func TestNilPanicIsRecorded(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	x := HTTP{Client: true}
	x.Begin([]Hook{func(*HTTP) func() { return func() { panic(nil) } }})
	x.End()
	if !x.Panicked || x.Err == nil {
		t.Error("nil panic disappeared")
	}
}
