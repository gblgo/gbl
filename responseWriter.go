// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// responseWriter is the framework's internal response sink; business handlers
// receive public capability-aware views instead. It embeds http.ResponseWriter
// and adds unexported accessors for deferred writeback: status and write state,
// effective status and byte count.
// The type stays unexported so none of those internals surface in the public API.
type responseWriter interface {
	// ResponseWriter http.ResponseWriter provides the base header, status and body methods.
	http.ResponseWriter
	// written reports pre-hijack Write/WriteString attempts, including empty or body-policy-rejected writes.
	written() bool
	// flushed reports whether the final status has reached the underlying writer.
	flushed() bool
	// hijacked reports whether connection ownership has been transferred.
	hijacked() bool
	// headed reports whether a status has been recorded.
	headed() bool
	// writeHeader flushes the recorded status exactly once.
	writeHeader()
	// replaceStatus replaces an unflushed staged status during panic recovery.
	replaceStatus(int)
	// status returns the effective status, defaulting to 200.
	status() int
	// size returns the body byte count written so far.
	size() int
}

// pooledResponseWriter is the pooled wrapper the engine hands down. It records
// the status and byte count so a panic or post-handler middleware can still flush
// the right status, and mirrors the net/http rule that the first body write
// commits whatever status was set beforehand.
type pooledResponseWriter struct {
	// w is the wrapped sink, reset per request and never retained across requests.
	w http.ResponseWriter
	// hijacks owns hijacked connections until user Close or Shutdown.
	hijacks *hijackRegistry

	// statusCode is the recorded status code.
	statusCode int
	// bytesWritten sums the byte counts returned by underlying writes.
	bytesWritten int

	// writtenStatus records pre-hijack Write/WriteString attempts, including empty or body-policy-rejected writes.
	writtenStatus bool
	// headedStatus records whether WriteHeader has recorded a status.
	headedStatus bool
	// flushedStatus records whether the status has reached the underlying writer.
	flushedStatus bool
	// hijackedStatus records whether Hijack transferred connection ownership.
	hijackedStatus bool
	// varyAcceptEncoding records whether compression requires a Vary cache field.
	varyAcceptEncoding bool
}

// hijackRegistry tracks connections removed from net/http by a successful Hijack.
type hijackRegistry struct {
	// mu guards the tracked connections and closed state.
	mu sync.Mutex
	// connections contains live user-owned connections.
	connections map[*hijackedConn]struct{}
	// closed rejects new Hijack calls after shutdown starts closing connections.
	closed bool
}

// hijackedConn removes itself from the registry when the user closes it.
type hijackedConn struct {
	// Conn is the underlying user-owned connection.
	net.Conn
	// registry is the owner that must stop tracking this connection.
	registry *hijackRegistry
}

// newHijackRegistry creates an empty connection registry.
func newHijackRegistry() *hijackRegistry {
	return &hijackRegistry{connections: make(map[*hijackedConn]struct{})}
}

// track registers conn unless shutdown has already closed the registry.
func (r *hijackRegistry) track(conn net.Conn) (net.Conn, bool) {
	if conn == nil {
		return nil, false
	}
	tracked := &hijackedConn{Conn: conn, registry: r}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = conn.Close()
		return nil, false
	}
	r.connections[tracked] = struct{}{}
	r.mu.Unlock()
	return tracked, true
}

// remove stops tracking a connection closed by its user.
func (r *hijackRegistry) remove(conn *hijackedConn) {
	r.mu.Lock()
	delete(r.connections, conn)
	r.mu.Unlock()
}

// closeAll rejects new connections and closes every currently tracked connection.
func (r *hijackRegistry) closeAll() {
	r.mu.Lock()
	r.closed = true
	connections := make([]*hijackedConn, 0, len(r.connections))
	for conn := range r.connections {
		connections = append(connections, conn)
	}
	clear(r.connections)
	r.mu.Unlock()

	for _, conn := range connections {
		_ = conn.Conn.Close()
	}
}

// Close removes the connection from its registry before closing it.
func (c *hijackedConn) Close() error {
	c.registry.remove(c)
	return c.Conn.Close()
}

// WriteHeader forwards informational responses immediately and records the first
// final status for deferred writeback. A protocol switch is final and is sent at
// once because no regular response body follows it.
func (rw *pooledResponseWriter) WriteHeader(code int) {
	if rw.headedStatus || rw.flushedStatus || rw.hijackedStatus {
		return
	}
	if code < 100 || code > 999 {
		panic("invalid WriteHeader code " + strconv.Itoa(code))
	}

	if code == http.StatusSwitchingProtocols {
		rw.headedStatus = true
		rw.statusCode = code
		rw.writeHeader()
		return
	}

	if code < 200 {
		rw.w.WriteHeader(code)
		return
	}

	rw.headedStatus = true
	rw.statusCode = code
}

// Header exposes the underlying writer's live header map; only final status is
// staged, not headers or byte counts. net/http snapshots headers when the status
// is flushed, so they must already be on the underlying writer by then.
// Use Set/Add/Del; direct map writes must use http.CanonicalHeaderKey casing.
func (rw *pooledResponseWriter) Header() http.Header {
	return rw.w.Header()
}

