// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
)

// This file holds request body limits, buffering, replay, and read tracking.

// ByteSize is a byte count expressed in bytes, so a size setter signature
// states its unit without a separate suffix or conversion helper.
type ByteSize int

var (
	// errRequestBodyTooLarge is surfaced when an incoming body exceeds the
	// configured cap.
	errRequestBodyTooLarge = errors.New("request body too large")
	// maxBodySize is the live total request body cap, read per request.
	maxBodySize atomic.Int64
	// maxFileMemory is the live multipart file-content memory threshold, read per
	// request and capped by the per-file upload limit before parsing.
	maxFileMemory atomic.Int64
	// maxUploadFileSize is the live per-file upload cap, loaded once per multipart parse.
	maxUploadFileSize atomic.Int64
)

// Shared constants: the default limits applied at startup and
// re-applied defensively if a stored value has been corrupted into a
// non-positive number, and the request body media types used by parsing. JSON
// is matched case-insensitively after trimming parameters; forms arrive under
// the W3C spelling.
const (
	// defaultMaxBodySize is the maximum total request body size: 5 MiB.
	defaultMaxBodySize = 5 << 20
	// defaultMaxFileMemory is the multipart in-memory threshold, not the total
	// upload limit.
	defaultMaxFileMemory = 2 << 20
	// defaultMaxUploadFileSize is the hard cap on each uploaded file: 1 MiB.
	defaultMaxUploadFileSize = 1 << 20
	// maxPooledBodyCapacity is the largest request body buffer retained by the pool.
	maxPooledBodyCapacity = 1 << 20

	// multipartFormData is the body type carrying form fields plus uploaded files.
	multipartFormData = "multipart/form-data"
	// xWwwFormUrlencoded is the body type carrying plain HTML form submissions.
	xWwwFormUrlencoded = "application/x-www-form-urlencoded"
)

// init installs the default request and upload limits.
func init() {
	maxBodySize.Store(defaultMaxBodySize)
	maxFileMemory.Store(defaultMaxFileMemory)
	maxUploadFileSize.Store(defaultMaxUploadFileSize)
}

// bodyBufferPool recycles the buffer used to read JSON and multipart request
// bodies, so repeated requests reuse one backing array. URL-encoded bodies use
// pooledForm-owned storage instead. sync.Pool drops its contents at GC, so an
// oversized body buffer is not pinned indefinitely.
var bodyBufferPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// reserveBodyBuffer leaves room for ReadFrom's final EOF probe. Cap the
// reservation even when the declared length is bogus or the pool will drop
// the buffer. The actual stream is limited separately.
func reserveBodyBuffer(buf *bytes.Buffer, length int64) {
	if length > 0 && length > int64(buf.Cap()-bytes.MinRead) {
		buf.Grow(int(min(length, int64(maxPooledBodyCapacity-bytes.MinRead))) + bytes.MinRead)
	}
}

// recordedBodyPool reuses recorders and bounded prefix storage for requests
// whose Body was read before terminal parameter parsing.
var recordedBodyPool = sync.Pool{
	New: func() any { return new(recordedRequestBody) },
}

// acquireRecordedRequestBody resets a pooled recorder around body.
func acquireRecordedRequestBody(body io.ReadCloser) *recordedRequestBody {
	recorded := recordedBodyPool.Get().(*recordedRequestBody)
	recorded.ReadCloser = body
	recorded.prefix.Reset()
	recorded.err = nil
	return recorded
}

// releaseRecordedRequestBody clears request references and returns a bounded
// recorder to the pool.
func releaseRecordedRequestBody(recorded *recordedRequestBody) {
	if recorded == nil {
		return
	}
	recorded.ReadCloser = nil
	recorded.err = nil
	if recorded.prefix.Cap() > maxPooledBodyCapacity {
		recorded.prefix = bytes.Buffer{}
		return
	}
	// Reset preserves backing bytes; erase the recorded region before reuse.
	clear(recorded.prefix.Bytes())
	recorded.prefix.Reset()
	recordedBodyPool.Put(recorded)
}

