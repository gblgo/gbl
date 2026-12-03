// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

var (
	// errRequestPathTooManySegments rejects a request beyond the router depth limit.
	errRequestPathTooManySegments = errors.New("request path has too many segments")
	// errRequestPathEncodedSlash rejects ambiguous escaped path separators.
	errRequestPathEncodedSlash = errors.New("request path contains an encoded slash")
)

// routeNode is one segment in a method routing tree. A path is matched by
// walking segments from the root; the node where the last segment lands either
// terminates in a handler (exist) or is only a waypoint on a longer route.
type routeNode struct {
	// full route path, set only on a terminal node
	path string
	// true when a handler is registered at this node
	exist bool
	// handler reached at this node, valid when exist
	handler *routeHandler
	// literal children, keyed by exact segment text
	staticNode map[string]*routeNode
	// structural wildcard child, matched against any segment. Marker spelling and
	// parameter names do not create distinct branches, so a generated node has at
	// most one entry.
	varNode *routeNode
}

// pathParam binds one dynamic segment position to a route-specific name.
type pathParam struct {
	// name is the route-specific request binding key.
	name string
	// index is the matched path segment position.
	index int
}

// pathValueSource keeps dynamic values in segment order without building a map.
type pathValueSource struct {
	// params stores immutable route parameter metadata in segment order.
	params []pathParam
	// values stores matched request segments in the same order as params.
	values []string
}

// pathValuePool reuses bounded dynamic-parameter sources.
var pathValuePool = sync.Pool{
	New: func() any { return &pathValueSource{values: make([]string, 0, 8)} },
}

// maxPooledPathValues bounds retained dynamic-parameter storage.
const maxPooledPathValues = 64

// acquirePathSource obtains cleared value storage sized for the route parameters.
func acquirePathSource(params []pathParam) *pathValueSource {
	source := pathValuePool.Get().(*pathValueSource)
	if cap(source.values) < len(params) {
		source.values = make([]string, len(params))
	} else {
		source.values = source.values[:len(params)]
		clear(source.values)
	}
	source.params = params
	return source
}

// releasePathSource clears request references and pools bounded path storage.
func releasePathSource(source *pathValueSource) {
	if source == nil {
		return
	}
	clear(source.values)
	source.params = nil
	if cap(source.values) > maxPooledPathValues {
		return
	}
	source.values = source.values[:0]
	pathValuePool.Put(source)
}

// segmentMeta is one parsed segment of a registration path: its text, whether
// it is a variable, and the parameter name to bind when it is.
type segmentMeta struct {
	// segment is the literal or variable segment text
	segment string
	// paramName is the binding name for a variable segment
	paramName string
	// isVar distinguishes parameters from literal segments
	isVar bool
}

// findEquivalentRoute walks the single structural branch compatible with the new
// pattern. Static and variable branches may overlap concretely, but searchNode's
// static-first rule makes that overlap deterministic; only an existing terminal
// on the same structural path is ambiguous.
func findEquivalentRoute(node *routeNode, segments []segmentMeta, index int) (bool, string) {
	if node == nil {
		return false, empty
	}
	if index == len(segments) {
		return node.exist, node.path
	}
	meta := segments[index]
	if meta.isVar {
		if found, path := findEquivalentRoute(node.varNode, segments, index+1); found {
			return true, path
		}
	} else if found, path := findEquivalentRoute(
		node.staticNode[meta.segment], segments, index+1); found {
		return true, path
	}
	return false, empty
}

// newNode builds an empty, non-terminal node ready to receive children.
func newNode() *routeNode {
	return &routeNode{
		exist:      false,
		handler:    nil,
		staticNode: make(map[string]*routeNode),
	}
}

