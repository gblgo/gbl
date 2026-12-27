// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sync"
)

// HandlerFunc is middleware; omitting Next does not stop the chain. Use an Abort method to stop it.
type HandlerFunc func(c *Context)

const (
	// far beyond any real chain length, so setting the cursor here ends
	// every in-flight Next loop at once
	abortIndex = math.MaxInt / 2
	// fixed 500 body written when encoding the handler result fails
	responseSerializationFailed = "response serialization failed"
)

// routeEndpoint is the terminal link appended to every route chain. It is a
// shared, stateless function because the concrete handler is read from the
// per-request Context rather than captured here.
var routeEndpoint HandlerFunc = func(c *Context) { c.invokeHandler() }

// Context is the single handle threaded through the middleware chain and, when a
// handler declares it, injected as a parameter. It carries the request, the
// response writer, the matched route path parameters and a key/value bag that
// middleware use to hand data to later links and to the handler.
//
// A Context is pooled. It must not be retained past the request that produced
// it, exactly like the response writer it holds. Use it from the request
// goroutine only. SSEWriter.Send may run concurrently; Size and IsWritten
// synchronize with stream writes, including automatic heartbeats.
type Context struct {
	// this route merged chain, including the terminal endpoint
	handlers []HandlerFunc
	// serialized handler result
	bytes []byte
	// handler first return, boxed lazily by Result
	ret reflect.Value
	// per-request by-name binding sources; primed in injectedParameters
	src nameSources
	// singleParam avoids a separate pool checkout for one-argument handlers.
	singleParam [1]reflect.Value
	// jsonReader bounds automatic JSON reads without wrapping Request.Body.
	// It is never exposed to handlers and is detached on recycle.
	jsonReader io.LimitedReader

	// writer is the framework pooled response sink. It stays unexported:
	// handlers own the response by declaring an http.ResponseWriter parameter,
	// and it must never be stored beyond the request.
	writer responseWriter
	// writerViews holds capability-aware views acquired for writer parameters.
	writerViews []http.ResponseWriter
	// memoized boxed ret, filled only once Result is called
	result any
	// engine log sink, so middleware logging honors SetLogger
	logger Logger

	// request is the framework-owned inbound request. It is never exposed as a
	// mutable *http.Request; handlers use the focused accessors below.
	request *http.Request
	// query caches the complete URL query for repeated Query/QueryValues calls.
	query url.Values
	// queryForm owns the pooled storage backing query.
	queryForm *pooledForm
	// queryLoaded records whether query parsing was attempted, including an empty result.
	queryLoaded bool
	// index is the cursor into handlers; abortIndex marks the chain stopped.
	index int
	// pathValues holds matched dynamic segments in compiled parameter order.
	pathValues *pathValueSource
	// params is the lazy PathParam lookup map for larger routes.
	params map[string]string
	// rh is the immutable-matched route handler
	rh *routeHandler
	// keys stores middleware request-scoped values
	keys map[string]any
	// pooled buffer for handler result serialization, released after Write
	responseBuf *bytes.Buffer
	// form owns request-scoped binding values until the request fully unwinds.
	form *pooledForm
	// sse is non-nil while an SSE handler is binding or running.
	sse *sseWriter
	// bodyRecorder owns the lazy replay state until the request fully unwinds.
	bodyRecorder *recordedRequestBody

	// method is the normalized HTTP method used for routing and body policy.
	method httpMethod
	// the handler actually ran
	handled bool
	// SSE routes own their response and skip automatic return-value writeback.
	skipWriteback bool
	// bodyParsed prevents installing replay after terminal parameter parsing.
	bodyParsed bool
}

// maxPooledContextKeys bounds retained map capacity after unusually large requests.
const maxPooledContextKeys = 64

// maxPooledWriterViews bounds the writer-view slice retained by a pooled Context.
const maxPooledWriterViews = 8

