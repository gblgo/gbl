// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

type sseEdgeFailWriter struct {
	header http.Header
	body   strings.Builder
	calls  int
	failAt int
	err    error
}

func (w *sseEdgeFailWriter) Header() http.Header { return w.header }

func (w *sseEdgeFailWriter) WriteHeader(int) {}

func (w *sseEdgeFailWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.failAt {
		return 0, w.err
	}
	return w.body.Write(p)
}

type sseEdgeCancelOnFlush struct {
	*pooledResponseWriter
	cancel context.CancelCauseFunc
}

func (w *sseEdgeCancelOnFlush) FlushError() error {
	w.cancel(context.Canceled)
	return w.pooledResponseWriter.FlushError()
}

type sseEdgeBlockingWriter struct {
	header  http.Header
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *sseEdgeBlockingWriter) Header() http.Header { return w.header }
func (w *sseEdgeBlockingWriter) WriteHeader(int)     {}
func (w *sseEdgeBlockingWriter) Flush()              {}
func (w *sseEdgeBlockingWriter) SetWriteDeadline(time.Time) error {
	return nil
}
func (w *sseEdgeBlockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return len(p), nil
}

func TestSSEEdgeDoneClosesBeforeBlockedHeartbeatStops(t *testing.T) {
	sink := &sseEdgeBlockingWriter{
		header:  make(http.Header),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-sink.release:
		default:
			close(sink.release)
		}
	})
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	e.cfg.WriteTimeout = 20 * time.Millisecond
	streamDone := make(chan (<-chan struct{}), 1)
	e.register(methodGet, "/events", func(stream SSEWriter) {
		streamDone <- stream.Done()
		<-sink.entered
	})
	e.generateRoute()

	serveDone := make(chan struct{})
	go func() {
		e.ServeHTTP(sink, httptest.NewRequest(http.MethodGet, "/events", nil))
		close(serveDone)
	}()
	done := testWait(t, streamDone, "stream Done channel")
	testWait(t, sink.entered, "blocked heartbeat write")
	testWait(t, done, "Done closure before heartbeat release")
	close(sink.release)
	testWait(t, serveDone, "SSE pipeline shutdown")
}

func TestSSEEdgeWriteSSEDataEveryErrorPoint(t *testing.T) {
	tests := []struct {
		name      string
		data      []byte
		wantCalls int
	}{
		{name: "single line", data: []byte("payload"), wantCalls: 1},
		{name: "multiline CRLF CR LF", data: []byte("first\r\nsecond\rthird\n"), wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			success := &sseEdgeFailWriter{header: make(http.Header)}
			if err := writeSSEData(success, tt.data); err != nil {
				t.Fatalf("writeSSEData() = %v", err)
			}
			if success.calls != tt.wantCalls {
				t.Fatalf("successful write calls = %d, want %d", success.calls, tt.wantCalls)
			}

			for failAt := 1; failAt <= tt.wantCalls; failAt++ {
				t.Run(fmt.Sprintf("write call %d", failAt), func(t *testing.T) {
					failure := errors.New("fragment write failed")
					sink := &sseEdgeFailWriter{
						header: make(http.Header),
						failAt: failAt,
						err:    failure,
					}
					if err := writeSSEData(sink, tt.data); !errors.Is(err, failure) {
						t.Fatalf("writeSSEData() error = %v, want %v", err, failure)
					}
					if sink.calls != failAt {
						t.Fatalf("write calls = %d, want stop at %d", sink.calls, failAt)
					}
				})
			}
		})
	}
}

func TestSSEFastFrameMatchesCheckedFrame(t *testing.T) {
	for _, data := range [][]byte{nil, {}, []byte("plain"), []byte("世界"), []byte("a b c")} {
		var checked, fast bytes.Buffer
		frameSSEData(&checked, data)
		frameSSEDataUnchecked(&fast, data)
		if !bytes.Equal(checked.Bytes(), fast.Bytes()) {
			t.Fatalf("fast frame for %q = %q, want %q", data, fast.Bytes(), checked.Bytes())
		}
	}
}

