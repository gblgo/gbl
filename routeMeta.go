// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"maps"
	"slices"
)

// RouteDoc contains optional documentation emitted by the CLI. It has no
// effect on request binding, authorization, response codes or route dispatch.
type RouteDoc struct {
	Summary, Description string            // Short and detailed operation descriptions.
	Tags                 []string          // Documentation groups in declaration order.
	Params, Examples     map[string]string // Parameter descriptions and examples keyed by the declared name.
	Responses            map[int]string    // Response descriptions keyed by HTTP status.
	Hidden               bool              // Exclude this route from documentation only.
}

// clone isolates the original registration and each component's snapshot.
func (d *RouteDoc) clone() *RouteDoc {
	if d == nil {
		return nil
	}
	c := *d
	c.Tags = slices.Clone(d.Tags)
	c.Params = maps.Clone(d.Params)
	c.Examples = maps.Clone(d.Examples)
	c.Responses = maps.Clone(d.Responses)
	return &c
}

// Route carries the handler and parameter metadata emitted by the GBL CLI.
type Route struct {
	// Method is the case-sensitive HTTP method.
	Method string
	// Path is the complete route pattern, including its package prefix.
	Path string
	// Handler is the annotated package function.
	Handler any
	// ParamNames preserves input slots; unnamed inputs carry an empty name.
	ParamNames []string
	// Doc is nil when the route has no documentation annotations.
	Doc *RouteDoc
}

// routeMeta retains one generated registration until startup compiles its handler.
type routeMeta struct {
	// method indexes the supported HTTP methods.
	method httpMethod
	// path is the route pattern before normalization.
	path string
	// fn is the annotated handler.
	fn any
	// paramNames is a private copy of the generated source parameter names.
	paramNames []string
	doc        *RouteDoc
}

// RegisterRoutes accepts the CLI-generated route table once before Run; applications use annotations.
func RegisterRoutes(routes []Route) {
	defaultEngine.registerRoutes(routes)
}

// EnableClientHeaders is emitted by the CLI for applications with @BeforeRequest.
// The binding starts before the first middleware, regardless of init order.
func EnableClientHeaders() {
	unlock := defaultEngine.assertAssembling("EnableClientHeaders")
	defaultEngine.clientHeaders = true
	unlock()
}

// registerRoutes claims and copies the complete generated route table.
func (e *engine) registerRoutes(routes []Route) {
	unlock := e.assertAssembling("RegisterRoutes")
	if e.routesLoaded {
		unlock()
		e.failStartup("gbl: RegisterRoutes may only be called once")
		return
	}
	e.routesLoaded = true
	for _, route := range routes {
		method, ok := methodOf(route.Method)
		if !ok {
			unlock()
			e.failStartup("gbl: unsupported generated route method " + route.Method)
			return
		}
		e.registerDocumentedRoute(method, route.Path, route.Handler, route.ParamNames, route.Doc)
	}
	unlock()
}

// registerRoute queues a handler with its generated parameter names.
func (e *engine) registerRoute(method httpMethod, path string, fn any, names []string) {
	e.registerDocumentedRoute(method, path, fn, names, nil)
}

func (e *engine) registerDocumentedRoute(method httpMethod, path string, fn any, names []string, doc *RouteDoc) {
	e.routeMetaSlice = append(e.routeMetaSlice, &routeMeta{
		method: method, path: path, fn: fn, paramNames: slices.Clone(names),
		doc: doc.clone(),
	})
}
