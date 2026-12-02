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

// findOverlappingRoute walks only existing branches compatible with the new
// pattern, avoiding a full tree scan and pattern allocations during registration.
func findOverlappingRoute(node *routeNode, segments []segmentMeta, index int) (bool, string) {
	if node == nil {
		return false, empty
	}
	if index == len(segments) {
		return node.exist, node.path
	}
	meta := segments[index]
	if meta.isVar {
		for _, child := range node.staticNode {
			if found, path := findOverlappingRoute(child, segments, index+1); found {
				return true, path
			}
		}
	} else if found, path := findOverlappingRoute(
		node.staticNode[meta.segment], segments, index+1); found {
		return true, path
	}
	// Generated trees have one structural wildcard child.
	if node.varNode != nil {
		if found, path := findOverlappingRoute(node.varNode, segments, index+1); found {
			return true, path
		}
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
	if found, existingPath := findOverlappingRoute(root, segmentMetas, 0); found {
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

// pathNeedsNormalization 判断路径是否需要归一化，并统一段数上限规则。
// 请求匹配（matchRequestNode）和 404/405 的 Allow 探测（matchNode）共用它，
// 避免两套实现对手写路径、根路径和段数上限给出不同判断：
//   - 超限路径在归一化前就报错，即使它本身已经是规范形式；这样请求层仍返回 414，
//     不会因为跳过归一化而退化成 404。
//   - "/" 和已规范路径直接返回 false，调用方无需再申请分段或拼接缓冲。
func pathNeedsNormalization(path string) (bool, error) {
	// 保持原有检查顺序：先判段数上限，再判是否已归一化。
	if len(path) > maxRoutePathSegments*2 && pathExceedsSegmentLimit(path) {
		return false, errRequestPathTooManySegments
	}
	if path == slash || isNormalized(path) {
		return false, nil
	}
	return true, nil
}

// appendNormalizedPath 把已经通过 pathNeedsNormalization 的路径写入 dst 并返回实际切片。
// 调用方必须先完成段数上限检查，因此这里不再重复判断：超限路径会在进入本函数前
// 返回错误，splitPathIntoLimited 不会产生被截断的结果。
// 返回 []byte 而不是 string，是为了让 matchNode 能用 statics[string(normalized)]
// 直接查表，保留编译器对 map 查询的零分配优化。
func appendNormalizedPath(dst []byte, path string) []byte {
	dst = dst[:0]
	// 与请求归一化共用同一组池，避免全量分段和字符串拼接产生额外分配。
	bufPool := segmentPool.Get().(*[]string)
	segments, _ := splitPathIntoLimited((*bufPool)[:0], path)
	dst = normalizePathBytes(dst, segments)
	if len(dst) == 0 {
		// 全部分隔符的路径归一化为 "/"；这类路径在注册期已被拒绝，
		// 但请求侧仍可能收到 "///"，需要得到确定结果。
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

	// 编码斜杠只有 request 层能判断；路径字符串的归一化统一走上面的公共规则，
	// 保证请求匹配与 allowFor 的探测结果一致。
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
		// 与请求归一化共用 pathNeedsNormalization/appendNormalizedPath：手写路径
		// （重复或末尾分隔符）先归一化再重查静态表，避免变量路由抢在静态路由之前匹配。
		needs, err := pathNeedsNormalization(path)
		if err != nil {
			// matchNode 只服务于 allowFor 的 404/405 探测，没有错误通道；
			// 超限路径与原来一样视为不可匹配。
			return nil
		}
		if needs {
			pathBuf := pathBufPool.Get().(*[]byte)
			normalized := appendNormalizedPath((*pathBuf)[:0], path)
			// string(normalized) 只用于 map 查询，编译器不会为它分配新字符串。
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
