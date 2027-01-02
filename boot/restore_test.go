// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"errors"
	"slices"
	"testing"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

func TestRestoreSkipsUnappliedVersions(t *testing.T) {
	var a int
	var r remoteConfig
	var registry snapshot.Registry
	comps := []instance{
		{name: "first", Component: Component{Reload: func(c Config) (func() error, error) {
			v := c.root["v"].(int)
			if v == 2 {
				return nil, nil
			}
			return func() error { a = v; return nil }, nil
		}}},
		{name: "second", Component: Component{Reload: func(c Config) (func() error, error) {
			v := c.root["v"].(int)
			return func() error {
				if v == 3 {
					return errors.New("fail")
				}
				return nil
			}, nil
		}}},
	}
	for _, v := range []int{1, 2, 3} {
		err := r.publish(section{"v": v}, &registry, comps)
		if (err != nil) != (v == 3) || a != 1 {
			t.Fatalf("version %d: first=%d err=%v", v, a, err)
		}
	}
}

func TestRestoreContinuesAfterUndoFailure(t *testing.T) {
	var reg snapshot.Registry
	get := snapshot.Bind[int](&reg, "v", nil)
	var r remoteConfig
	commitErr := errors.New("failed to apply")
	restoreErr := errors.New("failed to restore")
	var restored []string
	var components []instance
	failed := false
	for _, name := range []string{"first", "middle", "last"} {
		components = append(components, instance{name: name, Component: Component{
			Reload: func(c Config) (func() error, error) {
				v := c.root["v"].(int)
				return func() error {
					if v == 2 && name == "last" && !failed {
						failed = true
						return commitErr
					}
					if failed && v == 1 {
						restored = append(restored, name)
						if name == "middle" {
							return restoreErr
						}
					}
					return nil
				}, nil
			},
		}})
	}
	if err := r.publish(section{"v": 1}, &reg, components); err != nil {
		t.Fatal(err)
	}
	err := r.publish(section{"v": 2}, &reg, components)
	if !errors.Is(err, commitErr) || !errors.Is(err, restoreErr) || get() != 1 {
		t.Fatal("missing failure or published failed version", err)
	}
	if !slices.Equal(restored, []string{"last", "middle", "first"}) {
		t.Fatal("restore order", restored)
	}
	if err := r.publish(section{"v": 2}, &reg, components); err != nil || get() != 2 {
		t.Fatal("retry of the same version failed", err)
	}
}
