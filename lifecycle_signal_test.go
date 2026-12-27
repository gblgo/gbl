//go:build unix

// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

// Only the subprocess gets a real signal. Hold Stopping open until the
// public Shutdown call has contended for the same drain lock.
type signalPublication struct {
	testPublication
	entered, release chan struct{}
}

func (p *signalPublication) Stopping(ctx context.Context) error {
	p.record("stop")
	close(p.entered)
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestSignalAndManualShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if os.Getenv("GBL_TEST_SIGNAL_CHILD") != "1" {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalAndManualShutdown$")
		cmd.Env = append(os.Environ(), "GBL_TEST_SIGNAL_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("signal child: %v\n%s", err, out)
		}
		return
	}
	p := &signalPublication{testPublication: testPublication{port: "0", ready: make(chan net.Addr, 1)}, entered: make(chan struct{}), release: make(chan struct{})}
	lifecycle.Register(p)
	expectStartupFailure(t, "already registered", func() { lifecycle.Register(p) })
	defaultEngine.routesLoaded = true
	done := make(chan struct{})
	go func() { defer close(done); Run() }()
	select {
	case <-p.ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	expectStartupFailure(t, "after Run", func() { lifecycle.Register(p) })
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	short, stop := context.WithTimeout(ctx, 25*time.Millisecond)
	defer stop()
	if err := Shutdown(short); err != context.DeadlineExceeded {
		t.Fatalf("expected busy shutdown, got %v", err)
	}
	close(p.release)
	if err := Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := fmt.Sprint(p.stages); got != "[prepare ready stop close]" {
		t.Fatal(got)
	}
}
