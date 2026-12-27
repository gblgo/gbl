// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

type testPublication struct {
	port   string
	ready  chan net.Addr
	mu     sync.Mutex
	stages []string
}

func (h *testPublication) record(stage string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stages = append(h.stages, stage)
}

func (h *testPublication) Prepare(context.Context) (*lifecycle.Settings, error) {
	h.record("prepare")
	return &lifecycle.Settings{Port: &h.port}, nil
}
func (h *testPublication) Ready(_ context.Context, a net.Addr) error {
	h.record("ready")
	h.ready <- a
	return nil
}
func (h *testPublication) Stopping(context.Context) error { h.record("stop"); return nil }
func (h *testPublication) Close(context.Context) error    { h.record("close"); return nil }

func TestNoPublicationOnBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	e := newEngine()
	e.routesLoaded = true
	h := &testPublication{port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), ready: make(chan net.Addr, 1)}
	defer func() {
		if recover() == nil {
			t.Error("expected port conflict")
		}
		if got := fmt.Sprint(h.stages); got != "[prepare close]" {
			t.Fatalf("unexpected callbacks %s", got)
		}
	}()
	e.runWithLifecycle(h)
}

func TestSingleDeregistrationOnConcurrentStop(t *testing.T) {
	e := newEngine()
	e.routesLoaded = true
	h := &testPublication{port: "0", ready: make(chan net.Addr, 1)}
	done := make(chan struct{})
	go func() { defer close(done); e.runWithLifecycle(h) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case addr := <-h.ready:
		if addr.(*net.TCPAddr).Port == 0 {
			t.Error("published zero port")
		}
	case <-ctx.Done():
		t.Fatal("not ready")
	}
	var group sync.WaitGroup
	// Exercise the signal handler's shutdown path without sending a real
	// OS signal to the test runner or other processes.
	group.Go(e.shutdownWithTimeout)
	for range 8 {
		group.Go(func() {
			if err := e.shutdown(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("shutdown did not complete")
	}
	if got := fmt.Sprint(h.stages); got != "[prepare ready stop close]" {
		t.Errorf("unexpected callbacks %s", got)
	}
}
