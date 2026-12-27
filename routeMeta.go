// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import "slices"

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
		e.registerRoute(method, route.Path, route.Handler, route.ParamNames)
	}
	unlock()
}

// registerRoute queues a handler with its generated parameter names.
func (e *engine) registerRoute(method httpMethod, path string, fn any, names []string) {
	e.routeMetaSlice = append(e.routeMetaSlice, &routeMeta{
		method: method, path: path, fn: fn, paramNames: slices.Clone(names),
	})
}
