// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"sync"
)

// writerCapability records optional interfaces exposed by a public writer view.
type writerCapability uint8

const (
	// writerCapabilityFlush exposes streaming flush support.
	writerCapabilityFlush writerCapability = 1 << iota
	// writerCapabilityHijack exposes connection hijacking support.
	writerCapabilityHijack
	// writerCapabilityPush exposes HTTP/2 server push support.
	writerCapabilityPush
)

// responseWriterView provides shared base behavior for optional capability views.
type responseWriterView struct {
	// ResponseWriter is the writer whose state and headers the view exposes.
	http.ResponseWriter
}

// Unwrap returns the writer wrapped by the view.
func (w *responseWriterView) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteString forwards a string without first converting it to a byte slice.
func (w *responseWriterView) WriteString(data string) (int, error) {
	return io.WriteString(w.ResponseWriter, data)
}

// ReadFrom copies src through the framework's Write path to preserve byte counts.
func (w *responseWriterView) ReadFrom(src io.Reader) (int64, error) {
	return copyResponse(w.ResponseWriter, src)
}

// flushResponseWriterView adds streaming flush support to the base view.
type flushResponseWriterView struct {
	// responseWriterView supplies the base writer behavior.
	responseWriterView
}

// Flush commits buffered response data and ignores any flush error.
func (w *flushResponseWriterView) Flush() { _ = w.FlushError() }

// FlushError flushes through the response controller. It returns
// http.ErrNotSupported when flushing is unavailable.
func (w *flushResponseWriterView) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// hijackResponseWriterView adds connection hijacking support to the base view.
type hijackResponseWriterView struct {
	// responseWriterView supplies the base writer behavior.
	responseWriterView
}

// Hijack transfers connection ownership through the response controller. It
// returns http.ErrNotSupported when hijacking is unavailable.
func (w *hijackResponseWriterView) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// pushResponseWriterView adds HTTP/2 server push support to the base view.
type pushResponseWriterView struct {
	// responseWriterView supplies the base writer behavior.
	responseWriterView
}

// Push forwards an HTTP/2 server push. It returns http.ErrNotSupported when
// pushing is unavailable.
func (w *pushResponseWriterView) Push(target string, opts *http.PushOptions) error {
	return w.ResponseWriter.(http.Pusher).Push(target, opts)
}

// flushHijackResponseWriterView combines flush and hijack support.
type flushHijackResponseWriterView struct {
	// flushResponseWriterView supplies base and flush behavior.
	flushResponseWriterView
}

// Hijack transfers connection ownership through the response controller. It
// returns http.ErrNotSupported when hijacking is unavailable.
func (w *flushHijackResponseWriterView) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// flushPushResponseWriterView combines flush and push support.
type flushPushResponseWriterView struct {
	// flushResponseWriterView supplies base and flush behavior.
	flushResponseWriterView
}

// Push forwards an HTTP/2 server push. It returns http.ErrNotSupported when
// pushing is unavailable.
func (w *flushPushResponseWriterView) Push(target string, opts *http.PushOptions) error {
	return w.ResponseWriter.(http.Pusher).Push(target, opts)
}

// hijackPushResponseWriterView combines hijack and push support.
type hijackPushResponseWriterView struct {
	// hijackResponseWriterView supplies base and hijack behavior.
	hijackResponseWriterView
}

// Hijack transfers connection ownership through the response controller. It
// returns http.ErrNotSupported when hijacking is unavailable.
func (w *hijackPushResponseWriterView) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// Push forwards an HTTP/2 server push. It returns http.ErrNotSupported when
// pushing is unavailable.
func (w *hijackPushResponseWriterView) Push(target string, opts *http.PushOptions) error {
	return w.ResponseWriter.(http.Pusher).Push(target, opts)
}

// flushHijackPushResponseWriterView combines flush, hijack and push support.
type flushHijackPushResponseWriterView struct {
	// flushHijackResponseWriterView supplies base, flush and hijack behavior.
	flushHijackResponseWriterView
}

// Push forwards an HTTP/2 server push. It returns http.ErrNotSupported when
// pushing is unavailable.
func (w *flushHijackPushResponseWriterView) Push(
	target string,
	opts *http.PushOptions,
) error {
	return w.ResponseWriter.(http.Pusher).Push(target, opts)
}

