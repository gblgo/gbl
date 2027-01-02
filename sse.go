// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	// sseContentType is the media type required by the SSE protocol.
	sseContentType = "text/event-stream"
	// sseCacheControl prevents intermediaries from caching an event stream.
	sseCacheControl = "no-cache"
	// sseMaxHeartbeatInterval caps idle heartbeats when WriteTimeout is disabled
	// or much longer than the interval.
	sseMaxHeartbeatInterval = 15 * time.Second
	// sseMinHeartbeatInterval is the lower bound for heartbeat spacing. A
	// nanosecond- or millisecond-scale WriteTimeout makes writeTimeout/2 approach
	// zero or return 1ns, causing the heartbeat goroutine to spin. The 100ms floor
	// leaves normal second-scale WriteTimeout values unchanged.
	sseMinHeartbeatInterval = 100 * time.Millisecond
	// sseDefaultWriteTimeout bounds writes when the server has no write timeout.
	sseDefaultWriteTimeout = 30 * time.Second
)

var (
	// sseDataPrefix starts one data line in an SSE event.
	sseDataPrefix = []byte("data: ")
	// sseNewline terminates a data line or the event itself.
	sseNewline = []byte{'\n'}
	// sseHeartbeat is an SSE comment, so browsers keep the connection without
	// delivering a business message.
	sseHeartbeat = []byte(": ping\n\n")
	// errSSESerializationPanic marks user serialization panics that terminate the stream.
	errSSESerializationPanic = errors.New("SSE value serialization panicked")
)

// SSEWriter sends server-sent events on the current HTTP response. Declaring it
// on a GET handler opts the route into the SSE pipeline; declaring it on any
// other method fails route generation. Its concrete implementation is private:
// heartbeat, write deadlines, flushing and disconnect cancellation are managed
// by the framework. An SSE handler must not also declare a response writer.
type SSEWriter interface {
	// Send encodes v as event data, writes it and flushes immediately. SSE framing
	// replaces invalid UTF-8 and normalizes CR/CRLF to LF in strings and byte slices.
	// Other values follow normal gbl serialization, including JSON for composites.
	// A serialization panic terminates the stream: the failure is logged and
	// delivered to a registered OnError, which also receives it when it registers
	// after the failure. An ordinary serialization error is returned to the caller
	// and leaves the stream open.
	// http.ErrAbortHandler bypasses local recovery; panic with it only on the request
	// goroutine so net/http can abort the response.
	Send(v any) error
	// Done closes when the client disconnects, a write fails or the handler exits.
	Done() <-chan struct{}
	// OnError sets the callback for the first stream failure, including
	// serialization panic. It runs asynchronously after termination and in-flight
	// sends drain, including when registered late with the retained failure.
	// Startup failures happen before the handler runs; normal completion and
	// cancellation do not invoke it.
	OnError(func(error))
	// OnComplete sets the callback invoked once after the handler exits and all
	// in-flight writes drain. Stream failures are reported by OnError. It runs
	// asynchronously, including when registered late. Callbacks must not call Send.
	OnComplete(func())
}

// sseWriter serializes business events with heartbeat comments and owns the
// request-scoped cancellation used to stop the user event loop.
type sseWriter struct {
	// wrapped response sink used for frames and flushes
	w responseWriter
	// logger records stream failures and callback panics
	logger Logger
	// request and engine lifetime combined into one stream context
	ctx context.Context
	// first terminal error retained for callbacks registered after termination
	terminalErr error
	// cancels the stream context with a cause
	cancel context.CancelCauseFunc
	// default write deadline renewed before every frame
	writeTimeout time.Duration
	// error callback invoked once for the first stream failure
	onError func(error)
	// completion callback invoked once after normal exit or failure
	onComplete func()
	// stops the engine-shutdown callback when the stream finishes
	stopShutdown func() bool
	// sendMu guards closing and WaitGroup Add against complete Wait.
	sendMu sync.Mutex
	// sends tracks business writes that may still touch the response writer.
	sends sync.WaitGroup
	// guards callback registration and terminal state
	callbackMu sync.Mutex
	// serializes heartbeat and business frames
	mu sync.Mutex
	// closing rejects new sends before cleanup starts.
	closing bool
	// prevents duplicate terminal callbacks and failure logs
	completed bool
	// handlerDone is set only when complete runs after the handler exits.
	handlerDone bool
	// drained is true after all in-flight business sends have finished.
	drained bool
	// records a successful header flush so startup errors are not logged twice
	started bool
	// tracks whether the error callback has already run
	errorNotified bool
	// tracks whether the completion callback has already run
	completeNotified bool
}

