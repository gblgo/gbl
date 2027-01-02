// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
)

// directHandler is selected once, after the route has passed the same signature
// checks as reflective handlers. These signatures need no business binding.
// SSE setup, HEAD handling and response ownership stay in the common pipeline.
func directHandler(fn any) HandlerFunc {
	switch f := fn.(type) {
	case func():
		return func(*Context) { f() }
	case func() string:
		return func(c *Context) { c.stageHandlerResult(reflect.ValueOf(f())) }
	case func() []byte:
		return func(c *Context) { c.stageHandlerResult(reflect.ValueOf(f())) }
	case func(*Context):
		return f
	case HandlerFunc:
		return f
	case func(*Context) string:
		return func(c *Context) { c.stageHandlerResult(reflect.ValueOf(f(c))) }
	case func(*Context) []byte:
		return func(c *Context) { c.stageHandlerResult(reflect.ValueOf(f(c))) }
	case func(http.ResponseWriter):
		return func(c *Context) { f(c.publicWriter(0)) }
	case func(SSEWriter):
		return func(c *Context) { f(c.sse) }
	default:
		return nil
	}
}

// boundHandler specializes common scalar routes at registration. The exact
// function type guarantees argument kinds. Named types, user-defined structs
// and interface results keep the general reflection path.
func boundHandler(fn any) func([]reflect.Value) reflect.Value {
	switch f := fn.(type) {
	case func(int) string:
		return func(in []reflect.Value) reflect.Value { return reflect.ValueOf(f(int(in[0].Int()))) }
	case func(int64) string:
		return func(in []reflect.Value) reflect.Value { return reflect.ValueOf(f(in[0].Int())) }
	case func(string) string:
		return func(in []reflect.Value) reflect.Value { return reflect.ValueOf(f(in[0].String())) }
	case func(int) int:
		return func(in []reflect.Value) reflect.Value { return reflect.ValueOf(f(int(in[0].Int()))) }
	case func(int, string) string:
		return func(in []reflect.Value) reflect.Value { return reflect.ValueOf(f(int(in[0].Int()), in[1].String())) }
	default:
		return nil
	}
}

// publicWriter retains each view until all upstream middleware has returned.
func (c *Context) publicWriter(required writerCapability) http.ResponseWriter {
	view := c.writer.(*pooledResponseWriter).acquirePublicResponseWriter(required)
	c.writerViews = append(c.writerViews, view)
	return view
}

// invokeHandler parses, binds and validates arguments before calling the handler.
// Small query structs bypass form storage. A bare JSON body with no middleware
// or injectable arguments uses the bounded reader owned by this Context.
// All paths stage results until middleware has unwound and inspected Result.
func (c *Context) invokeHandler() {
	rh := c.rh
	var stopHeartbeat func()

	if rh.plan.hasSSE {
		c.skipWriteback = true
		sw := newSSEWriter(c.writer, c.request, rh.writeTimeout, c.logger, rh.streamCtx)
		c.sse = sw
		defer func() {
			if stopHeartbeat != nil {
				sw.cancel(nil)
				stopHeartbeat()
			}
			sw.complete()
		}()
	}

	var (
		form    *pooledForm
		files   filesMap
		bodyBuf *bytes.Buffer
		isJSON  bool
		err     error
	)
	if rh.plan.needsParse && rh.plan.queryFields == nil {
		c.bodyParsed = true
		if rh.bindingOnly && c.request.Header.Get(contentType) == applicationJson {
			bodyBuf, err = c.readBoundedJSON()
			isJSON = bodyBuf != nil
		} else {
			form, files, bodyBuf, isJSON, err = parseRequestParameters(
				c.writer, c.request, c.method, rh.plan.queryKeys,
			)
		}
		c.form = form
		if err != nil {
			if isRequestBodyTooLarge(err) {
				closeBodyLimitConnection(c.request, c.writer)
			}
			writeRequestError(err, c.logger)
			return
		}
	}

	// The pooled body buffer is needed only while binding; every binder copies the
	// values it decodes out of it, so releasing it before the handler runs is safe.
	// A custom UnmarshalJSON or encoding.TextUnmarshaler receives a slice that
	// aliases the buffer, so it must copy what it retains.
	var body []byte
	if bodyBuf != nil {
		body = bodyBuf.Bytes()
		defer func() {
			if bodyBuf != nil {
				releaseBodyBuffer(bodyBuf)
			}
		}()
	}

	var in []reflect.Value
	if rh.direct == nil && rh.t.NumIn() > 0 {
		if rh.t.NumIn() == 1 {
			in = c.singleParam[:]
		} else {
			var paramsBuf *[]reflect.Value
			paramsBuf, in = acquireParams(rh.t.NumIn())
			defer releaseParams(paramsBuf, in)
		}
		c.bindHandlerArguments(in, form, files, body, isJSON)
	}

	if bodyBuf != nil {
		releaseBodyBuffer(bodyBuf)
		bodyBuf = nil
	}

	if rh.plan.hasSSE {
		if c.method == methodHead {
			c.sse.setHeaders()
			c.writer.WriteHeader(http.StatusOK)
			c.writer.writeHeader()
			c.handled = true
			return
		}
		stopHeartbeat, err = c.startSSE()
		if err != nil {
			c.logger.Error("SSE startup failed", "error", err)
			if c.writer.flushed() {
				return
			}
			abort(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError))
		}
		if stopHeartbeat == nil {
			return
		}
	}

	if rh.direct != nil {
		rh.direct(c)
		c.handled = true
		return
	}
	if rh.bound != nil {
		c.stageHandlerResult(rh.bound(in))
		return
	}
	out := rh.v.Call(in)
	if len(out) > 0 {
		c.stageHandlerResult(out[0])
	} else {
		c.handled = true
	}
}