var (
	// responseWriterViewPool pools views without optional capabilities.
	responseWriterViewPool = sync.Pool{New: func() any { return new(responseWriterView) }}
	// flushWriterViewPool pools views with flush support.
	flushWriterViewPool = sync.Pool{New: func() any { return new(flushResponseWriterView) }}
	// hijackWriterViewPool pools views with hijack support.
	hijackWriterViewPool = sync.Pool{New: func() any { return new(hijackResponseWriterView) }}
	// pushWriterViewPool pools views with push support.
	pushWriterViewPool = sync.Pool{New: func() any { return new(pushResponseWriterView) }}
	// flushHijackWriterViewPool pools views with flush and hijack support.
	flushHijackWriterViewPool = sync.Pool{New: func() any { return new(flushHijackResponseWriterView) }}
	// flushPushWriterViewPool pools views with flush and push support.
	flushPushWriterViewPool = sync.Pool{New: func() any { return new(flushPushResponseWriterView) }}
	// hijackPushWriterViewPool pools views with hijack and push support.
	hijackPushWriterViewPool = sync.Pool{New: func() any { return new(hijackPushResponseWriterView) }}
	// flushHijackPushWriterViewPool pools views with all optional capabilities.
	flushHijackPushWriterViewPool = sync.Pool{New: func() any { return new(flushHijackPushResponseWriterView) }}
)

// supportsHijack reports whether the Unwrap chain exposes http.Hijacker.
func supportsHijack(w http.ResponseWriter) bool {
	for w != nil {
		if _, ok := w.(http.Hijacker); ok {
			return true
		}
		w = unwrapResponseWriter(w)
	}
	return false
}

// supportsPush reports whether the Unwrap chain exposes http.Pusher.
func supportsPush(w http.ResponseWriter) bool {
	for w != nil {
		if _, ok := w.(http.Pusher); ok {
			return true
		}
		w = unwrapResponseWriter(w)
	}
	return false
}

// writerCapabilitiesOf returns the optional capabilities available through w.
func writerCapabilitiesOf(w http.ResponseWriter) writerCapability {
	// capabilities accumulates the supported optional interfaces.
	var capabilities writerCapability
	if supportsFlush(w) {
		capabilities |= writerCapabilityFlush
	}
	if supportsHijack(w) {
		capabilities |= writerCapabilityHijack
	}
	if supportsPush(w) {
		capabilities |= writerCapabilityPush
	}
	return capabilities
}

// acquirePublicResponseWriter returns a pooled view exposing both the required
// interface shape and every optional capability supported by the wrapped writer.
func (rw *pooledResponseWriter) acquirePublicResponseWriter(
	required writerCapability,
) http.ResponseWriter {
	// The static requirement sets a minimum; the union preserves all capabilities
	// available on the underlying protocol writer.
	capabilities := writerCapabilitiesOf(rw.w) | required
	switch capabilities {
	case writerCapabilityFlush | writerCapabilityHijack | writerCapabilityPush:
		view := flushHijackPushWriterViewPool.Get().(*flushHijackPushResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityFlush | writerCapabilityHijack:
		view := flushHijackWriterViewPool.Get().(*flushHijackResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityFlush | writerCapabilityPush:
		view := flushPushWriterViewPool.Get().(*flushPushResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityHijack | writerCapabilityPush:
		view := hijackPushWriterViewPool.Get().(*hijackPushResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityFlush:
		view := flushWriterViewPool.Get().(*flushResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityHijack:
		view := hijackWriterViewPool.Get().(*hijackResponseWriterView)
		view.ResponseWriter = rw
		return view
	case writerCapabilityPush:
		view := pushWriterViewPool.Get().(*pushResponseWriterView)
		view.ResponseWriter = rw
		return view
	default:
		view := responseWriterViewPool.Get().(*responseWriterView)
		view.ResponseWriter = rw
		return view
	}
}

// releasePublicResponseWriter clears request state and returns a view to its pool.
func releasePublicResponseWriter(w http.ResponseWriter) {
	switch view := w.(type) {
	case *flushHijackPushResponseWriterView:
		view.ResponseWriter = nil
		flushHijackPushWriterViewPool.Put(view)
	case *flushHijackResponseWriterView:
		view.ResponseWriter = nil
		flushHijackWriterViewPool.Put(view)
	case *flushPushResponseWriterView:
		view.ResponseWriter = nil
		flushPushWriterViewPool.Put(view)
	case *hijackPushResponseWriterView:
		view.ResponseWriter = nil
		hijackPushWriterViewPool.Put(view)
	case *flushResponseWriterView:
		view.ResponseWriter = nil
		flushWriterViewPool.Put(view)
	case *hijackResponseWriterView:
		view.ResponseWriter = nil
		hijackWriterViewPool.Put(view)
	case *pushResponseWriterView:
		view.ResponseWriter = nil
		pushWriterViewPool.Put(view)
	case *responseWriterView:
		view.ResponseWriter = nil
		responseWriterViewPool.Put(view)
	}
}
