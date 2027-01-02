// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// httpMethod is the internal enum of supported HTTP verbs, indexed against
// methodNames and the per-method route trees. Its values are unexported, and it
// never appears in a public signature — callers always speak in plain strings.
type httpMethod uint8

// Constants used only by this file: the wire spelling of each method, shared
// between the names table and methodOf switch so a new verb is written once.
const (
	// nameMethodGet is the wire spelling of GET shared by methodNames and methodOf.
	nameMethodGet = "GET"
	// nameMethodHead is the wire spelling of HEAD.
	nameMethodHead = "HEAD"
	// nameMethodPost is the wire spelling of POST.
	nameMethodPost = "POST"
	// nameMethodPut is the wire spelling of PUT.
	nameMethodPut = "PUT"
	// nameMethodPatch is the wire spelling of PATCH.
	nameMethodPatch = "PATCH"
	// nameMethodDelete is the wire spelling of DELETE.
	nameMethodDelete = "DELETE"
	// nameMethodOptions is the wire spelling of OPTIONS.
	nameMethodOptions = "OPTIONS"
)

// methodNames holds the wire spelling of every supported method, indexed by
// httpMethod.
var methodNames = [methodCount]string{
	methodGet:     nameMethodGet,
	methodHead:    nameMethodHead,
	methodPost:    nameMethodPost,
	methodPut:     nameMethodPut,
	methodPatch:   nameMethodPatch,
	methodDelete:  nameMethodDelete,
	methodOptions: nameMethodOptions,
}

// methodOf resolves an HTTP method name, reporting false when GBL does not
// implement that verb at all. HTTP methods are case-sensitive tokens, so only
// their exact wire spelling is accepted.
func methodOf(name string) (httpMethod, bool) {
	switch len(name) {
	case len(nameMethodGet):
		if equalMethodName(name, nameMethodGet) {
			return methodGet, true
		}
		if equalMethodName(name, nameMethodPut) {
			return methodPut, true
		}
	case len(nameMethodHead):
		if equalMethodName(name, nameMethodHead) {
			return methodHead, true
		}
		if equalMethodName(name, nameMethodPost) {
			return methodPost, true
		}
	case len(nameMethodPatch):
		if equalMethodName(name, nameMethodPatch) {
			return methodPatch, true
		}
	case len(nameMethodDelete):
		if equalMethodName(name, nameMethodDelete) {
			return methodDelete, true
		}
	case len(nameMethodOptions):
		if equalMethodName(name, nameMethodOptions) {
			return methodOptions, true
		}
	}
	return 0, false
}

// equalMethodName compares the case-sensitive HTTP method token without allocating.
func equalMethodName(name, upper string) bool {
	return name == upper
}

// isBodyMethod enables POST, PUT and PATCH binding; other verbs can use Context.Body.
func (m httpMethod) isBodyMethod() bool {
	return m == methodPost || m == methodPut || m == methodPatch
}

// routeHandler retains the compiled handler, generated names and immutable request chain.
type routeHandler struct {
	pattern string
	// v is the reflected handler function.
	v reflect.Value
	// direct invokes common signatures without constructing reflection arguments.
	direct HandlerFunc
	// bound calls a supported business signature only after binding and validation.
	bound func([]reflect.Value) reflect.Value
	// bindingOnly means no middleware or injected collaborator can read the
	// body outside the automatic parser, so it can enforce the limit itself.
	bindingOnly bool
	// paramNames is parallel to the handler parameter list.
	paramNames []string
	// pathParams lists names in capture order, local to this terminal route.
	pathParams []string
	// handlers shares the global middleware chain followed by routeEndpoint.
	handlers []HandlerFunc

	// plan holds request keys and route-specific query or JSON decoders.
	// Route generation finishes all mutations before the handler is published.
	plan bindPlan

	// contentType is the provisional media type derived from the return type.
	contentType string
	// t is the reflected handler function type.
	t reflect.Type
	// streamCtx carries the engine lifetime used to cancel SSE streams during
	// shutdown.
	streamCtx context.Context
	// writeTimeout is the server write timeout used by SSE deadline renewal.
	writeTimeout time.Duration
	// jsonPaths overlays path values on decoded arguments, indexed by input position.
	jsonPaths []*jsonPathPlan
}