// contextPool recycles Context objects across requests.
var contextPool = sync.Pool{
	New: func() any { return &Context{} },
}

// newContext fetches a Context primed for one request. handlers already holds
// the merged chain with the endpoint appended, so the caller only runs Next.
func newContext(w *pooledResponseWriter,
	r *http.Request,
	pathValues *pathValueSource,
	rh *routeHandler,
	method httpMethod,
	logger Logger,
) *Context {
	c := contextPool.Get().(*Context)
	// recycle clears every field before pooling, and New returns a zero Context.
	c.writer = w
	c.request = r
	c.handlers = rh.handlers
	c.index = -1
	c.pathValues = pathValues
	c.rh = rh
	c.method = method
	c.logger = logger
	return c
}

// recycle clears every reference the Context holds before it returns to the
// pool, so a pooled Context never pins a finished request writer, body or
// middleware-set values.
func (c *Context) recycle() {
	cleanupMultipart(c.request)
	// Return ordinary keys maps to the pool; drop unusually large buckets.
	if c.keys != nil {
		keyCount := len(c.keys)
		clear(c.keys)
		if keyCount <= maxPooledContextKeys {
			keysPool.Put(c.keys)
		}
	}
	// A panic between staging the result and the pipeline write would
	// otherwise drop the pooled buffer instead of recycling it.
	if c.responseBuf != nil {
		releaseResponseBuffer(c.responseBuf)
	}
	if c.form != nil {
		releasePooledForm(c.form)
	}
	if c.queryForm != nil {
		releasePooledForm(c.queryForm)
	}
	for _, view := range c.writerViews {
		releasePublicResponseWriter(view)
	}
	clear(c.writerViews)
	if cap(c.writerViews) > maxPooledWriterViews {
		c.writerViews = nil
	} else {
		c.writerViews = c.writerViews[:0]
	}
	if c.bodyRecorder != nil {
		// The recorder's prefix storage is cleared and pooled here, so detach every
		// body shape still holding it: the prepared wrapper records through it, and
		// a terminal-parse replay hands its bytes out directly. A replay that kept
		// the prefix would later read cleared or already-reused bytes.
		if c.request != nil {
			switch body := c.request.Body.(type) {
			case *preparedRequestBody:
				if body.recorded == c.bodyRecorder {
					body.ReadCloser = c.bodyRecorder.ReadCloser
					body.recorded = nil
				}
			case *recordedBodyReplay:
				body.prefix = nil
				body.offset = 0
			}
		}
		releaseRecordedRequestBody(c.bodyRecorder)
	}
	writerViews := c.writerViews
	*c = Context{}
	c.writerViews = writerViews
	contextPool.Put(c)
}

// Next runs the remaining chain before returning. Omitting Next lets the chain
// continue after the middleware returns. Abort unwinds the chain, skipping
// ordinary code after Next but running deferred functions.
func (c *Context) Next() {
	c.index++
	for c.index < len(c.handlers) {
		c.handlers[c.index](c)
		c.index++
	}
}

// stopChain moves the cursor beyond every remaining middleware link.
func (c *Context) stopChain() {
	c.index = abortIndex
}

// chainStopped reports whether the middleware chain was aborted.
func (c *Context) chainStopped() bool { return c.index >= abortIndex }

// terminateResponse stops the chain and unwinds with a framework response abort.
func (c *Context) terminateResponse(status int) {
	c.stopChain()
	panic(responseAbort{status: status})
}

// IsWritten reports whether Write has been called, including a zero-length write,
// letting post-handler middleware decide whether to override the default rendering.
func (c *Context) IsWritten() bool {
	if c.sse != nil {
		c.sse.mu.Lock()
		defer c.sse.mu.Unlock()
	}
	return c.writer.written()
}

