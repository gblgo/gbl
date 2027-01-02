// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

type pendingStop struct {
	lifecycle.Lifecycle
	entered, release chan struct{}
}

func (s pendingStop) Stopping(context.Context) error { close(s.entered); <-s.release; return nil }

func TestStopWaitAllowsRetry(t *testing.T) {
	s := pendingStop{entered: make(chan struct{}), release: make(chan struct{})}
	l := newLifecycleRun(s)
	defer l.cancel()
	l.readyDone = make(chan struct{})
	close(l.readyDone)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- l.stopRegistration(ctx, false) }()
	select {
	case <-s.entered:
	case <-time.After(time.Second):
		t.Fatal("no stop callback")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled || l.stopping {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline ignored")
	}
	close(s.release)
	if err := l.stopRegistration(context.Background(), false); err != nil || !l.stopping {
		t.Fatal(err)
	}
}

type pendingClose struct {
	lifecycle.Lifecycle
	entered, release chan struct{}
}

func (s pendingClose) Close(context.Context) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestCloseWaitAllowsRetry(t *testing.T) {
	s := pendingClose{entered: make(chan struct{}), release: make(chan struct{})}
	e := newEngine()
	defer e.cancelStreams()
	e.life = newLifecycleRun(s)
	defer e.life.cancel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.closeComponents(ctx, false) }()
	select {
	case <-s.entered:
	case <-time.After(time.Second):
		t.Fatal("no close callback")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled || e.shutdownDone.Load() {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline ignored")
	}
	close(s.release)
	if err := e.closeComponents(context.Background(), false); err != nil || !e.shutdownDone.Load() {
		t.Fatal(err)
	}
}