// Write flushes any recorded status before the body, so a status set earlier
// (for example by a middleware) is not silently downgraded to 200 once the
// first byte commits the response. Statuses that forbid bodies reject non-empty
// writes.
func (rw *pooledResponseWriter) Write(data []byte) (int, error) {
	if rw.hijackedStatus {
		return 0, http.ErrHijacked
	}
	rw.writtenStatus = true
	rw.writeHeader()
	if len(data) > 0 && !bodyAllowedForStatus(rw.status()) {
		return 0, http.ErrBodyNotAllowed
	}
	n, err := rw.w.Write(data)
	rw.bytesWritten += n
	return n, err
}

// WriteString preserves Write state-machine semantics while avoiding a
// string-to-byte conversion when the underlying writer supports io.StringWriter.
func (rw *pooledResponseWriter) WriteString(data string) (int, error) {
	if rw.hijackedStatus {
		return 0, http.ErrHijacked
	}
	rw.writtenStatus = true
	rw.writeHeader()
	if len(data) > 0 && !bodyAllowedForStatus(rw.status()) {
		return 0, http.ErrBodyNotAllowed
	}
	n, err := io.WriteString(rw.w, data)
	rw.bytesWritten += n
	return n, err
}

// responseCopyBufferPool holds the fixed scratch buffers used by copyResponse.
var responseCopyBufferPool = sync.Pool{New: func() any { return new([32 * 1024]byte) }}

// copyResponse drains src into dst through a pooled buffer, preferring a
// destination ReaderFrom when one is available.
func copyResponse(dst io.Writer, src io.Reader) (int64, error) {
	if rf, ok := dst.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	buf := responseCopyBufferPool.Get().(*[32 * 1024]byte)
	defer responseCopyBufferPool.Put(buf)
	return io.CopyBuffer(dst, src, buf[:])
}

// ReadFrom keeps writes observable: an opaque ReaderFrom cannot report byte counts after a source panic.
func (rw *pooledResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	return copyResponse(struct{ io.Writer }{rw}, src)
}

// writeResponseBody records sink failures because a committed response cannot be replaced.
func writeResponseBody(logger Logger, rw responseWriter, body []byte) {
	n, err := rw.Write(body)
	if err == nil && n == len(body) {
		return
	}
	if err == nil {
		err = io.ErrShortWrite
	}
	logger.Error("response write failed",
		"status", rw.status(),
		"written", n,
		"total", len(body),
		"error", err,
	)
}

// status reports the response code as it stands or was sent: the recorded one
// once WriteHeader has run, otherwise net/http implicit 200 default.
func (rw *pooledResponseWriter) status() int {
	if rw.headedStatus {
		return rw.statusCode
	}
	return http.StatusOK
}

// bodyAllowedForStatus rejects bodies for informational responses and the three
// final statuses whose RFC semantics forbid a response body.
func bodyAllowedForStatus(code int) bool {
	return code >= http.StatusOK && code != http.StatusNoContent &&
		code != http.StatusResetContent && code != http.StatusNotModified
}

// clearBodyMetadata removes length, range and digest headers and TrailerPrefix values.
func clearBodyMetadata(header http.Header) {
	header.Del("Content-Length")
	header.Del("Content-Range")
	header.Del("Content-Md5")
	header.Del("Digest")
	header.Del("Content-Digest")
	header.Del("Repr-Digest")

	// Header.Set preserves suffix casing after the colon in TrailerPrefix.
	for key := range header {
		name, trailer := strings.CutPrefix(key, http.TrailerPrefix)
		if !trailer {
			continue
		}
		switch {
		case strings.EqualFold(name, "Content-Length"), strings.EqualFold(name, "Content-Range"),
			strings.EqualFold(name, "Content-MD5"), strings.EqualFold(name, "Digest"),
			strings.EqualFold(name, "Content-Digest"), strings.EqualFold(name, "Repr-Digest"):
			delete(header, key)
		}
	}
}

// resetRepresentationHeaders removes metadata tied to a replaced response body.
func resetRepresentationHeaders(header http.Header) {
	header.Del(contentEncoding)
	header.Del("Etag")
	clearBodyMetadata(header)
}

// resetRepresentationHeadersForStatus removes metadata tied to a replaced body,
// retaining Etag for 304 and Content-Range for 416 when present.
func resetRepresentationHeadersForStatus(header http.Header, status int) {
	etag := header.Get("Etag")
	contentRange := header.Get("Content-Range")
	resetRepresentationHeaders(header)
	if status == http.StatusNotModified && etag != empty {
		header.Set("Etag", etag)
	}
	if status == http.StatusRequestedRangeNotSatisfiable && contentRange != empty {
		header.Set("Content-Range", contentRange)
	}
}

// size reports how many body bytes have been written so far.
func (rw *pooledResponseWriter) size() int { return rw.bytesWritten }

// written reports pre-hijack Write/WriteString attempts, including empty or body-policy-rejected writes.
func (rw *pooledResponseWriter) written() bool {
	return rw.writtenStatus
}