// StatusCode reports the status that will be, or was, sent for this response:
// the recorded one once anything has set it, otherwise net/http 200 default.
// Because the staged body is committed only after the whole chain unwinds (even
// when a handler flushes its headers earlier), this prediction lets an access-log
// or metrics middleware read the effective status from c.Next() return point.
func (c *Context) StatusCode() int { return c.writer.status() }

// Size reports the logical response size: bytes already written or, while the
// staged result is pending, its length. HEAD can report a non-zero logical size
// even though net/http suppresses the body on the wire.
func (c *Context) Size() int {
	if c.sse != nil {
		c.sse.mu.Lock()
		defer c.sse.mu.Unlock()
	}
	if n := c.writer.size(); n > 0 {
		return n
	}
	if c.writer.written() || c.writer.hijacked() || !bodyAllowedForStatus(c.writer.status()) {
		return 0
	}
	if c.handled {
		return len(c.bytes)
	}
	return 0
}

// PathParam returns a matched path parameter by name. It is meant for middleware,
// which has no automatic binding; a business handler should bind path parameters
// by naming its arguments instead.
func (c *Context) PathParam(name string) string {
	if c.pathValues == nil || len(c.pathValues.params) == 0 {
		return empty
	}
	if c.params == nil {
		// Small routes avoid building a map; larger routes retain cached repeated lookups.
		if len(c.pathValues.params) <= 4 {
			src := nameSources{path: c.pathValues}
			value, _ := src.pathGet(name)
			return value
		}
		c.params = pathParamsPool.Get().(map[string]string)
		for i, param := range c.pathValues.params {
			c.params[param] = c.pathValues.values[i]
		}
	}
	value, _ := lookupString(c.params, name)
	return value
}

// Method returns the normalized HTTP method used to match the route.
func (c *Context) Method() string { return methodNames[c.method] }

// Path returns the normalized request path.
func (c *Context) Path() string { return c.request.URL.Path }

// RoutePattern returns the compiled route template without parameter values.
func (c *Context) RoutePattern() string { return c.rh.pattern }

// RequestURI returns the original request target.
func (c *Context) RequestURI() string { return c.request.RequestURI }

// Host returns the request Host header value.
func (c *Context) Host() string { return c.request.Host }

// RemoteAddr returns the client network address.
func (c *Context) RemoteAddr() string { return c.request.RemoteAddr }

// Header returns the first request header value for name.
func (c *Context) Header(name string) string { return c.request.Header.Get(name) }

// HeaderValues returns a copy of all request header values for name.
func (c *Context) HeaderValues(name string) []string {
	return slices.Clone(c.request.Header.Values(name))
}

// Cookie returns the named request cookie.
func (c *Context) Cookie(name string) (string, bool) {
	cookie, err := c.request.Cookie(name)
	if err != nil {
		return empty, false
	}
	return cookie.Value, true
}

// Query tolerantly returns the first query value; JSON binding skips strict query/form parsing.
func (c *Context) Query(name string) string { return c.queryValues().Get(name) }

// QueryValues tolerantly returns a copy of all URL query values for name.
func (c *Context) QueryValues(name string) []string {
	return slices.Clone(c.queryValues()[name])
}

// queryValues parses the complete query once into pooled form storage and caches it.
func (c *Context) queryValues() url.Values {
	if !c.queryLoaded {
		raw := c.request.URL.RawQuery
		if raw != empty && queryWithinParameterLimit(raw) {
			form := acquirePooledForm(0)
			form.parseAllQuery(raw)
			c.queryForm = form
			c.query = form.values
		}
		c.queryLoaded = true
	}
	return c.query
}

// FormValue returns the first parsed body value, falling back to the query.
// It does not trigger body parsing. Before binding, only the query is available.
func (c *Context) FormValue(name string) string {
	if c.form != nil && c.form.bodyOnly {
		return c.form.values.Get(name)
	}
	if c.request.Form != nil {
		return c.request.Form.Get(name)
	}
	return c.Query(name)
}