func TestSSESendWriterPanicBecomesStreamFailure(t *testing.T) {
	for _, operation := range []string{"deadline", "write", "flush"} {
		t.Run(operation, func(t *testing.T) {
			writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
			sseTestStart(t, writer, sink)
			base := writer.w.(*pooledResponseWriter)
			writer.w = &sseEdgePanicWriter{
				pooledResponseWriter: base,
				operation:            operation,
				value:                operation + " panic",
			}
			err := writer.Send("payload")
			if err == nil || !strings.Contains(err.Error(), "SSE writer panic") ||
				!strings.Contains(err.Error(), operation+" panic") {
				t.Fatalf("Send error = %v, want recovered writer panic", err)
			}
		})
	}
	t.Run("non-string panic", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		sseTestStart(t, writer, sink)
		base := writer.w.(*pooledResponseWriter)
		writer.w = &sseEdgePanicWriter{pooledResponseWriter: base, operation: "write", value: 42}
		if err := writer.Send("payload"); err == nil || !strings.Contains(err.Error(), "SSE writer panic: int") {
			t.Fatalf("Send error = %v, want typed writer panic", err)
		}
	})
}

func TestSSEEdgeBeginSendClosingWithAndWithoutCause(t *testing.T) {
	t.Run("normal close", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		writer.beginClosing()
		if err := writer.Send("never written"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Send() = %v, want context.Canceled", err)
		}
		_, body, _, flushes, deadlines, _ := sink.snapshot()
		if body != empty || flushes != 0 || deadlines != 0 {
			t.Fatalf("rejected send touched sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
		}
	})

	t.Run("custom cause", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		cause := errors.New("stream stopped by shutdown")
		writer.beginClosing()
		writer.cancel(cause)
		if err := writer.Send("never written"); !errors.Is(err, cause) {
			t.Fatalf("Send() = %v, want custom cause %v", err, cause)
		}
		_, body, _, flushes, deadlines, _ := sink.snapshot()
		if body != empty || flushes != 0 || deadlines != 0 {
			t.Fatalf("rejected send touched sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
		}
	})
}

func TestSSEContextStartCancellationIsNormal(t *testing.T) {
	writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
	writer.cancel(context.Canceled)
	c := &Context{sse: writer}

	stop, err := c.startSSE()
	if err != nil || stop != nil {
		t.Fatalf("startSSE after cancellation = (%p, %v), want (nil, nil)", stop, err)
	}
	writer.complete()

	writer.callbackMu.Lock()
	terminalErr, completed := writer.terminalErr, writer.completed
	writer.callbackMu.Unlock()
	if terminalErr != nil || !completed {
		t.Fatalf("canceled startup state: terminalErr=%v completed=%t", terminalErr, completed)
	}
	_, _, status, flushes, deadlines, _ := sink.snapshot()
	if status != 0 || flushes != 0 || deadlines != 0 {
		t.Fatalf("canceled startup touched sink: status=%d flushes=%d deadlines=%d", status, flushes, deadlines)
	}
}

