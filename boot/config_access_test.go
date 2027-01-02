// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"strings"
	"testing"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

func BenchmarkConfigAccess(b *testing.B) {
	root, err := parse(strings.NewReader("gbl:\n  business:\n    limit: 10\n    tags: [a,b,c]\n"), "review")
	if err != nil {
		b.Fatal(err)
	}
	var reg snapshot.Registry
	limit := snapshot.Bind[int](&reg, "business.limit", nil)
	tags := snapshot.Bind[[]string](&reg, "business.tags", nil)
	if err = reg.Publish(Config{root: root}.Bind); err != nil {
		b.Fatal(err)
	}
	b.Run("int", func(b *testing.B) {
		for b.Loop() {
			if limit() != 10 {
				b.Fatal()
			}
		}
	})
	b.Run("slice", func(b *testing.B) {
		for b.Loop() {
			if len(tags()) != 3 {
				b.Fatal()
			}
		}
	})
}

func TestMutableReadersAreIsolated(t *testing.T) {
	root, err := parse(strings.NewReader("gbl:\n  business:\n    tags: [a,b]\n    labels: {k: v}\n    nested: [[one]]\n"), "read")
	if err != nil {
		t.Fatal(err)
	}
	var reg snapshot.Registry
	tags := snapshot.Bind[[]string](&reg, "business.tags", nil)
	labels := snapshot.Bind[map[string]string](&reg, "business.labels", nil)
	nested := snapshot.Bind[[][]string](&reg, "business.nested", nil)
	missing := snapshot.Bind[[]string](&reg, "business.empty", nil)
	if err := reg.Publish(Config{root: root}.Bind); err != nil {
		t.Fatal(err)
	}
	tags()[0] = "x"
	labels()["k"] = "y"
	nested()[0][0] = "z"
	if tags()[0] != "a" || labels()["k"] != "v" || nested()[0][0] != "one" || missing() != nil {
		t.Fatal("snapshot unexpectedly mutated")
	}
}
