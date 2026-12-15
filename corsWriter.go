// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"io"
	"net/http"
	"sync"
)

// corsResponseWriter restores policy-owned headers at the commit boundary,
// after application middleware had a chance to replace the header map. Each
// request borrows one from corsResponseWriterPool and returns it after every
// serving path; release clears all request-owned references and policy state.
type corsResponseWriter struct {
	// ResponseWriter is the wrapped response destination.
	http.ResponseWriter
	// varyFields contains the policy-owned cache dimensions for this request.
	varyFields []string
	// allowOrigin is the computed origin value for this response.
	allowOrigin string
	// exposeHeaders is the computed response-header exposure list.
	exposeHeaders string
	// allowCredentials records whether credentials may be exposed to the origin.
	allowCredentials bool
	// policySet records whether an allowed-origin policy must be written.
	policySet bool
	// clearPolicy requires removal of application-supplied CORS policy headers.
	clearPolicy bool
	// ensured prevents repeated policy work at later commit boundaries.
	ensured bool
}

// corsResponseWriterPool recycles per-request CORS writer wrappers.
var corsResponseWriterPool = sync.Pool{
	New: func() any { return new(corsResponseWriter) },
}

// acquireCorsResponseWriter obtains a cleared CORS wrapper around w.
func acquireCorsResponseWriter(w http.ResponseWriter) *corsResponseWriter {
	writer := corsResponseWriterPool.Get().(*corsResponseWriter)
	writer.ResponseWriter = w
	return writer
}

// reset releases every request and policy reference held by the wrapper.
func (w *corsResponseWriter) reset() {
	*w = corsResponseWriter{}
}

// releaseCorsResponseWriter resets and returns a CORS wrapper to its pool.
func releaseCorsResponseWriter(w *corsResponseWriter) {
	w.reset()
	corsResponseWriterPool.Put(w)
}

// clearCorsPolicyHeaders only removes canonical keys, matching the public Header contract.
func clearCorsPolicyHeaders(header http.Header) {
	for _, field := range [...]string{
		accessControlAllowOrigin,
		accessControlAllowCredentials,
		accessControlExposeHeaders,
		accessControlAllowMethods,
		accessControlAllowHeaders,
		accessControlMaxAge,
	} {
		header.Del(field)
	}
}

// ensurePolicy applies the computed policy once at the response commit boundary.
func (w *corsResponseWriter) ensurePolicy() {
	if w.ensured {
		return
	}
	for _, field := range w.varyFields {
		ensureVaryHeader(w.Header(), field)
	}
	if w.clearPolicy {
		clearCorsPolicyHeaders(w.Header())
	}
	if w.policySet {
		header := w.Header()
		// A single unchanged canonical value needs no rewrite; duplicates and wrong values do.
		setCorsPolicyHeader(header, accessControlAllowOrigin, w.allowOrigin)
		if w.allowCredentials {
			setCorsPolicyHeader(header, accessControlAllowCredentials, headerTrue)
		} else {
			header.Del(accessControlAllowCredentials)
		}
		if w.exposeHeaders != empty {
			setCorsPolicyHeader(header, accessControlExposeHeaders, w.exposeHeaders)
		} else {
			header.Del(accessControlExposeHeaders)
		}
	}
	w.ensured = true
}

// setCorsPolicyHeader writes value unless the canonical key already holds it once.
func setCorsPolicyHeader(header http.Header, key, value string) {
	if current := header[key]; len(current) == 1 && current[0] == value {
		return
	}
	header.Set(key, value)
}

// WriteHeader applies policy before final and switching-protocol responses.
func (w *corsResponseWriter) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		w.ensurePolicy()
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write applies policy before forwarding a response body write.
func (w *corsResponseWriter) Write(data []byte) (int, error) {
	w.ensurePolicy()
	return w.ResponseWriter.Write(data)
}

// WriteString applies policy before forwarding a string response write.
func (w *corsResponseWriter) WriteString(data string) (int, error) {
	w.ensurePolicy()
	return io.WriteString(w.ResponseWriter, data)
}

// ReadFrom keeps policy enforcement at Write so an empty or failing source cannot commit it early.
func (w *corsResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	return copyResponse(struct{ io.Writer }{w}, src)
}

// supportsFlush delegates streaming capability discovery to the wrapped writer.
func (w *corsResponseWriter) supportsFlush() bool {
	return supportsFlush(w.ResponseWriter)
}

// FlushError applies policy before flushing the wrapped writer.
func (w *corsResponseWriter) FlushError() error {
	w.ensurePolicy()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap exposes the wrapped writer to http.ResponseController.
func (w *corsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