func TestSSECanceledRequestBeforeStartSkipsHandler(t *testing.T) {
	called := false
	e := requestTestEngine(t, http.MethodGet, "/events", func(SSEWriter) { called = true }, []string{"stream"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx)
	recorder := httptest.NewRecorder()

	e.ServeHTTP(recorder, request)

	if called {
		t.Fatal("SSE handler ran after request cancellation before startup")
	}
	if recorder.Body.Len() != 0 || recorder.Code == http.StatusInternalServerError {
		t.Fatalf("canceled SSE response = %d %q, want empty non-500", recorder.Code, recorder.Body.String())
	}
}

func TestSSEEngineShutdownBeforeStartSkipsHandler(t *testing.T) {
	called := false
	e := requestTestEngine(t, http.MethodGet, "/events", func(SSEWriter) { called = true }, []string{"stream"})
	e.cancelStreams()
	request := httptest.NewRequest(http.MethodGet, "/events", nil)
	recorder := httptest.NewRecorder()

	e.ServeHTTP(recorder, request)

	if called {
		t.Fatal("SSE handler ran after engine shutdown before startup")
	}
	if recorder.Body.Len() != 0 || recorder.Code == http.StatusInternalServerError {
		t.Fatalf("shutdown SSE response = %d %q, want empty non-500", recorder.Code, recorder.Body.String())
	}
}

func TestSSEStartCancellationDuringFlushIsNormal(t *testing.T) {
	writer, _ := sseTestNewWriter(t, time.Second, nil, context.Background())
	writer.w = &sseEdgeCancelOnFlush{
		pooledResponseWriter: writer.w.(*pooledResponseWriter),
		cancel:               writer.cancel,
	}

	if err := writer.start(); !errors.Is(err, context.Canceled) {
		t.Fatalf("start() cancellation during flush = %v, want context.Canceled", err)
	}
	writer.callbackMu.Lock()
	started := writer.started
	writer.callbackMu.Unlock()
	if started {
		t.Fatal("SSE stream marked started after cancellation during flush")
	}
}

func TestSSEStartFlushFailurePrefersExistingCancellation(t *testing.T) {
	writer, _ := sseTestNewWriter(t, time.Second, nil, context.Background())
	base := writer.w.(*pooledResponseWriter)
	writer.w = &sseEdgeCancelOnFlushFailure{
		pooledResponseWriter: base,
		cancel:               writer.cancel,
		err:                  errors.New("racing startup flush failure"),
	}
	if err := writer.start(); !errors.Is(err, context.Canceled) {
		t.Fatalf("start() cancellation during failed flush = %v, want context.Canceled", err)
	}
	writer.callbackMu.Lock()
	started, completed := writer.started, writer.completed
	writer.callbackMu.Unlock()
	if started || completed {
		t.Fatalf("canceled startup state: started=%t completed=%t, want false false", started, completed)
	}
}

type sseEdgeCancelOnWrite struct {
	*pooledResponseWriter
	cancel context.CancelCauseFunc
	err    error
}

func (w *sseEdgeCancelOnWrite) Write([]byte) (int, error) {
	w.cancel(context.Canceled)
	return 0, w.err
}

type sseEdgeCancelOnFlushFailure struct {
	*pooledResponseWriter
	cancel context.CancelCauseFunc
	err    error
}

func (w *sseEdgeCancelOnFlushFailure) FlushError() error {
	w.cancel(context.Canceled)
	return w.err
}

func TestSSEWriteAndFlushFailurePreferExistingCancellation(t *testing.T) {
	for _, mode := range []string{"write", "flush"} {
		t.Run(mode, func(t *testing.T) {
			writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
			sseTestStart(t, writer, sink)
			ioFailure := errors.New("racing SSE " + mode + " failure")
			base := writer.w.(*pooledResponseWriter)
			if mode == "write" {
				writer.w = &sseEdgeCancelOnWrite{pooledResponseWriter: base, cancel: writer.cancel, err: ioFailure}
			} else {
				writer.w = &sseEdgeCancelOnFlushFailure{pooledResponseWriter: base, cancel: writer.cancel, err: ioFailure}
			}
			err := writer.writeData([]byte("payload"))
			if !errors.Is(err, context.Canceled) || errors.Is(err, ioFailure) {
				t.Fatalf("writeData() = %v, want existing cancellation cause", err)
			}
			sseEdgeRequireOutcome(t, writer, err, context.Canceled, false)
		})
	}
}

func TestSSEEdgeStartFlushFailure(t *testing.T) {
	writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
	failure := errors.New("startup flush failed")
	sink.setFlushErr(failure)
	if err := writer.start(); !errors.Is(err, failure) {
		t.Fatalf("start() = %v, want %v", err, failure)
	}

	writer.callbackMu.Lock()
	started, completed := writer.started, writer.completed
	writer.callbackMu.Unlock()
	if started || completed {
		t.Fatalf("failed startup state: started=%t completed=%t, want false false", started, completed)
	}
	if cause := context.Cause(writer.ctx); cause != nil {
		t.Fatalf("failed startup canceled stream with %v", cause)
	}
	header, body, status, flushes, deadlines, _ := sink.snapshot()
	if header.Get(contentType) != sseContentType || header.Get("Cache-Control") != sseCacheControl {
		t.Errorf("startup headers = %v, want SSE headers", header)
	}
	if body != empty || status != http.StatusOK || flushes != 1 || deadlines != 1 {
		t.Errorf("startup sink: body=%q status=%d flushes=%d deadlines=%d", body, status, flushes, deadlines)
	}
}

func TestSSEEdgeBeforeWriteDefaultDeadlineAndCancellation(t *testing.T) {
	t.Run("default finite deadline", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, 0, nil, nil)
		before := time.Now().Add(sseDefaultWriteTimeout)
		if err := writer.beforeWrite(); err != nil {
			t.Fatalf("beforeWrite() = %v", err)
		}
		after := time.Now().Add(sseDefaultWriteTimeout)
		_, _, _, _, deadlines, deadline := sink.snapshot()
		if deadlines != 1 || deadline.Before(before) || deadline.After(after) {
			t.Fatalf("default deadline: calls=%d deadline=%v, want one within [%v, %v]", deadlines, deadline, before, after)
		}
	})

	t.Run("cancellation skips deadline", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		cause := errors.New("request canceled")
		writer.cancel(cause)
		if err := writer.beforeWrite(); !errors.Is(err, cause) {
			t.Fatalf("beforeWrite() = %v, want %v", err, cause)
		}
		_, _, _, _, deadlines, _ := sink.snapshot()
		if deadlines != 0 {
			t.Fatalf("deadline calls = %d, want 0 after cancellation", deadlines)
		}
	})
}

