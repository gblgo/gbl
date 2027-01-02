// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package config

import (
	"errors"
	"testing"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

var readLabels = Bind("business.labels", func(v []string) error {
	if len(v) == 0 {
		return errors.New("empty labels")
	}
	return nil
})

func TestBindingLifecycle(t *testing.T) {
	r := &snapshot.Default
	defer r.Clear()
	publish := func(labels ...string) error {
		return r.Publish(func(path string, dst any) error {
			if path != "business.labels" {
				return errors.New("unexpected path")
			}
			*dst.(*[]string) = labels
			return nil
		})
	}
	if err := publish("a", "b"); err != nil {
		t.Fatal(err)
	}
	readLabels()[0] = "mutated"
	if err := publish(); err == nil || readLabels()[0] != "a" {
		t.Fatal("rejected configuration changed live data")
	}
	if err := publish("new"); err != nil || readLabels()[0] != "new" {
		t.Fatal("update not published")
	}
	r.Clear()
	defer func() {
		if recover() == nil {
			t.Error("read after shutdown succeeded")
		}
	}()
	readLabels()
}