// PostFormValue returns the first parsed body value, or an empty string
// when the framework did not parse the form or the field is absent.
func (c *Context) PostFormValue(name string) string {
	if c.form != nil && c.form.bodyOnly {
		return c.form.values.Get(name)
	}
	return c.request.PostForm.Get(name)
}

// ContentType returns the request Content-Type header.
func (c *Context) ContentType() string { return c.Header(contentType) }

// ContentLength returns the request body size, or -1 when unknown.
func (c *Context) ContentLength() int64 { return c.request.ContentLength }

// Body returns the bounded request body stream. It must not outlive the request.
// On POST/PUT/PATCH parameter-parsing routes, reads before terminal parsing are
// recorded within the body limit and replayed before the remaining stream. Raw
// routes keep the original streaming path and pay no recording cost. After
// automatic parsing (JSON, form, multipart), the stream is typically exhausted;
// closing it early releases the underlying connection but does not affect
// already-parsed parameters.
func (c *Context) Body() io.ReadCloser {
	wrapRequestBody(c.writer, c.request, requestBodyLimit())
	if c.rh != nil && c.rh.plan.needsParse && !c.bodyParsed && c.method.isBodyMethod() {
		if prepared, ok := c.request.Body.(*preparedRequestBody); ok {
			if prepared.recorded == nil {
				prepared.recorded = acquireRecordedRequestBody(prepared.ReadCloser)
				prepared.ReadCloser = prepared.recorded
			}
			c.bodyRecorder = prepared.recorded
		}
	}
	return c.request.Body
}

// Context returns the request cancellation and deadline context.
func (c *Context) Context() context.Context { return c.request.Context() }

// WithContext replaces the request context for downstream middleware and
// handlers. Derive ctx from c.Context() to retain cancellation and tracing.
func (c *Context) WithContext(ctx context.Context) { c.request = c.request.WithContext(ctx) }

// keysPool recycles map[string]any instances used by Context.Set/Get.
var keysPool = sync.Pool{
	New: func() any { return make(map[string]any, 4) },
}

// Set stores a value under key for later links and the handler.
func (c *Context) Set(key string, value any) {
	if c.keys == nil {
		c.keys = keysPool.Get().(map[string]any)
	}
	c.keys[key] = value
}

// Get returns a value set earlier, typed by the caller: the type argument
// asserts the stored value, and a miss (absent key or different type) yields
// T zero value and false, so the caller decides how to handle it. Get[any]
// reads the value without asserting. For a stored nil, only an empty interface
// reports its zero value and true; concrete and non-empty interface types miss.
// Typed-nil values retain their dynamic type and remain retrievable. For the
// value alone, see Value.
func (c *Context) Get[T any](key string) (T, bool) {
	var zero T
	if c == nil {
		return zero, false
	}
	stored, ok := c.keys[key]
	if !ok {
		return zero, false
	}
	storedType := reflect.TypeFor[T]()
	if stored == nil && storedType.Kind() == reflect.Interface && storedType.NumMethod() == 0 {
		return zero, true
	}
	typed, ok := stored.(T)
	return typed, ok
}

// Value is Get ignoring the miss: it returns only the typed value, the zero
// value of T when the key is absent or holds a different type.
func (c *Context) Value[T any](key string) T {
	value, _ := c.Get[T](key)
	return value
}

// Result returns the matched handler boxed return value, or nil when the
// handler produced none. The value is boxed on the first call and memoized, so a
// request whose middleware never reads Result pays no interface allocation. It
// is valid only after c.Next() has run the handler.
func (c *Context) Result() any {
	if c.result == nil && c.ret.IsValid() {
		c.result = c.ret.Interface()
	}
	return c.result
}

// commitPendingResponse preserves a status recorded before an abort without
// allowing the abort to replace it.
func (c *Context) commitPendingResponse() {
	if c.writer.headed() && !c.writer.flushed() && !c.writer.written() && !c.writer.hijacked() {
		c.writer.writeHeader()
	}
}

