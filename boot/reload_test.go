// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"errors"
	"strings"
	"testing"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

func TestReloadRollback(t *testing.T) {
	for _, panics := range []bool{false, true} {
		var reg snapshot.Registry
		get := snapshot.Bind[int](&reg, "business.n", nil)
		var r remoteConfig
		var a, b int
		component := func(name string, target *int, fail bool) instance {
			return instance{name: name, Component: Component{Reload: func(c Config) (func() error, error) {
				var next int
				if err := c.Bind("business.n", &next); err != nil {
					return nil, err
				}
				return func() error {
					*target = next
					if fail && next == 2 {
						if panics {
							panic("commit failed")
						}
						return errors.New("commit failed")
					}
					return nil
				}, nil
			}}}
		}
		comps := []instance{component("first", &a, false), component("second", &b, true)}
		for _, v := range []string{"1", "2", "3"} {
			cfg, err := parse(strings.NewReader("gbl:\n  business:\n    n: "+v), "test")
			if err != nil {
				t.Fatal(err)
			}
			err = r.publish(cfg, &reg, comps)
			if (err != nil) != (v == "2") {
				t.Fatalf("value=%s err=%v", v, err)
			}
			want := 1
			if v == "3" {
				want = 3
			}
			if a != want || b != want || get() != want {
				t.Fatalf("commit %s left states %d/%d/%d", v, a, b, get())
			}
		}
	}
}
