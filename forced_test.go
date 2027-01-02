// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

type delayedReady struct {
	lifecycle.Lifecycle
	entered, release, closed chan struct{}
}

func (s delayedReady) Ready(ctx context.Context, addr net.Addr) error {
	close(s.entered)
	<-s.release
	return ctx.Err()
}

func (s delayedReady) Stopping(context.Context) error { return nil }
func (s delayedReady) Close(context.Context) error    { close(s.closed); return nil }

func TestDelayedReadyDoesNotBlockForcedShutdown(t *testing.T) {
	s := delayedReady{entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	e := newEngine()
	defer e.cancelStreams()
	e.life = newLifecycleRun(s)
	e.life.grace.Store(int64(20 * time.Millisecond))
	e.runState.Store(runStateRunning)
	e.server = &http.Server{Handler: e}
	e.startupListener = ln
	served := make(chan error, 1)
	go func() { served <- e.serveWithLifecycle(e.server, ln) }()
	select {
	case <-s.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("not ready")
	}
	go e.shutdownWithTimeout()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown stuck")
	}
	select {
	case <-s.closed:
		t.Fatal("closed during Ready")
	default:
	}
	close(s.release)
	select {
	case <-s.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup never ran")
	}
}
