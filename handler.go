// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
	"github.com/gblgo/gbl/requestscope"
)

// This file is the core request dispatch: match a route, run its frozen
// middleware chain whose terminal endpoint invokes the business handler, then
// write the staged result.

// Request scratch is cleared before reuse. Routing error bodies are read-only.
var (
	// responseWriterPool recycles the per-request writer wrapper.
	responseWriterPool = sync.Pool{
		New: func() any { return &pooledResponseWriter{} },
	}
	// pathParamsPool recycles small maps of captured path parameters.
	pathParamsPool = sync.Pool{
		New: func() any { return make(map[string]string, 4) },
	}
	// notFoundBody holds the immutable 404 response body for an unknown route.
	notFoundBody = []byte(http.StatusText(http.StatusNotFound))
	// methodNotAllowedBody holds the immutable 405 body for a known path with another method.
	methodNotAllowedBody = []byte(http.StatusText(http.StatusMethodNotAllowed))
)

// maxPooledPathParams bounds retained map buckets after unusually deep routes.
const maxPooledPathParams = 8

// recycle clears all per-request state — including the wrapped writer and any
// hijack marker — so the pool never pins a finished request or leaks connection
// ownership into the next one.
func (rw *pooledResponseWriter) recycle() {
	*rw = pooledResponseWriter{}
	responseWriterPool.Put(rw)
}

// releasePathParams empties and recycles a pooled path-parameter map.
func releasePathParams(params map[string]string) {
	if len(params) > maxPooledPathParams {
		return
	}
	clear(params)
	pathParamsPool.Put(params)
}

// serveHTTP owns the pooled response wrapper and the panic boundary. The
// pipeline runs in a separate function so a single normal-return marker also
// distinguishes panic(nil) under GODEBUG=panicnil=1.
func (e *engine) serveHTTP(w http.ResponseWriter, r *http.Request) {
	rw := responseWriterPool.Get().(*pooledResponseWriter)
	// Both New and recycle leave an empty writer. Only install this request's owners.
	rw.w = w
	rw.hijacks = e.hijacks

	// Registered first so it runs last: panic rendering still needs rw.w.
	defer rw.recycle()
	var x *lifecycle.HTTP
	if len(e.httpHooks) != 0 {
		x = serverExchange(r)
		defer e.endExchange(x, rw)
	}
	panicked := true
	defer func() {
		if panicked {
			value := recover()
			if x != nil {
				_, aborted := value.(responseAbort)
				x.Panicked = !aborted
			}
			e.catchRuntimePanic(rw, value)
		}
	}()

	e.serveHTTPPipeline(rw, r, x)
	panicked = false
}

func serverExchange(r *http.Request) *lifecycle.HTTP {
	method := r.Method
	if _, known := methodOf(method); !known {
		method = "_OTHER"
	}
	return &lifecycle.HTTP{Method: method, Started: time.Now(), Context: r.Context(), Header: r.Header}
}

// Run after recovery and automatic response writeback, before recycling rw.
func (e *engine) endExchange(x *lifecycle.HTTP, rw *pooledResponseWriter) {
	x.Status = rw.status()
	x.Bytes = rw.size()
	// net/http reports a successful Write even when HEAD suppresses the body.
	if x.Method == http.MethodHead {
		x.Bytes = 0
	}
	x.EndServer(e.httpHooks)
}