// newSSEWriter creates the request-scoped stream without committing headers, so
// parameter binding can still answer a normal 400 before streaming starts.
func newSSEWriter(w responseWriter, r *http.Request, writeTimeout time.Duration,
	logger Logger, streamCtx context.Context) *sseWriter {
	ctx, cancel := context.WithCancelCause(r.Context())
	stopShutdown := context.AfterFunc(streamCtx, func() { cancel(streamCtx.Err()) })
	if err := streamCtx.Err(); err != nil {
		cancel(err)
	}
	return &sseWriter{
		w:            w,
		ctx:          ctx,
		cancel:       cancel,
		writeTimeout: writeTimeout,
		logger:       logger,
		stopShutdown: stopShutdown,
	}
}

// sseHeartbeatInterval keeps idle writes ahead of the configured write deadline.
// With no write deadline, a fixed interval still prevents idle proxies from
// dropping the stream.
func sseHeartbeatInterval(writeTimeout time.Duration) time.Duration {
	if writeTimeout <= 0 {
		return sseMaxHeartbeatInterval
	}
	// Clamp the interval between writeTimeout/2 and the maximum, then raise it
	// to the minimum. With WriteTimeout below 200ms, the heartbeat may no longer
	// lead the write deadline, but such configuration is already pathological.
	// A fixed 100ms floor is more predictable than nanosecond retries and does
	// not change normal heartbeat cadence.
	return max(min(writeTimeout/2, sseMaxHeartbeatInterval), sseMinHeartbeatInterval)
}

// Send converts one value with the same rules as a normal handler result, then
// writes it as one complete SSE event.
func (s *sseWriter) Send(v any) error {
	if err := s.beginSend(); err != nil {
		return err
	}
	defer s.sends.Done()
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	buf := responseBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer releaseResponseBuffer(buf)
	if data, ok := sseDirectFrame(v); ok {
		frameSSEDataUnchecked(buf, data)
		return s.writeFrame(buf.Bytes())
	}
	buf.Write(sseDataPrefix)
	mediaType, err := serializeSSEValue(buf, v)
	if err != nil {
		if errors.Is(err, errSSESerializationPanic) {
			return s.fail(err)
		}
		return err
	}
	if mediaType == applicationJsonCharset {
		buf.Write(sseNewline)
		buf.Write(sseNewline)
		return s.writeFrame(buf.Bytes())
	}
	return s.writeData(buf.Bytes()[len(sseDataPrefix):])
}

// sseDirectFrame returns a read-only payload for the single-line text fast path.
func sseDirectFrame(value any) ([]byte, bool) {
	switch value := value.(type) {
	case string:
		if utf8.ValidString(value) && !strings.ContainsAny(value, "\r\n") {
			return unsafe.Slice(unsafe.StringData(value), len(value)), true
		}
	case []byte:
		if utf8.Valid(value) && !bytes.ContainsAny(value, "\r\n") {
			return value, true
		}
	}
	return nil, false
}

// serializeSSEValue contains user Error and MarshalJSON panics, including panic(nil).
// HTTP aborts propagate to the caller so the request goroutine can reach net/http recovery.
func serializeSSEValue(buf *bytes.Buffer, value any) (mediaType string, err error) {
	panicked := true
	defer func() {
		if panicked {
			recovered := recover()
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			err = errSSESerializationPanic
		}
	}()
	mediaType, err = convertToBuffer(buf, reflect.ValueOf(value))
	panicked = false
	return mediaType, err
}

// beginSend registers one in-flight business write unless closing has started.
func (s *sseWriter) beginSend() error {
	s.sendMu.Lock()
	if s.closing {
		s.sendMu.Unlock()
		if err := context.Cause(s.ctx); err != nil {
			return err
		}
		return context.Canceled
	}
	s.sends.Add(1)
	s.sendMu.Unlock()
	return nil
}

// beginClosing prevents new sends before cleanup waits for existing ones.
func (s *sseWriter) beginClosing() {
	s.sendMu.Lock()
	s.closing = true
	s.sendMu.Unlock()
}

// Done reports stream cancellation to the user event loop.
func (s *sseWriter) Done() <-chan struct{} { return s.ctx.Done() }

// OnError sets the callback for the first stream failure. A callback registered
// after termination runs once all in-flight sends have drained.
func (s *sseWriter) OnError(fn func(error)) {
	s.callbackMu.Lock()
	s.onError = fn
	if s.completed && s.drained && s.terminalErr != nil && !s.errorNotified && fn != nil {
		s.errorNotified = true
		err := s.terminalErr
		s.callbackMu.Unlock()
		go s.runCallback("error", func() { fn(err) })
		return
	}
	s.callbackMu.Unlock()
}