func sseEdgeRequireOutcome(t *testing.T, writer *sseWriter, gotErr, wantErr error, wantFailed bool) {
	t.Helper()
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("frame error = %v, want %v", gotErr, wantErr)
	}
	if cause := context.Cause(writer.ctx); !errors.Is(cause, wantErr) {
		t.Errorf("stream cause = %v, want %v", cause, wantErr)
	}
	writer.callbackMu.Lock()
	completed, terminalErr := writer.completed, writer.terminalErr
	writer.callbackMu.Unlock()
	writer.sendMu.Lock()
	closing := writer.closing
	writer.sendMu.Unlock()
	if completed != wantFailed || closing != wantFailed {
		t.Errorf("terminal state: completed=%t closing=%t, want %t", completed, closing, wantFailed)
	}
	if wantFailed && !errors.Is(terminalErr, wantErr) {
		t.Errorf("retained error = %v, want %v", terminalErr, wantErr)
	}
	if !wantFailed && terminalErr != nil {
		t.Errorf("cancellation retained terminal error %v", terminalErr)
	}
}

func TestSSEEdgeWriteDataDeadlineWriteFlushAndCancellation(t *testing.T) {
	deadlineFailure := errors.New("data deadline failed")
	writeFailure := errors.New("data write failed")
	flushFailure := errors.New("data flush failed")
	cancelCause := errors.New("queued data canceled")
	tests := []struct {
		name       string
		setup      func(*sseTestSink)
		cancel     error
		wantErr    error
		wantFailed bool
		wantBody   string
		wantFlush  int
	}{
		{name: "deadline error", setup: func(s *sseTestSink) { s.setDeadlineErr(deadlineFailure) }, wantErr: deadlineFailure, wantFailed: true},
		{name: "write error", setup: func(s *sseTestSink) { s.setWriteErr(writeFailure) }, wantErr: writeFailure, wantFailed: true},
		{name: "short write", setup: func(s *sseTestSink) { s.writeN = 1 }, wantErr: io.ErrShortWrite, wantFailed: true, wantBody: "d"},
		{name: "flush error", setup: func(s *sseTestSink) { s.setFlushErr(flushFailure) }, wantErr: flushFailure, wantFailed: true, wantBody: "data: payload\n\n", wantFlush: 1},
		{name: "matching cancellation cause", cancel: cancelCause, wantErr: cancelCause},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
			if tt.setup != nil {
				tt.setup(sink)
			}
			if tt.cancel != nil {
				writer.cancel(tt.cancel)
			}
			err := writer.writeData([]byte("payload"))
			sseEdgeRequireOutcome(t, writer, err, tt.wantErr, tt.wantFailed)
			_, body, _, flushes, _, _ := sink.snapshot()
			if body != tt.wantBody || flushes != tt.wantFlush {
				t.Errorf("sink body=%q flushes=%d, want body=%q flushes=%d", body, flushes, tt.wantBody, tt.wantFlush)
			}
		})
	}
}