// serveHTTPPipeline performs method checks, routing, body limiting, middleware
// execution and final response writeback.
func (e *engine) serveHTTPPipeline(rw *pooledResponseWriter, r *http.Request, x *lifecycle.HTTP) {
	method, known := methodOf(r.Method)
	if !known {
		// TRACE, CONNECT and custom verbs are not implemented at all, so this is
		// not a routing failure and 405 would be the wrong answer.
		abort(http.StatusNotImplemented, http.StatusText(http.StatusNotImplemented))
	}
	if !queryWithinParameterLimit(r.URL.RawQuery) {
		writeRequestError(&requestClientError{err: errQueryParameterLimit}, e.logger)
		return
	}
	if method == methodOptions && r.RequestURI == asterisk {
		// OPTIONS * asks about the server itself, so Allow advertises every
		// supported method instead of the methods one path can reach. The engine
		// disables net/http's general options handler, which would otherwise answer
		// this request with an empty 200 and no Allow.
		rw.Header().Set(allow, strings.Join(methodNames[:], headerComma))
		rw.WriteHeader(http.StatusNoContent)
		rw.writeHeader()
		return
	}
	rh, pathValues, err := e.matchRequestNode(method, r)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errRequestPathTooManySegments) {
			status = http.StatusRequestURITooLong
		}
		abort(status, http.StatusText(status))
	}

	if pathValues != nil {
		defer releasePathSource(pathValues)
	}

	if rh == nil {
		e.abortUnmatched(rw, method, r.URL.Path)
		return
	}

	if x != nil {
		x.Route = rh.pattern
		x.Begin(e.httpHooks)
		if x.Blocked {
			http.Error(rw, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		r = r.WithContext(x.Context)
	}

	logger := e.logger
	// Apply the body boundary before middleware or raw handlers can read.
	// When only the automatic parser sees the body, it applies the limit once.
	if method.isBodyMethod() && !rh.bindingOnly {
		if err := prepareRequestBody(rw, r); err != nil {
			if isRequestBodyTooLarge(err) {
				closeBodyLimitConnection(r, rw)
			}
			writeRequestError(err, logger)
			return
		}
	}

	c := newContext(rw, r, pathValues, rh, method, logger)
	defer c.recycle()
	defer func() {
		if c.params != nil {
			releasePathParams(c.params)
		}
	}()

	// Set a provisional media type when known before middleware or handler flushes.
	// Error implementations, including interfaces, use text; non-error interface
	// returns are rejected. A pointer to a composite gets the same JSON type as the
	// composite itself, because the runtime type can no longer be applied once a
	// handler has flushed the headers.
	if rh.contentType != empty {
		rw.Header()[contentType] = []string{rh.contentType}
	}

	// Snapshot before middleware can mutate the inbound headers. Async tasks
	// can outlive this request, including Context.recycle and multipart cleanup.
	if e.clientHeaders || e.clientScope {
		var snapshot requestscope.Snapshot
		if e.clientHeaders {
			snapshot.Headers = r.Header.Clone()
		}
		if x != nil {
			snapshot.Trace = x.Trace
		}
		snapshot.RunRequest(c.Context, c.Next)
	} else {
		c.Next()
	}

	// The chain has fully unwound. If the handler produced a result and nothing
	// wrote a response — the handler directly or a post-handler middleware —
	// render the staged body. After serialization, runtime Content-Type replaces only
	// an uncommitted header that is empty or still equals the provisional type;
	// differing explicit types survive. A no-return handler keeps an explicit header
	// or gets the plain-text default when none was supplied.
	//
	// Write through rw, not the raw w: middleware (or the framework) may have
	// already recorded a status via rw.WriteHeader, and that choice must survive.
	// rw.WriteHeader is a no-op once a status is recorded, so the 200 here only
	// applies as a default when nothing set one, and rw.Write flushes the recorded
	// status before the body.
	if c.handled && !c.chainStopped() && !c.skipWriteback && !rw.written() && !rw.hijacked() {
		if !bodyAllowedForStatus(rw.status()) {
			rw.writeHeader()
		} else {
			if rh.t.NumOut() == 0 && rw.Header().Get(contentType) == empty {
				rw.Header().Set(contentType, textPlainCharset)
			}
			if !rw.headed() {
				rw.WriteHeader(http.StatusOK)
			}
			writeResponseBody(logger, rw, c.bytes)
		}
	}
	if !rw.hijacked() {
		rw.writeHeader()
	}
}

// cleanupMultipart releases temporary files from the original parsed request.
// Cleanup is best-effort: the response has already been decided, so removal
// failures cannot change it and are intentionally ignored.
func cleanupMultipart(r *http.Request) {
	if r != nil && r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
}

// abortUnmatched answers a request that matched no route, distinguishing an
// unknown path from a known path with an unsupported method.
func (e *engine) abortUnmatched(rw *pooledResponseWriter, method httpMethod, path string) {
	allowed := e.allowFor(path, method)
	if allowed == empty {
		e.writeAbortBytes(rw, http.StatusNotFound, notFoundBody)
		return
	}

	rw.Header().Set(allow, allowed)

	if method == methodOptions {
		// OPTIONS succeeded, and a 204 must not carry a body, so the recorded
		// status is flushed here instead of going through the panic path.
		rw.WriteHeader(http.StatusNoContent)
		rw.writeHeader()
		return
	}

	e.writeAbortBytes(rw, http.StatusMethodNotAllowed, methodNotAllowedBody)
}

// writeRequestError maps a request failure to a client-safe response. Explicit
// client parse failures retain their useful 400 message, while internal failures
// are logged through logger and hidden behind a fixed 500.
func writeRequestError(err error, logger Logger) {
	if isRequestBodyTooLarge(err) {
		abort(http.StatusRequestEntityTooLarge, http.StatusText(http.StatusRequestEntityTooLarge))
		return
	}
	status, body := requestErrorResponse(err)
	if status == http.StatusInternalServerError && logger != nil {
		logger.Error("request parsing failed", "error", err)
	}
	abort(status, body)
}
