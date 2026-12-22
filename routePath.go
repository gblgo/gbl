// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"fmt"
	"go/token"
	"strings"
)

// maxRoutePathSegments bounds recursive matching and registration.
const maxRoutePathSegments = 1024

// splitRoutePath stops before allocating a segment beyond the router
// maximum depth. The boolean reports whether the whole path fit.
func splitRoutePath(dst []string, path string) ([]string, bool) {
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
		segment, path, _ = strings.Cut(path, "/")
		dst = append(dst, segment)
	}
}

// parseRoutePath returns validated segments with empty slash-separated parts removed.
// Keep the original spelling for route diagnostics and parameter binding.
func parseRoutePath(path string) ([]string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("the path cannot be empty")
	}
	parts, ok := splitRoutePath(nil, path)
	if !ok {
		return nil, fmt.Errorf("the path cannot exceed %d segments", maxRoutePathSegments)
	}
	if len(parts) == 0 {
		return nil, errors.New("the path cannot be empty or '/'")
	}
	var seen map[string]bool
	for _, part := range parts {
		switch {
		case part[0] == ':':
			if len(part) == 1 || strings.ContainsAny(part[1:], ":{}") {
				return nil, errors.New("a ':' parameter marker must lead a segment and appear once, so the path cannot be '/:' or '/::' or '/:id:id'")
			}
		case strings.ContainsAny(part, "{}"):
			if len(part) < 3 || part[0] != '{' || part[len(part)-1] != '}' || strings.ContainsAny(part[1:len(part)-1], "{}") {
				return nil, errors.New("a '{name}' parameter marker must wrap the whole segment, so the path cannot be '/{}' or '/{id' or '/{{id}}' or '/v1{id}'")
			}
		default:
			continue
		}
		name := routeParam(part)
		if !token.IsIdentifier(name) {
			return nil, fmt.Errorf("the parameter name in '/%s' must be a valid Go identifier, like ':id' or '{id}'; Go keywords are not allowed", part)
		}
		if name == "_" {
			return nil, fmt.Errorf("the parameter name in '/%s' cannot be the blank identifier '_', because no handler parameter can bind it", part)
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		if seen[name] {
			return nil, fmt.Errorf("the parameter name '%s' appears more than once; each path position needs a distinct name", name)
		}
		seen[name] = true
	}
	return parts, nil
}

// routeParam returns the parameter name of a segment from parseRoutePath, or "" for a literal.
func routeParam(part string) string {
	switch part[0] {
	case ':':
		return part[1:]
	case '{':
		return part[1 : len(part)-1]
	}
	return ""
}