func TestSSEEdgeSendShortWriteFailsStream(t *testing.T) {
	logger := newSSETestLogger()
	writer, sink := sseTestNewWriter(t, time.Second, logger, nil)
	sseTestStart(t, writer, sink)
	sink.mu.Lock()
	sink.writeN = 1
	sink.mu.Unlock()
	errorResult := make(chan error, 1)
	writer.OnError(func(err error) { errorResult <- err })

	err := writer.Send("payload")
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Send() = %v, want io.ErrShortWrite", err)
	}
	sseEdgeRequireOutcome(t, writer, err, io.ErrShortWrite, true)
	if got := testWait(t, errorResult, "short write error callback"); !errors.Is(got, io.ErrShortWrite) {
		t.Fatalf("OnError = %v, want io.ErrShortWrite", got)
	}
	entry := testWaitForLog(t, logger, "SSE stream failed")
	if len(entry.keys) < 2 || entry.keys[0] != "error" || !errors.Is(entry.keys[1].(error), io.ErrShortWrite) {
		t.Fatalf("stream failure log fields = %v", entry.keys)
	}
	_, body, _, _, _, _ := sink.snapshot()
	if body != "d" {
		t.Fatalf("sink body = %q, want one delivered byte", body)
	}
}

func TestSSEEdgeHeartbeatDeadlineWriteFlushAndCancellation(t *testing.T) {
	deadlineFailure := errors.New("heartbeat deadline failed")
	writeFailure := errors.New("heartbeat write failed")
	flushFailure := errors.New("heartbeat flush failed")
	cancelCause := errors.New("heartbeat canceled")
	tests := []struct {
		name       string
		setup      func(*sseTestSink)
		cancel     error
		wantErr    error
		wantFailed bool
		wantBody   string
		wantFlush  int
	}{
		{name: "deadline error", setup: func(s *sseTestSink) { s.setDeadlineErr(deadlineFailure) }, wantErr: deadlineFailure, wantFailed: true},
		{name: "write error", setup: func(s *sseTestSink) { s.setWriteErr(writeFailure) }, wantErr: writeFailure, wantFailed: true},
		{name: "short write", setup: func(s *sseTestSink) { s.writeN = 1 }, wantErr: io.ErrShortWrite, wantFailed: true, wantBody: string(sseHeartbeat[:1])},
		{name: "flush error", setup: func(s *sseTestSink) { s.setFlushErr(flushFailure) }, wantErr: flushFailure, wantFailed: true, wantBody: string(sseHeartbeat), wantFlush: 1},
		{name: "matching cancellation cause", cancel: cancelCause, wantErr: cancelCause},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
			if tt.setup != nil {
				tt.setup(sink)
			}
			if tt.cancel != nil {
				writer.cancel(tt.cancel)
			}
			err := writer.writeHeartbeat()
			sseEdgeRequireOutcome(t, writer, err, tt.wantErr, tt.wantFailed)
			_, body, _, flushes, _, _ := sink.snapshot()
			if body != tt.wantBody || flushes != tt.wantFlush {
				t.Errorf("sink body=%q flushes=%d, want body=%q flushes=%d", body, flushes, tt.wantBody, tt.wantFlush)
			}
		})
	}
}