// dealPath splits path into per-segment metadata and a normalized route path.
//
// Grammar: a path consists of slash-separated segments. A segment is either a
// literal or a variable written as :name or {name}; both forms bind identically.
// A marker only counts at the head of a segment, so a colon after the first
// character is an ordinary literal: /v1:beta is a static segment. A leading
// colon appears exactly once and the name must be a non-keyword Go identifier;
// braces must wrap the whole segment as one pair. Variable names must be unique
// within the path: one name identifies one position. Paths exceeding
// maxRoutePathSegments are rejected before full allocation. Any violation aborts
// startup; the reason is logged through the engine before the panic, so a bad
// registration stays explainable after deploy.
func (e *engine) dealPath(path string) ([]segmentMeta, string) {
	parts, err := parseRoutePath(path)
	if err != nil {
		e.failStartup("when registering a route, " + err.Error())
	}
	segmentMetas := make([]segmentMeta, 0, len(parts))
	for _, part := range parts {
		name := routeParam(part)
		segmentMetas = append(segmentMetas, segmentMeta{segment: part, paramName: name, isVar: name != ""})
	}
	return segmentMetas, slash + strings.Join(parts, slash)
}

// generateRoute validates generated metadata and publishes immutable routes once at startup.
func (e *engine) generateRoute() {
	chain := e.freezeRouteChain()
	for _, meta := range e.routeMetaSlice {
		segmentMetas, path := e.dealPath(meta.path)
		method := meta.method
		methodName := methodNames[method]
		handler := e.compileRouteHandler(meta, method, methodName, segmentMetas)
		handler.pattern = path
		handler.handlers = chain
		handler.bindingOnly = method.isBodyMethod() && len(chain) == 1 &&
			handler.plan.needsParse && len(handler.plan.businessIndexes) == handler.t.NumIn()
		e.insertCompiledRoute(method, methodName, path, segmentMetas, handler)
		depth := len(segmentMetas)
		if depth >= len(e.methodsByDepth) {
			e.methodsByDepth = append(e.methodsByDepth, make([]uint8, depth+1-len(e.methodsByDepth))...)
		}
		e.methodsByDepth[depth] |= 1 << method
	}
	e.routeMetaSlice = nil
}

// compileRouteHandler validates one registration, derives its response media
// type, and constructs its reusable handler and binding plan.
func (e *engine) compileRouteHandler(
	meta *routeMeta, method httpMethod, methodName string, segmentMetas []segmentMeta,
) *routeHandler {
	v := reflect.ValueOf(meta.fn)
	t := e.validateRouteSignature(v, methodName, meta.path)
	if len(meta.paramNames) != t.NumIn() {
		e.failStartup(fmt.Errorf("gbl: generated parameter count does not match %s %s", methodName, meta.path))
	}
	handler := &routeHandler{
		contentType:  e.routeContentType(t, methodName, meta.path),
		v:            v,
		t:            t,
		paramNames:   meta.paramNames,
		streamCtx:    e.streamCtx,
		writeTimeout: e.cfg.WriteTimeout,
	}
	e.compileRouteBinding(handler, method, methodName, meta.path, segmentMetas)
	handler.direct = directHandler(meta.fn)
	if handler.direct == nil {
		handler.bound = boundHandler(meta.fn)
	}
	return handler
}

// validateRouteSignature checks the runtime types of a CLI-selected package function.
func (e *engine) validateRouteSignature(v reflect.Value, methodName, path string) reflect.Type {
	if !v.IsValid() || v.Kind() != reflect.Func || v.IsNil() {
		e.failStartup(fmt.Errorf("invalid route handler: %s %s, the method is illegal", methodName, path))
	}
	t := v.Type()
	if t.NumOut() > 1 {
		e.failStartup(fmt.Errorf("route handler must have at most one return value: %s", path))
	}
	if t.IsVariadic() {
		e.failStartup("variadic handlers are not supported")
	}
	return t
}

// routeContentType validates return types and derives their provisional response media type.
func (e *engine) routeContentType(
	t reflect.Type, methodName, path string,
) string {
	if t.NumOut() == 0 {
		return empty
	}
	// Pointer chains are allowed, but recursive or excessive-depth types are rejected before error checks.
	out, ok := derefType(t.Out(0))
	if !ok {
		e.failStartup(fmt.Sprintf(
			"recursive pointer return type for %s %s: %s",
			methodName, path, t.Out(0),
		))
	}
	// Interfaces and concrete types implementing error are allowed for plain-text Error message rendering.
	for responseType := t.Out(0); ; responseType = responseType.Elem() {
		if responseType.Implements(responseErrorType) {
			return textPlainCharset
		}
		if responseType.Kind() != reflect.Pointer {
			break
		}
	}
	// A pointer to a composite may still be nil at runtime, which serializes as an
	// empty plain-text body; the runtime media type overrides this provisional
	// value while headers are replaceable. Leaving it unset instead would send a
	// staged JSON body with no Content-Type at all once a handler flushed early.
	// Composite returns are accepted by kind; their contents and JSON validity are checked at runtime.
	switch out.Kind() {
	case reflect.Struct, reflect.Map, reflect.Array:
		return applicationJsonCharset
	case reflect.Slice:
		if out.Elem().Kind() == reflect.Uint8 {
			return textPlainCharset
		}
		return applicationJsonCharset
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return textPlainCharset
	default:
		// Without an error implementation, reject any, other interfaces, channels, functions, and unsafe.Pointer, even via pointers.
		e.failStartup(fmt.Sprintf("unsupported handler return type for %s %s: %s", methodName, path, t.Out(0)))
		return empty
	}
}