// releaseBodyBuffer returns a JSON or multipart body buffer to the pool. The
// caller must be done with every slice aliasing it before releasing ownership.
func releaseBodyBuffer(buf *bytes.Buffer) {
	if buf.Cap() > maxPooledBodyCapacity {
		return
	}
	// Clear the written region before pooling so passwords and tokens from JSON
	// bodies do not remain in the backing array until reuse or garbage collection.
	// Within the 1 MiB limit, clearing is a linear memory-bandwidth operation whose
	// cost is negligible compared with reading and parsing the body. Larger buffers
	// are discarded instead of pooled, so later reuse cannot expose their contents;
	// discarding does not erase them before garbage collection.
	clear(buf.Bytes())
	buf.Reset()
	bodyBufferPool.Put(buf)
}

// SetMaxBodySize sets the hard limit on total request body size for every body
// method (POST, PUT, PATCH), including multipart uploads. Known oversized bodies
// are rejected with 413 before the handler. Unknown-length bodies are bounded
// while they are read: parameter parsing returns 413, while a raw handler
// observes http.MaxBytesError itself. It may be called only once. It panics on a
// non-positive size, a second call, or after Run is claimed because the limit is
// assembly input for the frozen request pipeline.
func SetMaxBodySize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxBodySize")
	if !defaultEngine.maxBodySizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl: SetMaxBodySize may only be called once")
		return
	}
	if size <= 0 {
		unlock()
		defaultEngine.failStartup("gbl: max body size must be greater than zero")
		return
	}
	maxBodySize.Store(int64(size))
	unlock()
}

// SetMaxFileSize sets the aggregate multipart file-content memory threshold;
// excess may spill to temporary files. The effective threshold is the smaller
// of size and SetMaxUploadFileSize's cap. Non-file fields and the separately
// buffered full request body use additional memory. This does not limit
// the total upload size; see SetMaxBodySize for that. It may be called only once.
// Panics on a non-positive size, a second call, and once Run is claimed.
func SetMaxFileSize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxFileSize")
	if !defaultEngine.maxFileSizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl: SetMaxFileSize may only be called once")
		return
	}
	if size <= 0 {
		unlock()
		defaultEngine.failStartup("gbl: multipart memory threshold must be greater than zero")
		return
	}
	maxFileMemory.Store(int64(size))
	unlock()
}

// SetMaxUploadFileSize sets a hard cap on each framework-parsed multipart part
// that carries a filename, not raw-stream uploads and not non-file fields. A file
// exceeding the cap aborts the request with 413, before the handler runs. It
// defaults to defaultMaxUploadFileSize (1 MiB). Non-file fields are bounded by
// SetMaxBodySize (total body) and the standard multipart parser's own limits on
// field count and memory. Distinct from SetMaxFileSize, which is only the
// in-memory spill threshold. It may be called only once. Panics on a
// non-positive size, a second call, and once Run is claimed.
func SetMaxUploadFileSize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxUploadFileSize")
	if !defaultEngine.maxUploadFileSizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl: SetMaxUploadFileSize may only be called once")
		return
	}
	if size <= 0 {
		unlock()
		defaultEngine.failStartup("gbl: max upload file size must be greater than zero")
		return
	}
	maxUploadFileSize.Store(int64(size))
	unlock()
}

// replayRequestBody replays a reader while retaining the original closer, so
// replacing Body does not change its lifecycle.
type replayRequestBody struct {
	// Reader replays cached bytes, optionally followed by the remaining stream.
	io.Reader
	// closer owns the original request body lifecycle.
	closer io.Closer
}

// Close closes the original request body.
func (b *replayRequestBody) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

// recordedRequestBody lazily records bytes read through Context.Body. The
// underlying reader remains the bounded stream, so replay cannot exceed the
// original request limit and partial reads preserve streaming semantics.
type recordedRequestBody struct {
	// ReadCloser is the original bounded request stream.
	io.ReadCloser
	// prefix retains bytes read before terminal parameter parsing.
	prefix bytes.Buffer
	// err is the terminal stream error replayed after the prefix.
	err error
}

// Read records bytes returned by the bounded stream and retains its terminal error.
func (b *recordedRequestBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		_, _ = b.prefix.Write(p[:n])
	}
	if err != nil {
		b.err = err
	}
	return n, err
}