func TestSSEEdgeHeartbeatLoopExitsOnFailureAndCancellation(t *testing.T) {
	for _, failureKind := range []string{"write", "flush"} {
		t.Run(failureKind+" failure", func(t *testing.T) {
			failure := errors.New("heartbeat loop " + failureKind + " failed")
			writer, sink := sseTestNewWriter(t, 5*time.Millisecond, nil, nil)
			if failureKind == "write" {
				sink.setWriteErr(failure)
			} else {
				sink.setFlushErr(failure)
			}
			stop := writer.startHeartbeat()
			stopped := false
			defer func() {
				if !stopped {
					stop()
				}
			}()
			testWait(t, writer.Done(), "heartbeat loop cancellation")
			stop()
			stopped = true
			if cause := context.Cause(writer.ctx); !errors.Is(cause, failure) {
				t.Fatalf("heartbeat cause = %v, want %v", cause, failure)
			}
		})
	}

	t.Run("cancellation", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Hour, nil, nil)
		cause := errors.New("stop heartbeat loop")
		writer.cancel(cause)
		stop := writer.startHeartbeat()
		stop()
		sseEdgeRequireOutcome(t, writer, cause, cause, false)
		_, body, _, flushes, deadlines, _ := sink.snapshot()
		if body != empty || flushes != 0 || deadlines != 0 {
			t.Fatalf("canceled heartbeat touched sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
		}
	})
}

type sseEdgePanicWriter struct {
	*pooledResponseWriter
	operation string
	value     any
}

func (w *sseEdgePanicWriter) SetWriteDeadline(deadline time.Time) error {
	if w.operation == "deadline" {
		panic(w.value)
	}
	return http.NewResponseController(w.pooledResponseWriter).SetWriteDeadline(deadline)
}

func (w *sseEdgePanicWriter) Write(p []byte) (int, error) {
	if w.operation == "write" {
		panic(w.value)
	}
	return w.pooledResponseWriter.Write(p)
}

func (w *sseEdgePanicWriter) FlushError() error {
	if w.operation == "flush" {
		panic(w.value)
	}
	return w.pooledResponseWriter.FlushError()
}

func TestSSEEdgeHeartbeatPanicBecomesStreamFailure(t *testing.T) {
	for _, operation := range []string{"deadline", "write", "flush"} {
		t.Run(operation, func(t *testing.T) {
			logger := newSSETestLogger()
			writer, sink := sseTestNewWriter(t, time.Nanosecond, logger, nil)
			sseTestStart(t, writer, sink)
			base := writer.w.(*pooledResponseWriter)
			writer.w = &sseEdgePanicWriter{
				pooledResponseWriter: base,
				operation:            operation,
				value:                operation + " panic",
			}
			errorResult := make(chan error, 1)
			writer.OnError(func(err error) { errorResult <- err })

			stop := writer.startHeartbeat()
			testWait(t, writer.Done(), "heartbeat panic cancellation")
			stop()
			got := testWait(t, errorResult, "heartbeat panic error callback")
			if got == nil || !strings.Contains(got.Error(), "SSE writer panic") ||
				!strings.Contains(got.Error(), operation+" panic") {
				t.Fatalf("heartbeat panic error = %v, want recovered stream failure", got)
			}
			sseEdgeRequireOutcome(t, writer, got, got, true)
			entry := testWaitForLog(t, logger, "SSE stream failed")
			if len(entry.keys) < 2 || entry.keys[0] != "error" || entry.keys[1] != got {
				t.Fatalf("heartbeat panic log fields = %v, want stream error", entry.keys)
			}
		})
	}
}