// bindHandlerArguments runs before the body buffer is returned to the
// pool. All cleanup remains owned by invokeHandler, including during abort.
func (c *Context) bindHandlerArguments(in []reflect.Value, form *pooledForm, files filesMap, body []byte, isJSON bool) {
	rh := c.rh
	var err error
	if rh.plan.queryFields != nil {
		c.bodyParsed = true
		in[0], err = c.bindQueryStruct()
	} else {
		err = injectedParameters(c, form.urlValues(), files, body, isJSON, in)
	}
	if err != nil {
		// Binding errors are assembled from reflection internals (parameter
		// names, Go type strings, numeric parsing detail), so only a generic 400 is
		// returned and the detail stays in the server log.
		c.logger.Error("request binding failed", "error", err)
		abort(http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}
	// Business values that opt into Validatable are checked before the
	// handler runs. The message is authored by the application developer, so
	// it is echoed as the 400 body: whoever wrote it owns what it discloses.
	if vErr := validateBusiness(in, rh.plan.validatableTargets); vErr != nil {
		c.logger.Error("request validation failed", "error", vErr)
		abort(http.StatusBadRequest, vErr.Error())
		return
	}
}

// abortResponseSerialization logs the conversion error and emits the fixed 500 response.
func abortResponseSerialization(logger Logger, err error) {
	logger.Error("response serialization failed", "error", err)
	abort(http.StatusInternalServerError, responseSerializationFailed)
}

// stageHandlerResult retains the raw return and serializes it only for pending writeback.
func (c *Context) stageHandlerResult(result reflect.Value) {
	// Retain the raw return; Result boxes it only if a middleware asks.
	c.ret = result
	// A body write owns the response, so return-value serializers and their side effects are skipped;
	// a header-only Flush still permits return-value writeback.
	if c.writer.hijacked() || c.writer.written() || !bodyAllowedForStatus(c.writer.status()) {
		c.writer.writeHeader()
		c.handled = true
		return
	}
	buf := responseBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	c.responseBuf = buf
	mediaType, convertErr := convertToBuffer(buf, result)
	if convertErr != nil {
		releaseResponseBuffer(buf)
		c.responseBuf = nil
		// Serialization failures are server side: only the fixed text leaks.
		abortResponseSerialization(c.logger, convertErr)
		return
	}
	// The startup type is provisional; an explicit handler or middleware value wins.
	header := c.writer.Header()
	var currentContentType string
	if values := header[contentType]; len(values) != 0 {
		currentContentType = values[0]
	}
	if !c.writer.flushed() && !c.writer.hijacked() &&
		currentContentType != mediaType && (currentContentType == empty || currentContentType == c.rh.contentType) {
		header[contentType] = []string{mediaType}
	}
	c.bytes = buf.Bytes()
	c.handled = true
}

// startSSE commits the stream and starts its heartbeat after binding succeeds.
// A stream canceled before its first write is a normal exit; the caller skips the
// business handler and deferred completion still runs.
func (c *Context) startSSE() (func(), error) {
	if err := c.sse.start(); err != nil {
		if cause := context.Cause(c.sse.ctx); cause != nil && errors.Is(err, cause) {
			return nil, nil
		}
		return nil, c.sse.fail(err)
	}
	return c.sse.startHeartbeat(), nil
}