// recordedBodyReplay returns a recorded prefix before continuing the bounded stream.
type recordedBodyReplay struct {
	// prefix is the recorded byte sequence returned before the remaining stream.
	prefix []byte
	// offset is the next unread position in prefix.
	offset int
	// remaining continues the bounded stream when no terminal error was recorded.
	remaining io.Reader
	// err is returned after the prefix when recording ended with an error.
	err error
	// closer owns the original request body lifecycle.
	closer io.Closer
}

// Read returns recorded bytes before the terminal error or remaining stream.
func (b *recordedBodyReplay) Read(p []byte) (int, error) {
	if b.offset < len(b.prefix) {
		n := copy(p, b.prefix[b.offset:])
		b.offset += n
		return n, nil
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.remaining.Read(p)
}

// Close closes the original request body when a closer is present.
func (b *recordedBodyReplay) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

// replay returns the original stream when empty or a reader that starts with the recorded prefix.
func (b *recordedRequestBody) replay() io.ReadCloser {
	if b.prefix.Len() == 0 && b.err == nil {
		return b.ReadCloser
	}
	replay := &recordedBodyReplay{
		prefix: b.prefix.Bytes(),
		closer: b.ReadCloser,
	}
	if b.err != nil {
		replay.err = b.err
	} else {
		replay.remaining = b.ReadCloser
	}
	return replay
}

// preparedRequestBody marks a body already wrapped with the framework limit.
// The wrapper makes boundary preparation idempotent while still allowing a
// middleware-replaced body to be limited again during parameter parsing.
type preparedRequestBody struct {
	// ReadCloser is the bounded request stream.
	io.ReadCloser
	// recorded is installed on pre-parse Context.Body calls for body-parsing routes; Read records bytes.
	recorded *recordedRequestBody
}

// replayRecordedRequestBody switches a lazily recorded body to prefix replay
// plus its remaining bounded stream. Bodies never read through Context.Body
// retain the original streaming path.
func replayRecordedRequestBody(r *http.Request) {
	prepared, ok := r.Body.(*preparedRequestBody)
	if !ok || prepared.recorded == nil {
		return
	}
	r.Body = prepared.recorded.replay()
}

// prepareRequestBody applies the total body cap before media-type parsing. A
// known oversized length is rejected without reading. Every non-empty body is
// wrapped, not only unknown-length bodies, because middleware may replace or
// expand a body without updating ContentLength. The wrapper keeps raw handlers
// streaming and makes repeated preparation idempotent.
func prepareRequestBody(w http.ResponseWriter, r *http.Request) error {
	method, known := methodOf(r.Method)
	if !known || !method.isBodyMethod() {
		return nil
	}

	limit := requestBodyLimit()
	if r.ContentLength > limit {
		return errRequestBodyTooLarge
	}
	wrapRequestBody(w, r, limit)
	return nil
}

// requestBodyLimit returns the live body cap or its default after invalid stored state.
func requestBodyLimit() int64 {
	limit := maxBodySize.Load()
	if limit <= 0 {
		return defaultMaxBodySize
	}
	return limit
}

// wrapRequestBody installs one idempotent MaxBytesReader wrapper around a nonempty body.
func wrapRequestBody(w http.ResponseWriter, r *http.Request, limit int64) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	if _, ok := r.Body.(*preparedRequestBody); ok {
		return
	}
	r.Body = &preparedRequestBody{ReadCloser: http.MaxBytesReader(w, r.Body, limit)}
}

// replayUnsupportedRequestBody buffers an unknown-length body after
// prepareRequestBody has installed MaxBytesReader. The bound keeps pre-reading
// finite; a successful read is replayed for application code, while a read
// failure is classified before any handler can observe the partial body.
func replayUnsupportedRequestBody(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	unknownLength := r.ContentLength < 0 ||
		(r.ContentLength == 0 && r.Body != http.NoBody)
	if !unknownLength {
		return nil
	}

	original := r.Body
	data, err := io.ReadAll(original)
	if err != nil {
		return classifyBodyReadError(err)
	}
	r.Body = &replayRequestBody{Reader: bytes.NewReader(data), closer: original}
	r.ContentLength = int64(len(data))
	return nil
}
