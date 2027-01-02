// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type streamSink struct {
	*httptest.ResponseRecorder
	short, abort bool
	deadlines    int
}

func (w *streamSink) SetWriteDeadline(time.Time) error { w.deadlines++; return nil }
func (w *streamSink) Write(p []byte) (int, error) {
	if w.abort {
		panic(http.ErrAbortHandler)
	}
	if w.short {
		return 0, nil
	}
	return w.ResponseRecorder.Write(p)
}
func testStream(t *testing.T, w *streamSink) *sseWriter {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/events", nil)
	s := newSSEWriter(&pooledResponseWriter{w: w}, req, 2*time.Second, nil, t.Context())
	if err := s.start(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStreamFrameEncoding(t *testing.T) {
	w := &streamSink{ResponseRecorder: httptest.NewRecorder()}
	s := testStream(t, w)
	defer s.complete()
	if err := s.Send(make(chan int)); err == nil {
		t.Fatal("accepted channel")
	}
	for _, event := range []any{"hello", []byte("a\rb\r\nc\n"), []byte{0xff, 'z'}, map[string]int{"n": 7}, 42} {
		if err := s.Send(event); err != nil {
			t.Fatal(err)
		}
	}
	want := "data: hello\n\ndata: a\ndata: b\ndata: c\ndata: \n\ndata: \uFFFDz\n\ndata: {\"n\":7}\n\ndata: 42\n\n"
	if got := w.Body.String(); got != want || w.deadlines != 6 || !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("wire=%q deadlines=%d", got, w.deadlines)
	}
}

type panicEvent struct{}

func (panicEvent) MarshalJSON() ([]byte, error) { panic("event") }
func TestStreamTermination(t *testing.T) {
	for _, short := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			w := &streamSink{ResponseRecorder: httptest.NewRecorder(), short: short}
			s := testStream(t, w)
			var failures, completions atomic.Int32
			want := errSSESerializationPanic
			if short {
				want = io.ErrShortWrite
			}
			onError := func(err error) {
				if !errors.Is(err, want) {
					t.Errorf("callback: %v", err)
				}
				failures.Add(1)
			}
			if short {
				s.OnError(onError)
			}
			s.OnComplete(func() { completions.Add(1) })
			var err error
			if short {
				err = s.Send("x")
			} else {
				err = s.Send(panicEvent{})
			}
			if !errors.Is(err, want) {
				t.Fatalf("send: %v", err)
			}
			<-s.Done()
			s.complete()
			s.OnError(onError)
			s.OnComplete(func() { completions.Add(1) })
			synctest.Wait()
			if failures.Load() != 1 || completions.Load() != 1 || !errors.Is(s.Send("late"), want) {
				t.Fatalf("failed=%d completed=%d", failures.Load(), completions.Load())
			}
		})
	}
}

func TestStreamHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &streamSink{ResponseRecorder: httptest.NewRecorder()}
		s := testStream(t, w)
		stop := s.startHeartbeat()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		stop()
		s.complete()
		if !strings.HasPrefix(w.Body.String(), ": ping\n\n") || !errors.Is(s.Send("late"), context.Canceled) {
			t.Fatalf("heartbeat=%q", w.Body.String())
		}
	})
}

func TestStreamHeartbeatAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &streamSink{ResponseRecorder: httptest.NewRecorder(), abort: true}
		s := testStream(t, w)
		stop := s.startHeartbeat()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		stop()
		defer s.complete()
		if !errors.Is(context.Cause(s.ctx), http.ErrAbortHandler) {
			t.Fatal("heartbeat abort did not end the stream")
		}
	})
}