// validateFinalAbortStatus rejects informational and out-of-range statuses before
// an abort can serialize or commit a response.
func validateFinalAbortStatus(status int) {
	if status < http.StatusOK || status > 999 {
		panic("gbl: abort status must be a final HTTP status between 200 and 999")
	}
}

// AbortWithStatusString writes a plain-text response and terminates the current
// chain, including upstream post-Next code. Deferred functions still run.
// The status and body apply only while no response status has been recorded yet.
// Once a handler or middleware has recorded a status, written a body, flushed or
// hijacked, this call keeps that response, discards both arguments and only
// terminates the chain.
func (c *Context) AbortWithStatusString(status int, body string) {
	if c.writer.headed() || c.writer.flushed() || c.writer.written() || c.writer.hijacked() {
		c.commitPendingResponse()
		c.terminateResponse(c.writer.status())
		return
	}
	validateFinalAbortStatus(status)
	resetRepresentationHeadersForStatus(c.writer.Header(), status)
	c.writer.Header().Set(contentType, textPlainCharset)
	c.writer.WriteHeader(status)
	c.writer.writeHeader()
	if bodyAllowedForStatus(status) {
		writeResponseBody(c.logger, c.writer, []byte(body))
	}
	c.terminateResponse(status)
}

// AbortWithStatusJSON writes a JSON response and terminates the current chain,
// including upstream post-Next code. Deferred functions still run. A marshaling
// failure is a server-side fault, so it aborts with a generic 500 rather than
// echoing detail. The status and body apply only while no response status has
// been recorded yet. Once a handler or middleware has recorded a status, written
// a body, flushed or hijacked, this call keeps that response, discards both
// arguments and only terminates the chain.
func (c *Context) AbortWithStatusJSON(status int, body any) {
	if c.writer.headed() || c.writer.flushed() || c.writer.written() || c.writer.hijacked() {
		c.commitPendingResponse()
		c.terminateResponse(c.writer.status())
		return
	}
	validateFinalAbortStatus(status)
	resetRepresentationHeadersForStatus(c.writer.Header(), status)
	if !bodyAllowedForStatus(status) {
		c.writer.Header().Set(contentType, applicationJsonCharset)
		c.writer.WriteHeader(status)
		c.writer.writeHeader()
		c.terminateResponse(status)
		return
	}
	data, err := json.Marshal(body)
	if err != nil {
		c.stopChain()
		abortResponseSerialization(c.logger, err)
		return
	}
	c.writer.Header().Set(contentType, applicationJsonCharset)
	c.writer.WriteHeader(status)
	c.writer.writeHeader()
	writeResponseBody(c.logger, c.writer, data)
	c.terminateResponse(status)
}

// Use appends middleware for matched routes in registration order, before Run.
// A normal return continues the chain. Call Next to run code after the handler,
// or AbortWithStatusString / AbortWithStatusJSON to terminate the request.
func Use(middleware ...HandlerFunc) { defaultEngine.use(middleware...) }

// appendMiddleware validates a complete batch before appending any of it.
func appendMiddleware(dst, middleware []HandlerFunc) ([]HandlerFunc, bool) {
	for _, mw := range middleware {
		if mw == nil {
			return dst, false
		}
	}
	return append(dst, middleware...), true
}

// use appends middleware that run for every route on this engine. The engine
// runs its middleware outermost, before any route-specific handlers. Register
// all middleware before Run; calling Use after Run is claimed panics, because
// route chains are no longer editable. The whole batch is validated before
// append, so a nil middleware leaves the chain unchanged and aborts startup
// outside the assembly lock.
func (e *engine) use(middleware ...HandlerFunc) {
	unlock := e.assertAssembling("Use")
	updated, ok := appendMiddleware(e.middlewares, middleware)
	e.middlewares = updated
	unlock()
	if !ok {
		e.failStartup("gbl: Use middleware must not be nil")
	}
}
