// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package snapshot

import "testing"

func TestNilPanicKeepsOldSnapshot(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	var reg Registry
	get := Bind[int](&reg, "n", func(v int) error {
		if v == 2 {
			panic(nil)
		}
		return nil
	})
	n := 1
	decode := func(_ string, dst any) error { *dst.(*int) = n; return nil }
	if err := reg.Publish(decode); err != nil {
		t.Fatal(err)
	}
	n = 2
	if err := reg.Publish(decode); err == nil || get() != 1 {
		t.Fatal("validator panic reported as success", err)
	}
	n = 3
	if err := reg.Publish(decode, func() error { panic(nil) }); err == nil || get() != 1 {
		t.Fatal("commit panic reported as success", err)
	}
}