// insertNode walks segmentMetas down the tree for method, creating static and
// variable nodes as needed and attaching handler at the terminal node. Duplicate
// concrete routes and structurally equivalent variable routes abort startup with
// a panic, since both would leave matching ambiguous. All wildcard segments at
// one position share a node regardless of marker or parameter name; the terminal
// handler owns the names used to bind that matched route.
func (e *engine) insertNode(segmentMetas []segmentMeta, path string,
	method httpMethod, handler *routeHandler) {
	root := e.roots[method]
	if root == nil {
		root = newNode()
		e.roots[method] = root
	}
	if found, existingPath := findEquivalentRoute(root, segmentMetas, 0); found {
		e.failStartup(fmt.Errorf("variable route conflicts: [%s %s]", path, existingPath))
	}

	handler.pathParams = handler.pathParams[:0]
	for i, meta := range segmentMetas {
		if meta.isVar {
			handler.pathParams = append(handler.pathParams, pathParam{name: meta.paramName, index: i})
		}
	}

	// Insert route segments.
	for i, meta := range segmentMetas {
		isLast := i == len(segmentMetas)-1
		if meta.isVar {
			var node *routeNode
			if root.varNode != nil {
				node = root.varNode
			} else {
				node = newNode()
				root.varNode = node
			}

			if isLast {
				node.exist = true
				node.handler = handler
				node.path = path
			}

			root = node
			continue
		}

		// Find or create a static node.
		node := root.staticNode[meta.segment]
		if node == nil {
			node = newNode()
			root.staticNode[meta.segment] = node
		}

		if isLast {
			node.exist = true
			node.handler = handler
			node.path = path
		}

		root = node
	}
}

// segmentPool recycles the per-request slice of path segments so matchNode
// allocates nothing once warm. A pointer to the slice is stored to keep the
// Get/Put boxing itself allocation-free.
var segmentPool = sync.Pool{
	New: func() any { s := make([]string, 0, 8); return &s },
}

// largest segment slice retained by the pool
const maxPooledPathSegments = 64

// maxRoutePathSegments bounds recursive dynamic-route matching.
const maxRoutePathSegments = 1024

// releaseSegments clears path references and pools a reasonably sized slice.
func releaseSegments(bufPool *[]string, segments []string) {
	clear(segments)
	if cap(segments) > maxPooledPathSegments {
		return
	}
	*bufPool = segments[:0]
	segmentPool.Put(bufPool)
}

// maxPooledPathBytes bounds temporary normalized-path storage.
const maxPooledPathBytes = 4 << 10

// pathBufPool reuses byte storage for static-route normalization probes.
var pathBufPool = sync.Pool{
	New: func() any {
		buffer := make([]byte, 0, 64)
		return &buffer
	},
}

// normalizePathBytes joins path segments without allocating a string.
func normalizePathBytes(dst []byte, segments []string) []byte {
	for _, segment := range segments {
		dst = append(dst, '/')
		dst = append(dst, segment...)
	}
	return dst
}

// pathNeedsNormalization reports whether path needs normalization and applies
// the shared segment limit. Request matching (matchRequestNode) and Allow
// probing for 404/405 responses (matchNode) use it so handwritten paths, the
// root path, and segment limits follow the same rules:
//   - Oversized paths fail before normalization even when already canonical,
//     so the request layer still returns 414 instead of degrading to 404.
//   - The root path and already normalized paths return false without allocating
//     segment or concatenation buffers.
func pathNeedsNormalization(path string) (bool, error) {
	// Check the segment limit before normalization so oversized canonical paths are rejected.
	if len(path) > maxRoutePathSegments*2 && pathExceedsSegmentLimit(path) {
		return false, errRequestPathTooManySegments
	}
	if path == slash || isNormalized(path) {
		return false, nil
	}
	return true, nil
}

// appendNormalizedPath writes a path that has passed pathNeedsNormalization
// into dst and returns the resulting slice. The caller must check the segment
// limit first, so this function does not repeat that check: oversized paths
// return before this call, and splitPathIntoLimited never sees a truncated
// result.
// Returning []byte instead of string lets matchNode use
// statics[string(normalized)] directly while preserving the compiler's
// zero-allocation map lookup optimization.
func appendNormalizedPath(dst []byte, path string) []byte {
	dst = dst[:0]
	// Share the request normalization pools to avoid allocations from full
	// segmentation and string concatenation.
	bufPool := segmentPool.Get().(*[]string)
	segments, _ := splitPathIntoLimited((*bufPool)[:0], path)
	dst = normalizePathBytes(dst, segments)
	if len(dst) == 0 {
		// A path made only of separators normalizes to the root path. Registration
		// rejects such paths, but requests may still contain repeated separators and
		// need a deterministic result.
		dst = append(dst, '/')
	}
	releaseSegments(bufPool, segments)
	return dst
}

