// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"fmt"
	"math/bits"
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

// routeNode is a method-tree segment; a non-nil handler marks a registered route.
type routeNode struct {
	// path is the full route pattern stored on a terminal node.
	path string
	// handler is nil for nodes that only lead to longer routes.
	handler *routeHandler
	// literal children, keyed by exact segment text
	staticNode map[string]*routeNode
	// single wildcard child shared across marker spellings and parameter names
	varNode *routeNode
}

// pathValueSource keeps dynamic values in segment order without building a map.
type pathValueSource struct {
	// params stores immutable route parameter metadata in segment order.
	params []string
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
func acquirePathSource(params []string) *pathValueSource {
	source := pathValuePool.Get().(*pathValueSource)
	if cap(source.values) < len(params) {
		source.values = make([]string, len(params))
	} else {
		source.values = source.values[:len(params)]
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
		return node.handler != nil, node.path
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
	return &routeNode{}
}

// insertNode publishes a dynamic route after rejecting structural conflicts.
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
	for _, meta := range segmentMetas {
		if meta.isVar {
			handler.pathParams = append(handler.pathParams, meta.paramName)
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
			if root.staticNode == nil {
				root.staticNode = make(map[string]*routeNode)
			}
			root.staticNode[meta.segment] = node
		}

		if isLast {
			node.handler = handler
			node.path = path
		}

		root = node
	}
}

// segmentPool reuses normalization slices; storing pointers avoids boxing slice headers on Get/Put.
var segmentPool = sync.Pool{
	New: func() any { s := make([]string, 0, 8); return &s },
}

// maxPooledPathSegments is the largest segment slice retained by the pool.
const maxPooledPathSegments = 64

// releaseSegments clears path references and pools a reasonably sized slice.
func releaseSegments(bufPool *[]string, segments []string) {
	clear(segments)
	if cap(segments) > maxPooledPathSegments {
		return
	}
	*bufPool = segments[:0]
	segmentPool.Put(bufPool)
}

// pathNeedsNormalization reports whether path needs normalization and applies
// the shared segment limit. Request matching (matchRequestNode) uses it so
// handwritten paths, the root path, and segment limits follow the same rules:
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

// normalizedPath runs after the segment limit check. A short path needs at
// most one extra byte for a missing leading slash. Collapse runs of slashes
// while copying, emitting a slash only at the start of a nonempty segment.
func normalizedPath(path string) string {
	var short [128]byte
	if len(path) < len(short) {
		n := 0
		for i := 0; i < len(path); i++ {
			if path[i] == '/' {
				continue
			}
			if i == 0 || path[i-1] == '/' {
				short[n] = '/'
				n++
			}
			short[n] = path[i]
			n++
		}
		if n == 0 {
			return slash
		}
		return string(short[:n])
	}

	// Reserve only the result size, even for long runs of separators.
	pool := segmentPool.Get().(*[]string)
	segments, _ := splitRoutePath((*pool)[:0], path)
	defer releaseSegments(pool, segments)
	if len(segments) == 0 {
		return slash
	}
	n := len(segments)
	for _, segment := range segments {
		n += len(segment)
	}
	var result strings.Builder
	result.Grow(n)
	for _, segment := range segments {
		result.WriteByte('/')
		result.WriteString(segment)
	}
	return result.String()
}

// normalizeRequestPath gives routing and middleware the same path view while
// preserving RequestURI as the original request target for logging. The boolean
// reports whether the input was already normalized. The caller rejects encoded
// slashes before reaching this function.
func normalizeRequestPath(r *http.Request) (bool, error) {
	// Path string normalization uses the common rules above so request matching and
	// allowFor probing stay consistent.
	needs, err := pathNeedsNormalization(r.URL.Path)
	if err != nil {
		return false, err
	}
	if !needs {
		return true, nil
	}

	r.URL.Path = normalizedPath(r.URL.Path)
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
	if handler := e.staticRoutes[method][path]; handler != nil {
		return handler, nil, nil
	}
	wasNormalized, err := normalizeRequestPath(r)
	if err != nil {
		return nil, nil, err
	}
	path = r.URL.Path
	if !wasNormalized {
		if handler := e.staticRoutes[method][path]; handler != nil {
			return handler, nil, nil
		}
	}
	segments := strings.TrimPrefix(path, slash)
	handler, source := searchNode(e.roots[method], segments, 0, true)
	if handler == nil && method == methodHead {
		if fallback := e.staticRoutes[methodGet][path]; fallback != nil {
			handler = fallback
		} else {
			handler, source = searchNode(e.roots[methodGet], segments, 0, true)
		}
	}
	return handler, source, nil
}

// matchNode probes static and dynamic routes for method and path, without HEAD fallback.
//
// It only serves allowFor's 404/405 probe, which receives the path matchRequestNode
// already normalized, so both the static map and the segment trie are queried with
// a canonical path.
func (e *engine) matchNode(method httpMethod, path string) *routeHandler {
	if handler := e.staticRoutes[method][path]; handler != nil {
		return handler
	}
	handler, _ := searchNode(e.roots[method], strings.TrimPrefix(path, slash), 0, false)
	return handler
}

// isNormalized rejects short paths and repeated or trailing slashes, not missing leading slashes.
func isNormalized(path string) bool {
	if len(path) < 2 || path[len(path)-1] == '/' {
		return false
	}
	return !strings.Contains(path, "//")
}

// Each literal and each variable consumes exactly one segment. On a miss,
// probe only methods registered at this depth. A HEAD miss already tested GET.
func (e *engine) allowFor(path string, missed httpMethod) string {
	depth := 1 + strings.Count(strings.TrimPrefix(path, slash), slash)
	if depth >= len(e.methodsByDepth) {
		return empty
	}
	remaining := e.methodsByDepth[depth] &^ (1 << missed)
	if missed == methodHead {
		remaining &^= 1 << methodGet
	}
	var reachable uint8
	for remaining != 0 {
		m := httpMethod(bits.TrailingZeros8(remaining))
		remaining &^= 1 << m
		if e.matchNode(m, path) != nil {
			reachable |= 1 << m
		}
	}
	if reachable == 0 {
		return empty
	}

	// GET supplies implicit HEAD. Every reachable path also supports OPTIONS.
	if reachable&(1<<methodGet) != 0 {
		reachable |= 1 << methodHead
	}
	reachable |= 1 << methodOptions
	var names [methodCount]string
	n := 0
	for m, name := range methodNames {
		if reachable&(1<<m) != 0 {
			names[n] = name
			n++
		}
	}
	return strings.Join(names[:n], headerComma)
}

// searchNode receives the remaining normalized segments without a leading
// slash. Static branches take priority. Only capture values when a branch
// succeeds, so fallbacks and Allow probes need no rollback or scratch space.
func searchNode(root *routeNode, path string, slot int, capture bool) (*routeHandler, *pathValueSource) {
	if root == nil || path == empty {
		return nil, nil
	}
	end := strings.IndexByte(path, '/')
	if end < 0 {
		// Resolve the last segment here. A literal prefix without a handler
		// must still fall back to a terminal wildcard at this depth.
		child := root.staticNode[path]
		if child == nil || child.handler == nil {
			child = root.varNode
		}
		if child == nil || child.handler == nil {
			return nil, nil
		}
		if !capture {
			return child.handler, nil
		}
		values := acquirePathSource(child.handler.pathParams)
		if child == root.varNode {
			values.values[slot] = path
		}
		return child.handler, values
	}
	segment, rest := path[:end], path[end+1:]
	if child := root.staticNode[segment]; child != nil {
		if handler, values := searchNode(child, rest, slot, capture); handler != nil {
			return handler, values
		}
	}
	if root.varNode == nil {
		return nil, nil
	}
	handler, values := searchNode(root.varNode, rest, slot+1, capture)
	if values != nil {
		values.values[slot] = segment
	}
	return handler, values
}