func TestSSEEdgeHeartbeatGoroutineContainsPanic(t *testing.T) {
	logger := newSSETestLogger()
	writer, sink := sseTestNewWriter(t, time.Nanosecond, logger, nil)
	sseTestStart(t, writer, sink)
	base := writer.w.(*pooledResponseWriter)
	writer.w = &sseEdgePanicWriter{
		pooledResponseWriter: base,
		operation:            "write",
		value:                "heartbeat writer panic",
	}
	errorResult := make(chan error, 1)
	writer.OnError(func(err error) { errorResult <- err })

	stop := writer.startHeartbeat()
	testWait(t, writer.Done(), "heartbeat panic cancellation")
	stop()
	got := testWait(t, errorResult, "heartbeat panic callback")
	if got == nil || !strings.Contains(got.Error(), "heartbeat writer panic") {
		t.Fatalf("heartbeat goroutine error = %v, want recovered writer panic", got)
	}
	if cause := context.Cause(writer.ctx); cause != got {
		t.Fatalf("heartbeat goroutine cause = %v, want callback error %v", cause, got)
	}
}

type sseEdgePanicError struct{}

func (*sseEdgePanicError) Error() string { panic("error boom") }

type sseEdgePanicMarshaler struct{}

func (sseEdgePanicMarshaler) MarshalJSON() ([]byte, error) { panic("marshal boom") }

