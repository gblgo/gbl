// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

// routeMeta is a single queued route registration, recorded at Get/Post/... call
// time and turned into a real handler later, when generateRoute runs at startup.
type routeMeta struct {
	// method is the HTTP verb for this registration
	method httpMethod
	// literalInScope records whether the literal owner is on the registration call chain.
	literalInScope bool
	// path is the route pattern before normalization
	path string
	// fn is the user handler
	fn any
	// group is the route group this registration came through, or nil for
	// engine-level routes. The group's middleware is read late, when the chain
	// freezes at startup, so GroupUse and registration order do not matter.
	group *routeGroup
}

// register queues a route without group middleware and records its current literal scope.
func (e *engine) register(method httpMethod, path string, fn any) {
	e.registerWith(method, path, fn, nil)
}

// registerWith queues a route together with the group it was registered
// through. The engine global middleware and the group middleware are both
// merged later, at route-generation time (see freezeRouteChain), so within the
// assembly window routes and GroupUse calls may be written in any order. The
// read-only-after-Run-claim contract is checked by every public verb under its
// user-facing name, so nothing is asserted here.
func (e *engine) registerWith(method httpMethod, path string, fn any, group *routeGroup) {
	e.routeMetaSlice = append(e.routeMetaSlice,
		&routeMeta{
			method:         method,
			literalInScope: literalInRegistrationScope(fn),
			path:           path,
			fn:             fn,
			group:          group,
		},
	)
}

// registerVerb queues an engine-level route while holding the assembly lock, so
// the read-only-after-Run guard and the registration itself cannot drift apart.
func (e *engine) registerVerb(method httpMethod, op, path string, fn any) {
	defer e.assertAssembling(op)()
	e.register(method, path, fn)
}

// Get registers a GET handler; all verbs accept declared functions and active-scope literals.
// All route patterns must contain at least one nonempty segment; "/" is rejected.
func Get(path string, fn any) { defaultEngine.registerVerb(methodGet, "Get", path, fn) }

// Head registers a HEAD handler; GET is tried only after all static and dynamic HEAD routes miss.
func Head(path string, fn any) { defaultEngine.registerVerb(methodHead, "Head", path, fn) }

// Post registers a POST handler; automatic body binding follows Content-Type when needed.
func Post(path string, fn any) { defaultEngine.registerVerb(methodPost, "Post", path, fn) }

// Put registers a PUT handler; automatic body binding follows Content-Type when needed.
func Put(path string, fn any) { defaultEngine.registerVerb(methodPut, "Put", path, fn) }

// Patch registers a PATCH handler; automatic body binding follows Content-Type when needed.
func Patch(path string, fn any) { defaultEngine.registerVerb(methodPatch, "Patch", path, fn) }

// Delete registers a DELETE handler; automatic binding uses path and query values, not the body.
func Delete(path string, fn any) { defaultEngine.registerVerb(methodDelete, "Delete", path, fn) }

// Options registers an OPTIONS handler; absent a match, reachable paths get 204 with Allow and unknown paths get 404.
func Options(path string, fn any) { defaultEngine.registerVerb(methodOptions, "Options", path, fn) }
