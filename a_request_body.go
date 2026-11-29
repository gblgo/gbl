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

// ByteSize is a human-readable byte count used by the size setters: the
// exported type name tells a caller, at the signature, that the value is bytes.
type ByteSize int

var (
	// surfaced when an incoming body exceeds the configured cap
	requestBodyTooLargeError = errors.New("request body too large")
	// live total request body cap, read per request
	maxBodySize atomic.Int64
	// live multipart file-content memory threshold, read per request and capped by
	// the per-file upload limit before parsing
	maxFileMemory atomic.Int64
	// live per-file upload cap, read per file
	maxUploadFileSize atomic.Int64
)

// Shared constants: the default limits applied at startup and
// re-applied defensively if a stored value has been corrupted into a
// non-positive number, and the request body media types used by parsing. JSON
// is matched case-insensitively after trimming parameters; forms arrive under
// the W3C spelling.
const (
	// Maximum total request body size: 5 MiB.
	defaultMaxBodySize = 5 << 20
	// Multipart in-memory threshold, not total upload limit.
	defaultMaxFileMemory = 2 << 20
	// Hard cap on each individual uploaded file: 1 MiB.
	defaultMaxUploadFileSize = 1 << 20
	// largest request body buffer retained by the pool
	maxPooledBodyCapacity = 1 << 20

	// body type carrying form fields plus uploaded files
	multipartFormData = "multipart/form-data"
	// body type carrying plain HTML form submissions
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

// recordedBodyPool reuses recorders and bounded prefix storage for requests
// whose Body was read before terminal parameter parsing.
var recordedBodyPool = sync.Pool{
	New: func() any { return new(recordedRequestBody) },
}

func acquireRecordedRequestBody(body io.ReadCloser) *recordedRequestBody {
	recorded := recordedBodyPool.Get().(*recordedRequestBody)
	recorded.ReadCloser = body
	recorded.prefix.Reset()
	recorded.err = nil
	return recorded
}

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
	recorded.prefix.Reset()
	recordedBodyPool.Put(recorded)
}

// releaseBodyBuffer returns a JSON or multipart body buffer to the pool. The
// caller must be done with every slice aliasing it before releasing ownership.
func releaseBodyBuffer(buf *bytes.Buffer) {
	if buf.Cap() > maxPooledBodyCapacity {
		return
	}
	buf.Reset()
	bodyBufferPool.Put(buf)
}

// SetMaxBodySize sets the hard limit on the total request body size, applied
// to every body method (POST, PUT, PATCH), multipart uploads included. Known
// oversized bodies are rejected with 413 before the handler. Unknown-length
// bodies are bounded while they are read: parameter parsing returns 413, while
// a raw handler observes http.MaxBytesError itself. It may be called only once.
// Panics on a non-positive size, a second call, and once Run is claimed: the
// limits are assembling input like everything else the frozen request pipeline
// reads.
func SetMaxBodySize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxBodySize")
	if !defaultEngine.maxBodySizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl.SetMaxBodySize may only be called once")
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

// SetMaxFileSize sets the multipart in-memory spill threshold for file content:
// file content up to size stays in memory, and excess spills to temporary files.
// The parser also reserves memory for non-file form fields. This does not limit
// the total upload size; see SetMaxBodySize for that. It may be called only once.
// Panics on a non-positive size, a second call, and once Run is claimed.
func SetMaxFileSize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxFileSize")
	if !defaultEngine.maxFileSizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl.SetMaxFileSize may only be called once")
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

// SetMaxUploadFileSize sets a hard, per-file cap on every uploaded file
// (any field, any part): a multipart file whose size exceeds the cap aborts
// the request with 413, before the handler runs. It defaults to
// defaultMaxUploadFileSize (1 MiB). Distinct from SetMaxFileSize, which is
// only the in-memory spill threshold, and from SetMaxBodySize, which caps the
// total body. It may be called only once. Panics on a non-positive size, a second
// call, and once Run is claimed.
func SetMaxUploadFileSize(size ByteSize) {
	unlock := defaultEngine.assertAssembling("SetMaxUploadFileSize")
	if !defaultEngine.maxUploadFileSizeSet.CompareAndSwap(false, true) {
		unlock()
		defaultEngine.failStartup("gbl.SetMaxUploadFileSize may only be called once")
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
	io.ReadCloser
	prefix bytes.Buffer
	err    error
}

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

type recordedBodyReplay struct {
	prefix    []byte
	offset    int
	remaining io.Reader
	err       error
	closer    io.Closer
}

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

func (b *recordedBodyReplay) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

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
	io.ReadCloser
	// recorded is installed only when Context.Body is read before parsing.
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
		return requestBodyTooLargeError
	}
	wrapRequestBody(w, r, limit)
	return nil
}

func requestBodyLimit() int64 {
	limit := maxBodySize.Load()
	if limit <= 0 {
		return defaultMaxBodySize
	}
	return limit
}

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