// normalizeRequestPath gives routing and middleware the same path view while
// preserving RequestURI as the original request target for logging. The boolean
// reports whether the input was already normalized.
func normalizeRequestPath(r *http.Request) (bool, error) {
	if hasEncodedPathSlash(r.URL.RawPath) {
		return false, errRequestPathEncodedSlash
	}

	// Encoded slashes can only be detected in the request layer. Path string
	// normalization uses the common rules above so request matching and allowFor
	// probing stay consistent.
	needs, err := pathNeedsNormalization(r.URL.Path)
	if err != nil {
		return false, err
	}
	if !needs {
		return true, nil
	}

	pathBuf := pathBufPool.Get().(*[]byte)
	normalized := appendNormalizedPath((*pathBuf)[:0], r.URL.Path)
	r.URL.Path = string(normalized)
	releasePathBytes(pathBuf, normalized)
	r.URL.RawPath = empty
	return false, nil
}

// pathExceedsSegmentLimit counts nonempty segments without allocating a slice.
func pathExceedsSegmentLimit(path string) bool {
	segments := 0
	for i := 0; i < len(path); {
		if path[i] == '/' {
			i++
			continue
		}
		segments++
		if segments > maxRoutePathSegments {
			return true
		}
		for i < len(path) && path[i] != '/' {
			i++
		}
	}
	return false
}

// hasEncodedPathSlash reports whether RawPath contains an escaped forward slash.
func hasEncodedPathSlash(rawPath string) bool {
	for i := 0; i+2 < len(rawPath); i++ {
		if rawPath[i] == '%' && rawPath[i+1] == '2' &&
			(rawPath[i+2] == 'f' || rawPath[i+2] == 'F') {
			return true
		}
	}
	return false
}

// releasePathBytes pools bounded normalization storage.
func releasePathBytes(bufPool *[]byte, buffer []byte) {
	if cap(buffer) > maxPooledPathBytes {
		return
	}
	*bufPool = buffer[:0]
	pathBufPool.Put(bufPool)
}

// splitPathIntoLimited stops before allocating a segment beyond the router
// maximum depth. The boolean reports whether the whole path fit.
func splitPathIntoLimited(dst []string, path string) ([]string, bool) {
	for {
		for len(path) > 0 && path[0] == '/' {
			path = path[1:]
		}
		if len(path) == 0 {
			return dst, true
		}
		if len(dst) >= maxRoutePathSegments {
			return dst, false
		}
		var segment string
		segment, path, _ = strings.Cut(path, slash)
		dst = append(dst, segment)
	}
}

// matchRequestNode preserves the exact-static fast path while ensuring every
// path that reaches middleware has already been normalized. HEAD first matches
// its own static and dynamic routes; only a complete HEAD miss falls back to GET.
func (e *engine) matchRequestNode(
	method httpMethod,
	r *http.Request,
) (*routeHandler, *pathValueSource, error) {
	if hasEncodedPathSlash(r.URL.RawPath) {
		return nil, nil, errRequestPathEncodedSlash
	}
	path := r.URL.Path
	if handler, ok := e.staticRoutes[method][path]; ok {
		return handler, nil, nil
	}
	wasNormalized, err := normalizeRequestPath(r)
	if err != nil {
		return nil, nil, err
	}
	path = r.URL.Path
	if !wasNormalized {
		if handler, ok := e.staticRoutes[method][path]; ok {
			return handler, nil, nil
		}
	}
	handler := e.matchRouteTree(method, path)
	if handler == nil && method == methodHead {
		if fallback, ok := e.staticRoutes[methodGet][path]; ok {
			handler = fallback
		} else {
			handler = e.matchRouteTree(methodGet, path)
		}
	}
	if handler == nil || len(handler.pathParams) == 0 {
		return handler, nil, nil
	}
	source := acquirePathSource(handler.pathParams)
	fillPathValues(handler.pathParams, r.URL.Path, source.values)
	return handler, source, nil
}