// OnComplete sets the once-only stream termination callback, scheduled
// asynchronously after handler exit and send drain, including late registration.
func (s *sseWriter) OnComplete(fn func()) {
	s.callbackMu.Lock()
	s.onComplete = fn
	if s.completed && s.drained && s.handlerDone && !s.completeNotified && fn != nil {
		s.completeNotified = true
		s.callbackMu.Unlock()
		go s.runCallback("complete", fn)
		return
	}
	s.callbackMu.Unlock()
}

// setHeaders applies the SSE response headers without committing them.
func (s *sseWriter) setHeaders() {
	s.w.Header().Set(contentType, sseContentType)
	s.w.Header().Set("Cache-Control", sseCacheControl)
}

// start sends the response headers so the client can establish the stream before
// the first business event arrives.
func (s *sseWriter) start() error {
	s.setHeaders()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.beforeWrite(); err != nil {
		return err
	}
	if err := s.flush(); err != nil {
		if cause := context.Cause(s.ctx); cause != nil {
			return cause
		}
		return err
	}
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	s.callbackMu.Lock()
	s.started = true
	s.callbackMu.Unlock()
	return nil
}

// startHeartbeat sends periodic comments even when events are flowing.
// The returned function stops the ticker and waits for any write in progress.
func (s *sseWriter) startHeartbeat() func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(sseHeartbeatInterval(s.writeTimeout))
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if err := s.writeHeartbeat(); err != nil {
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// writeHeartbeat sends an SSE comment and flushes it like a business event.
func (s *sseWriter) writeHeartbeat() (err error) {
	// net/http can only recover ErrAbortHandler on the request goroutine.
	// A heartbeat runs separately, so end the stream and wake its handler.
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			err = s.fail(http.ErrAbortHandler)
		}
	}()
	return s.writeFrame(sseHeartbeat)
}

// writeData writes one event while holding the same lock used by heartbeats.
func (s *sseWriter) writeData(data []byte) error {
	buf := responseBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	frameSSEData(buf, data)
	err := s.writeFrame(buf.Bytes())
	releaseResponseBuffer(buf)
	return err
}

// writeFrame writes one already-framed event while holding the heartbeat lock.
func (s *sseWriter) writeFrame(frame []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.beforeWrite(); err != nil {
		if cause := context.Cause(s.ctx); cause != nil && errors.Is(err, cause) {
			// A canceled queued send never reached the response sink.
			return err
		}
		return s.fail(err)
	}
	if err := s.writeFrameIO(frame); err != nil {
		return s.writeFailure(err)
	}
	return nil
}

// newSSEWriterPanicError propagates HTTP aborts and describes other recovered writer panics
// without formatting arbitrary values.
func newSSEWriterPanicError(value any) error {
	if value == http.ErrAbortHandler {
		panic(value)
	}
	if text, ok := value.(string); ok {
		return fmt.Errorf("SSE writer panic: %s", text)
	}
	return fmt.Errorf("SSE writer panic: %T", value)
}

// flush isolates panics from the startup header flush so they follow the same
// failure path as deadline and steady-state writer panics.
func (s *sseWriter) flush() (err error) {
	panicked := true
	defer func() {
		if panicked {
			err = newSSEWriterPanicError(recover())
		}
	}()
	err = http.NewResponseController(s.w).Flush()
	panicked = false
	return err
}

// writeFrameIO isolates panics from the underlying response sink.
func (s *sseWriter) writeFrameIO(frame []byte) (err error) {
	panicked := true
	defer func() {
		if panicked {
			err = newSSEWriterPanicError(recover())
		}
	}()
	n, writeErr := s.w.Write(frame)
	if writeErr == nil && n != len(frame) {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil {
		panicked = false
		return writeErr
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		panicked = false
		return err
	}
	panicked = false
	return nil
}

// beforeWrite rejects a canceled stream and renews the request write deadline.
// SSE always uses a finite deadline so cleanup can drain blocked writes; a writer
// that cannot set deadlines cannot provide that guarantee and fails startup.
func (s *sseWriter) beforeWrite() (err error) {
	panicked := true
	defer func() {
		if panicked {
			err = newSSEWriterPanicError(recover())
		}
	}()
	if err := context.Cause(s.ctx); err != nil {
		panicked = false
		return err
	}
	timeout := s.writeTimeout
	if timeout <= 0 {
		timeout = sseDefaultWriteTimeout
	}
	err = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(timeout))
	panicked = false
	return err
}

// writeFailure gives an already-canceled stream precedence over a racing I/O
// error, so normal disconnect and shutdown do not trigger OnError.
func (s *sseWriter) writeFailure(err error) error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	return s.fail(err)
}