// compileRouteBinding builds the parameter plan and validates writer and SSE constraints.
func (e *engine) compileRouteBinding(
	handler *routeHandler, method httpMethod, methodName, path string, segmentMetas []segmentMeta,
) {
	t := handler.t
	if t.NumIn() == 0 {
		return
	}
	plan, err := buildBindPlan(t)
	if err != nil {
		e.failStartup(fmt.Sprintf("invalid handler parameter type for %s %s: %v", methodName, path, err))
	}
	handler.plan = plan
	for i, class := range handler.plan.classes {
		if class == classWriter && !handler.plan.writerOK[i] {
			e.failStartup(fmt.Sprintf("response writer type is not supported: %s %s: %s",
				methodName, path, handler.plan.types[i]))
		}
	}
	if handler.plan.hasSSE {
		if handler.plan.writerOK != nil {
			e.failStartup(fmt.Sprintf("SSEWriter cannot be combined with a response writer: %s", path))
		}
		if method != methodGet {
			e.failStartup(fmt.Sprintf("SSEWriter is only supported on GET routes: %s %s", methodName, path))
		}
		if t.NumOut() > 0 {
			e.failStartup(fmt.Sprintf("SSE handler must not return a value: %s", path))
		}
	}
	e.resolveRouteParamNames(handler, methodName, path)
	e.validateRoutePathBinding(handler, segmentMetas, methodName, path)
	if method.isBodyMethod() {
		handler.plan.jsonPlans = make([]jsonArgumentPlan, len(plan.types))
		for _, i := range plan.businessIndexes {
			if !e.cfg.StandardJSONBinding {
				handler.plan.jsonPlans[i] = planJSONArgument(plan.types[i])
			}
		}
		handler.jsonPaths = prepareJSONPathPlans(&handler.plan, segmentMetas)
	} else {
		handler.plan.queryFields = planQueryFields(&handler.plan, segmentMetas)
	}
	if err := handler.plan.validateTextBinding(handler.paramNames, method); err != nil {
		e.failStartup(fmt.Errorf("gbl: handler for %s %s is not supported: %w", methodName, path, err))
	}
}

// validateRoutePathBinding rejects a route whose path parameter name collides
// with a bind name the path value cannot fill. Such a route fails on every
// matching request, so the contradiction is reported at startup instead.
func (e *engine) validateRoutePathBinding(
	handler *routeHandler, segmentMetas []segmentMeta, methodName, path string,
) {
	var pathNames map[string]struct{}
	for _, seg := range segmentMetas {
		if !seg.isVar {
			continue
		}
		if pathNames == nil {
			pathNames = make(map[string]struct{}, len(segmentMetas))
		}
		pathNames[seg.paramName] = struct{}{}
	}
	if pathNames == nil {
		return
	}
	if err := handler.plan.validatePathBinding(handler.paramNames, pathNames); err != nil {
		e.failStartup(fmt.Errorf("gbl: handler for %s %s is not supported: %w", methodName, path, err))
	}
}

// resolveRouteParamNames validates generated input metadata and precomputes binding keys.
func (e *engine) resolveRouteParamNames(handler *routeHandler, methodName, path string) {
	if index, missing := handler.plan.missingParamName(handler.paramNames); missing {
		e.failStartup(fmt.Sprintf("gbl: handler for %s %s has no usable name for parameter %d; "+
			"name every business and file parameter or bind through a single self-describing struct",
			methodName, path, index))
	}
	handler.plan.prepareKeys(handler.paramNames)
}

// freezeRouteChain copies global middleware and the terminal endpoint into one shared chain.
func (e *engine) freezeRouteChain() []HandlerFunc {
	chain := make([]HandlerFunc, 0, len(e.middlewares)+1)
	chain = append(chain, e.middlewares...)
	chain = append(chain, routeEndpoint)
	return chain
}

// insertCompiledRoute publishes a route in the static map or the dynamic tree.
func (e *engine) insertCompiledRoute(method httpMethod, methodName, path string,
	segmentMetas []segmentMeta, handler *routeHandler) {
	for _, seg := range segmentMetas {
		if seg.isVar {
			e.insertNode(segmentMetas, path, method, handler)
			return
		}
	}
	statics := e.staticRoutes[method]
	if statics == nil {
		statics = make(map[string]*routeHandler)
		e.staticRoutes[method] = statics
	}
	if _, ok := statics[path]; ok {
		e.failStartup(fmt.Errorf("static route already exists: [%s %s]", methodName, path))
	}
	statics[path] = handler
}