// matchNode finds the handler registered for method and path. It returns nil
// when the method has no tree yet or nothing under it matches.
//
// Exact static routes keep the allocation-free map fast path. A non-normalized
// request is normalized and rechecked against that map before the dynamic tree,
// so repeated or trailing separators cannot let a variable route shadow a
// static one.
func (e *engine) matchNode(method httpMethod, path string) *routeHandler {
	// Fast path: try static route map first (O(1))
	statics := e.staticRoutes[method]
	if handler, ok := statics[path]; ok {
		return handler
	}

	if len(statics) > 0 {
		// Share pathNeedsNormalization/appendNormalizedPath with request
		// normalization. Normalize handwritten paths with repeated or trailing
		// separators before rechecking the static map so variable routes cannot
		// match before static routes.
		needs, err := pathNeedsNormalization(path)
		if err != nil {
			// matchNode only serves allowFor's 404/405 probe and has no error channel, so
			// an oversized path is treated as unmatched.
			return nil
		}
		if needs {
			pathBuf := pathBufPool.Get().(*[]byte)
			normalized := appendNormalizedPath((*pathBuf)[:0], path)
			// string(normalized) is used only for the map lookup; the compiler does
			// not allocate a new string.
			handler, ok := statics[string(normalized)]
			releasePathBytes(pathBuf, normalized)
			if ok {
				return handler
			}
		}
	}

	// Slow path: fall back to the segment trie for dynamic routes.
	return e.matchRouteTree(method, path)
}

// matchRouteTree searches a path whose static-map lookup has already missed.
func (e *engine) matchRouteTree(method httpMethod, path string) *routeHandler {
	root := e.roots[method]
	if root == nil {
		return nil
	}
	return searchNode(root, path, 0, 0)
}

// isNormalized reports whether the path already stores itself: no trailing
// separator and no doubled one inside. Exact requests, which are the overwhelming
// majority, therefore never reach the join the normalized probe needs.
func isNormalized(path string) bool {
	if len(path) < 2 || path[len(path)-1] == '/' {
		return false
	}
	return !strings.Contains(path, "//")
}

// allowFor lists the methods that can actually reach path.
//
// Every supported method owns a separate tree, so a miss only proves the path is
// unreachable for that one verb. Probing the rest tells an unknown path apart
// from a path with the wrong verb, which is what the 405 Allow header needs.
// This runs on the 404/405 path only, so the extra tree walks are affordable.
func (e *engine) allowFor(path string) []string {
	reachable := make([]bool, methodCount)

	for m := range methodCount {
		if e.matchNode(m, path) != nil {
			reachable[m] = true
		}
	}

	// HEAD is served by the GET route even when it was never registered, and
	// OPTIONS is answered automatically for every reachable path. The advertised
	// list therefore includes both implicit verbs, without duplicating an
	// explicitly registered OPTIONS handler.
	if reachable[methodGet] {
		reachable[methodHead] = true
	}
	for _, ok := range reachable {
		if ok {
			reachable[methodOptions] = true
			break
		}
	}

	var allowed []string
	for m, ok := range reachable {
		if ok {
			allowed = append(allowed, methodNames[m])
		}
	}

	return allowed
}

// searchNode recursively matches segments[index:] starting at root, preferring
// a static child over the single structural variable child at every level.
// Parameters are bound only after a terminal handler is found, using that
// handler route-specific names; failed branches therefore leave no stray keys
// and shared wildcard nodes need no backtracking cleanup.
func searchNode(root *routeNode, path string, offset, segmentIndex int) *routeHandler {
	if root == nil || segmentIndex > maxRoutePathSegments {
		return nil
	}
	segment, next, ok := nextPathSegment(path, offset)
	if !ok {
		if !root.exist {
			return nil
		}
		return root.handler
	}
	if segmentIndex == maxRoutePathSegments {
		return nil
	}
	if staticNode := root.staticNode[segment]; staticNode != nil {
		if handler := searchNode(staticNode, path, next, segmentIndex+1); handler != nil {
			return handler
		}
	}
	if root.varNode != nil {
		if handler := searchNode(root.varNode, path, next, segmentIndex+1); handler != nil {
			return handler
		}
	}
	return nil
}

// nextPathSegment returns the next non-empty segment without allocating a slice.
func nextPathSegment(path string, offset int) (string, int, bool) {
	for offset < len(path) && path[offset] == '/' {
		offset++
	}
	if offset >= len(path) {
		return empty, len(path), false
	}
	end := strings.IndexByte(path[offset:], '/')
	if end < 0 {
		return path[offset:], len(path), true
	}
	end += offset
	return path[offset:end], end + 1, true
}

// fillPathValues copies dynamic segments into the compiled handler parameter order.
func fillPathValues(params []pathParam, path string, values []string) {
	paramIndex, segmentIndex, offset := 0, 0, 0
	for paramIndex < len(params) {
		segment, next, ok := nextPathSegment(path, offset)
		if !ok {
			return
		}
		if segmentIndex == params[paramIndex].index {
			values[paramIndex] = segment
			paramIndex++
		}
		segmentIndex++
		offset = next
	}
}