func TestSSEEdgeSendSerializationPanicTerminatesStream(t *testing.T) {
	for _, value := range []any{&sseEdgePanicError{}, &sseEdgePanicMarshaler{}} {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		sseTestStart(t, writer, sink)
		errorResult := make(chan error, 1)
		completeResult := make(chan struct{}, 1)
		writer.OnError(func(err error) {
			select {
			case errorResult <- err:
			default:
				t.Error("duplicate SSE OnError callback")
			}
		})
		writer.OnComplete(func() {
			select {
			case completeResult <- struct{}{}:
			default:
				t.Error("duplicate SSE OnComplete callback")
			}
		})

		err := writer.Send(value)
		if !errors.Is(err, errSSESerializationPanic) {
			t.Fatalf("Send(%T) error = %v, want serialization panic sentinel", value, err)
		}
		testWait(t, writer.Done(), "serialization panic cancellation")
		if cause := context.Cause(writer.ctx); cause != err {
			t.Fatalf("serialization panic cause = %v, want %v", cause, err)
		}
		_, body, _, flushes, deadlines, _ := sink.snapshot()
		if body != "" || flushes != 1 || deadlines != 1 {
			t.Fatalf("serialization panic touched sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
		}
		if nextErr := writer.Send("after panic"); nextErr != err {
			t.Fatalf("Send after serialization panic = %v, want %v", nextErr, err)
		}
		writer.complete()
		if got := testWait(t, errorResult, "serialization panic OnError"); got != err {
			t.Fatalf("OnError = %v, want %v", got, err)
		}
		testWait(t, completeResult, "serialization panic OnComplete")
		select {
		case <-errorResult:
			t.Fatal("serialization panic invoked OnError twice")
		default:
		}
		select {
		case <-completeResult:
			t.Fatal("serialization panic invoked OnComplete twice")
		default:
		}
	}
}

type sseEdgeNilPanicMarshaler struct{}

func (sseEdgeNilPanicMarshaler) MarshalJSON() ([]byte, error) { panic(nil) }

func TestSSEEdgeNilPanicUnderPanicNilMode(t *testing.T) {
	const childEnv = "GBL_TEST_SSE_NIL_PANIC_CHILD"
	if os.Getenv(childEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSEEdgeNilPanicUnderPanicNilMode$", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1", "GODEBUG=panicnil=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("SSE panic(nil) child failed: %v; output: %s", err, output)
		} else if text := string(output); !strings.Contains(text, "--- PASS: TestSSEEdgeNilPanicUnderPanicNilMode") ||
			!strings.Contains(text, "GBL_SUBPROCESS_OK:TestSSEEdgeNilPanicUnderPanicNilMode") {
			t.Fatalf("SSE panic(nil) child did not complete: %s", text)
		}
		return
	}

	t.Run("serialization", func(t *testing.T) {
		writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
		sseTestStart(t, writer, sink)
		if err := writer.Send(sseEdgeNilPanicMarshaler{}); !errors.Is(err, errSSESerializationPanic) {
			t.Fatalf("nil-panicking serializer error = %v, want serialization panic sentinel", err)
		}
		testWait(t, writer.Done(), "nil serialization panic cancellation")
		if cause := context.Cause(writer.ctx); !errors.Is(cause, errSSESerializationPanic) {
			t.Fatalf("nil serialization panic cause = %v", cause)
		}
		if err := writer.Send("after panic"); !errors.Is(err, errSSESerializationPanic) {
			t.Fatalf("Send after nil serialization panic = %v, want stream failure", err)
		}
	})

	t.Run("heartbeat", func(t *testing.T) {
		logger := newSSETestLogger()
		writer, sink := sseTestNewWriter(t, time.Nanosecond, logger, nil)
		sseTestStart(t, writer, sink)
		base := writer.w.(*pooledResponseWriter)
		writer.w = &sseEdgePanicWriter{
			pooledResponseWriter: base,
			operation:            "write",
			value:                nil,
		}
		errorResult := make(chan error, 1)
		writer.OnError(func(err error) { errorResult <- err })
		stop := writer.startHeartbeat()
		testWait(t, writer.Done(), "nil heartbeat panic cancellation")
		stop()
		got := testWait(t, errorResult, "nil heartbeat panic callback")
		if got == nil || !strings.Contains(got.Error(), "SSE writer panic") {
			t.Fatalf("heartbeat nil panic error = %v, want recovered stream failure", got)
		}
	})

	t.Run("callback", func(t *testing.T) {
		logger := newSSETestLogger()
		writer, sink := sseTestNewWriter(t, time.Second, logger, nil)
		sseTestStart(t, writer, sink)
		writer.OnComplete(func() { panic(nil) })
		writer.complete()
		testWaitForLog(t, logger, "SSE complete callback panic")
	})
	fmt.Println("GBL_SUBPROCESS_OK:TestSSEEdgeNilPanicUnderPanicNilMode")
}

func TestSSEEdgeSendSerializationFailureThenRecovery(t *testing.T) {
	writer, sink := sseTestNewWriter(t, time.Second, nil, nil)
	sseTestStart(t, writer, sink)

	err := writer.Send(map[string]any{"unsupported": make(chan int)})
	var unsupported *json.UnsupportedTypeError
	if !errors.As(err, &unsupported) {
		t.Fatalf("Send() error = %v, want json.UnsupportedTypeError", err)
	}
	if cause := context.Cause(writer.ctx); cause != nil {
		t.Fatalf("serialization failure canceled stream with %v", cause)
	}
	_, body, _, flushes, deadlines, _ := sink.snapshot()
	if body != empty || flushes != 1 || deadlines != 1 {
		t.Fatalf("serialization failure touched sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
	}

	if err := writer.Send("after serialization error"); err != nil {
		t.Fatalf("Send() after serialization error = %v", err)
	}
	_, body, _, flushes, deadlines, _ = sink.snapshot()
	if body != "data: after serialization error\n\n" || flushes != 2 || deadlines != 2 {
		t.Fatalf("recovered sink: body=%q flushes=%d deadlines=%d", body, flushes, deadlines)
	}
}
