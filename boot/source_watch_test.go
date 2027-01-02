// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"testing"
	"time"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

type failingChanges struct {
	Source
	closed bool
}

func (*failingChanges) Changes() <-chan struct{} { panic("cannot subscribe") }
func (s *failingChanges) Close() error           { s.closed = true; return nil }

func TestFailedWatchAllowsCleanup(t *testing.T) {
	s := new(failingChanges)
	r := &remoteConfig{src: s}
	err := r.watch(nil, new(snapshot.Registry))
	if err == nil {
		t.Error("subscription failure was not reported")
	}
	done := make(chan error, 1)
	go func() { done <- r.close() }()
	select {
	case err := <-done:
		if err != nil || !s.closed {
			t.Fatalf("closed=%v err=%v", s.closed, err)
		}
	case <-time.After(time.Second):
		t.Fatal("cleanup waiting for a worker that never started")
	}
}