// flushed reports whether the final status has reached the underlying writer.
func (rw *pooledResponseWriter) flushed() bool {
	return rw.flushedStatus
}

// hijacked reports whether Hijack transferred connection ownership.
func (rw *pooledResponseWriter) hijacked() bool {
	return rw.hijackedStatus
}

// headed reports whether a status code has been recorded.
func (rw *pooledResponseWriter) headed() bool {
	return rw.headedStatus
}

// writeHeader sends the final status exactly once, defaulting to 200 when a body
// or flush commits the response before an explicit final status.
func (rw *pooledResponseWriter) writeHeader() {
	if rw.flushedStatus || rw.hijackedStatus {
		return
	}
	rw.flushedStatus = true

	if !rw.headedStatus {
		rw.headedStatus = true
		rw.statusCode = http.StatusOK
	}
	if rw.statusCode == http.StatusResetContent {
		rw.Header().Del("Content-Length")
	}
	if rw.varyAcceptEncoding {
		ensureVaryAcceptEncoding(rw.Header())
	}
	rw.w.WriteHeader(rw.statusCode)
}

// replaceStatus overrides a staged status only while no response has been sent.
func (rw *pooledResponseWriter) replaceStatus(code int) {
	if rw.flushedStatus || rw.hijackedStatus || rw.writtenStatus {
		return
	}
	rw.headedStatus = true
	rw.statusCode = code
}

// Flush commits the current status and forwards to the underlying flusher when
// the sink supports streaming.
func (rw *pooledResponseWriter) Flush() {
	_ = rw.FlushError()
}

// FlushError reports whether the sink can flush and forwards a supported flush.
// It returns http.ErrNotSupported when the Unwrap chain has no flush capability.
func (rw *pooledResponseWriter) FlushError() error {
	if rw.hijackedStatus {
		return http.ErrHijacked
	}
	if !supportsFlush(rw.w) {
		return http.ErrNotSupported
	}
	rw.writeHeader()
	return http.NewResponseController(rw.w).Flush()
}

// supportsFlush reports whether the Unwrap chain exposes FlushError or Flusher.
func supportsFlush(w http.ResponseWriter) bool {
	for w != nil {
		if supporter, ok := w.(interface {
			// supportsFlush reports capability through a wrapper without exposing it publicly.
			supportsFlush() bool
		}); ok {
			return supporter.supportsFlush()
		}
		if _, ok := w.(interface {
			// FlushError reports whether this wrapper supports error-returning flushes.
			FlushError() error
		}); ok {
			return true
		}
		if _, ok := w.(http.Flusher); ok {
			return true
		}
		unwrapper, ok := w.(interface {
			// Unwrap exposes the next writer in the capability chain.
			Unwrap() http.ResponseWriter
		})
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
	}
	return false
}

// Hijack forwards connection ownership when the underlying sink supports it.
// An explicitly staged final status is committed first; a bare hijack does not
// invent a 200 response. It returns http.ErrNotSupported when hijacking is
// unavailable throughout the Unwrap chain.
func (rw *pooledResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if rw.hijackedStatus {
		return nil, nil, http.ErrHijacked
	}
	if rw.headedStatus && !rw.flushedStatus {
		rw.writeHeader()
	}
	conn, buffered, err := http.NewResponseController(rw.w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	rw.hijackedStatus = true
	if rw.hijacks != nil && conn != nil {
		tracked, ok := rw.hijacks.track(conn)
		if !ok {
			return nil, nil, http.ErrServerClosed
		}
		conn = tracked
	}
	return conn, buffered, nil
}

// Push forwards HTTP/2 server pushes when the underlying sink supports them.
// It returns http.ErrNotSupported when the Unwrap chain has no push capability.
func (rw *pooledResponseWriter) Push(target string, opts *http.PushOptions) error {
	for current := rw.w; current != nil; {
		if pusher, ok := current.(http.Pusher); ok {
			return pusher.Push(target, opts)
		}
		unwrapper, ok := current.(interface {
			// Unwrap exposes the next writer in the capability chain.
			Unwrap() http.ResponseWriter
		})
		if !ok {
			break
		}
		current = unwrapper.Unwrap()
	}
	return http.ErrNotSupported
}

// Unwrap returns the wrapped writer so http.ResponseController can reach
// capabilities this wrapper does not forward, such as SetWriteDeadline.
func (rw *pooledResponseWriter) Unwrap() http.ResponseWriter {
	return rw.w
}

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

// ReadFrom drains src into the wrapped writer, keeping its ReaderFrom fast path.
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
		unwrapper, ok := w.(interface {
			// Unwrap exposes the next writer in the capability chain.
			Unwrap() http.ResponseWriter
		})
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
	}
	return false
}

// supportsPush reports whether the Unwrap chain exposes http.Pusher.
func supportsPush(w http.ResponseWriter) bool {
	for w != nil {
		if _, ok := w.(http.Pusher); ok {
			return true
		}
		unwrapper, ok := w.(interface {
			// Unwrap exposes the next writer in the capability chain.
			Unwrap() http.ResponseWriter
		})
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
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
