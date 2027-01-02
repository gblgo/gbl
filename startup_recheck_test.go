// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

type bufferedSink struct {
	Logger
	fields []any
}

func (s *bufferedSink) Info(_ string, fields ...any) { s.fields = fields }

func TestBufferedComponentTag(t *testing.T) {
	type sdkComponent string
	var b startupLogger
	var sink bufferedSink
	b.Info("initializing", "component", sdkComponent("nacos"), "sdkLevel", "debug")
	b.publish(&sink, nil)
	if len(sink.fields) != 6 || sink.fields[3] != sdkComponent("nacos") {
		t.Fatalf("buffer changed the SDK component type: %#v", sink.fields)
	}
}

type slowFinalizer struct {
	lifecycle.Lifecycle
	release chan struct{}
}

func (s slowFinalizer) Close(context.Context) error { <-s.release; return nil }

func TestForcedShutdownFinishesLogging(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	closed := make(chan struct{})
	b := &startupLogger{fallback: e.logger}
	b.publish(e.logger, func(context.Context) error { close(closed); return nil })
	e.logger = b
	s := slowFinalizer{release: make(chan struct{})}
	e.life = newLifecycleRun(s)
	e.life.grace.Store(int64(10 * time.Millisecond))
	e.server = &http.Server{}
	e.runState.Store(runStateRunning)
	e.shutdownWithTimeout()
	e.runState.Store(runStateStopped)
	e.finishLogging()
	select {
	case <-closed:
		t.Error("logger closed before cleanup")
	default:
	}
	close(s.release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Error("background drain left the logger open")
	}
}