// fail records the first non-cancellation stream error as the cancellation cause
// and invokes terminal callbacks once. A failure racing after normal completion
// still retains terminalErr and notifies a registered OnError. Callers must return
// cancellation directly rather than reporting it as a stream failure.
func (s *sseWriter) fail(err error) error {
	s.beginClosing()
	if s.stopShutdown != nil {
		s.stopShutdown()
	}
	s.cancel(err)
	s.callbackMu.Lock()
	alreadyCompleted := s.completed
	if alreadyCompleted && s.terminalErr != nil {
		s.callbackMu.Unlock()
		return err
	}
	s.completed = true
	s.terminalErr = err
	started := s.started
	var callback func(error)
	if alreadyCompleted && s.drained && s.onError != nil && !s.errorNotified {
		s.errorNotified = true
		callback = s.onError
	}
	s.callbackMu.Unlock()

	if started && s.logger != nil {
		go logSSEFailure(s.logger, err)
	}
	if callback != nil {
		go s.runCallback("error", func() { callback(err) })
	} else if !alreadyCompleted {
		go s.notifyErrorAfterDrain()
	}
	return err
}

// logSSEFailure runs custom Logger code outside stream locks and completion paths.
func logSSEFailure(logger Logger, err error) {
	logger.Error("SSE stream failed", "error", err)
}

// notifyErrorAfterDrain delays OnError until every in-flight Send has finished.
func (s *sseWriter) notifyErrorAfterDrain() {
	s.sends.Wait()
	s.callbackMu.Lock()
	s.drained = true
	if s.terminalErr == nil || s.errorNotified || s.onError == nil {
		s.callbackMu.Unlock()
		return
	}
	s.errorNotified = true
	err := s.terminalErr
	callback := s.onError
	s.callbackMu.Unlock()
	s.runCallback("error", func() { callback(err) })
}

// complete cancels a finished stream, drains business writes and invokes
// OnComplete once.
func (s *sseWriter) complete() {
	s.beginClosing()
	if s.stopShutdown != nil {
		s.stopShutdown()
	}
	s.cancel(nil)
	s.sends.Wait()
	s.callbackMu.Lock()
	s.drained = true
	s.completed = true
	s.handlerDone = true
	onError := s.onError
	onComplete := s.onComplete
	terminalErr := s.terminalErr
	if terminalErr == nil || s.errorNotified {
		onError = nil
	} else if onError != nil {
		s.errorNotified = true
	}
	if s.completeNotified {
		onComplete = nil
	} else if onComplete != nil {
		s.completeNotified = true
	}
	s.callbackMu.Unlock()

	if onError != nil {
		go s.runCallback("error", func() { onError(terminalErr) })
	}
	if onComplete != nil {
		go s.runCallback("complete", onComplete)
	}
}

// runCallback isolates user callback panics, including panic(nil), and reports
// them through the Logger. A custom Logger panic follows its diagnostic and fatal path.
func (s *sseWriter) runCallback(kind string, fn func()) {
	panicked := true
	defer func() {
		if panicked {
			recovered := recover()
			if s.logger != nil {
				// Log only a type/scalar summary: formatting the recovered value itself
				// could invoke application-defined String, Error or Formatter methods.
				s.logger.Error("SSE "+kind+" callback panic", "error", formatPanicValue(recovered),
					"stack", string(debug.Stack()))
			}
		}
	}()
	fn()
	panicked = false
}

// frameSSEDataUnchecked frames a payload already validated as single-line UTF-8.
func frameSSEDataUnchecked(dst *bytes.Buffer, data []byte) {
	dst.Write(sseDataPrefix)
	dst.Write(data)
	dst.Write(sseNewline)
	dst.Write(sseNewline)
}

// frameSSEData frames every payload line as a data field. Invalid UTF-8 is
// replaced, CRLF and bare CR are normalized to LF, and a trailing line break
// produces a final empty data field so the decoded event preserves the payload.
func frameSSEData(dst *bytes.Buffer, data []byte) {
	if !utf8.Valid(data) {
		data = bytes.ToValidUTF8(data, []byte("\xef\xbf\xbd"))
	}
	start := 0
	for {
		end := start
		for end < len(data) && data[end] != '\r' && data[end] != '\n' {
			end++
		}
		dst.Write(sseDataPrefix)
		dst.Write(data[start:end])
		dst.Write(sseNewline)
		if end == len(data) {
			break
		}
		if data[end] == '\r' && end+1 < len(data) && data[end+1] == '\n' {
			end++
		}
		start = end + 1
	}
	dst.Write(sseNewline)
}
