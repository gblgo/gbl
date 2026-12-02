// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"debug/dwarf"
	"errors"
	"fmt"
	"go/ast"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"slices"

	"strconv"
	"strings"
	"testing"
)

func routeTestNewEngine(t *testing.T) *engine {
	t.Helper()
	e := testNewEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	return e
}

func routeTestServe(e *engine, method, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(method, target, nil))
	return recorder
}

func routeTestAllowSet(t *testing.T, header string) map[string]bool {
	t.Helper()
	set := make(map[string]bool)
	if header == "" {
		return set
	}
	for _, method := range strings.Split(header, ",") {
		method = strings.TrimSpace(method)
		if method == "" {
			t.Fatalf("Allow contains an empty method: %q", header)
		}
		if set[method] {
			t.Fatalf("Allow contains duplicate method %q: %q", method, header)
		}
		set[method] = true
	}
	return set
}

func routeTestRequireAllow(t *testing.T, got string, want ...string) {
	t.Helper()
	gotSet := routeTestAllowSet(t, got)
	wantSet := make(map[string]bool, len(want))
	for _, method := range want {
		wantSet[method] = true
	}
	if !reflect.DeepEqual(gotSet, wantSet) {
		t.Fatalf("Allow = %q (%v), want methods %v", got, gotSet, want)
	}
}

func routeTestNoArgHandler() string { return "ok" }

func routeTestEchoID(id string) string { return id }

func routeTestEchoPostID(id, postID string) string { return id + "/" + postID }

func routeTestStaticMe() string { return "static-me" }

func routeTestExplicitHead() string { return "explicit-head" }

func routeTestCustomOptions() string { return "custom-options" }

func TestRouteMethodOf(t *testing.T) {
	tests := []struct {
		input string
		want  httpMethod
		ok    bool
	}{
		{"GET", methodGet, true},
		{"get", 0, false},
		{"HeAd", 0, false},
		{"POST", methodPost, true},
		{"put", 0, false},
		{"PATCH", methodPatch, true},
		{"delete", 0, false},
		{"OPTIONS", methodOptions, true},
		{"", 0, false},
		{" TRACE", 0, false},
		{"TRACE", 0, false},
		{"CONNECT", 0, false},
		{"CUSTOM", 0, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.input), func(t *testing.T) {
			got, ok := methodOf(tt.input)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("methodOf(%q) = (%d, %v), want (%d, %v)", tt.input, got, ok, tt.want, tt.ok)
			}
		})
	}
	for method, name := range methodNames {
		if got, ok := methodOf(name); !ok || got != httpMethod(method) {
			t.Errorf("method table entry %d (%q) did not round-trip: (%d, %v)", method, name, got, ok)
		}
		if got, ok := methodOf(strings.ToLower(name)); ok || got != 0 {
			t.Errorf("lowercase method %q was accepted: (%d, %v)", strings.ToLower(name), got, ok)
		}
	}
}

func TestRouteServeHTTPNormalizesPathBeforeMiddleware(t *testing.T) {
	e := routeTestNewEngine(t)
	var middlewarePath, handlerPath, requestURI, rawPath string
	e.use(func(c *Context) {
		middlewarePath = c.Path()
		requestURI = c.RequestURI()
		rawPath = c.request.URL.RawPath
		c.Next()
	})
	e.register(methodGet, "/users/:id", func(id string) string {
		handlerPath = "/users/" + id
		return id
	})
	e.generateRoute()

	const target = "//users/%34%32//"
	request := httptest.NewRequest(http.MethodGet, target, nil)
	if request.URL.RawPath == empty {
		t.Fatal("normalization fixture did not retain an encoded RawPath")
	}
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
		t.Fatalf("normalized response = %d %q, want 200 42", recorder.Code, recorder.Body.String())
	}
	if middlewarePath != "/users/42" || handlerPath != "/users/42" {
		t.Fatalf("middleware/handler paths = %q/%q, want /users/42", middlewarePath, handlerPath)
	}
	if requestURI != target {
		t.Fatalf("RequestURI = %q, want original request target", requestURI)
	}
	if rawPath != empty {
		t.Fatalf("normalized RawPath = %q, want empty", rawPath)
	}
}

func TestNormalizeRequestPathDirectBranches(t *testing.T) {
	encoded := httptest.NewRequest(http.MethodGet, "/users/a%2Fb", nil)
	if _, err := normalizeRequestPath(encoded); !errors.Is(err, errRequestPathEncodedSlash) {
		t.Fatalf("normalize encoded slash = %v, want errRequestPathEncodedSlash", err)
	}

	empty := httptest.NewRequest(http.MethodGet, "///", nil)
	if normalized, err := normalizeRequestPath(empty); err != nil || normalized || empty.URL.Path != slash {
		t.Fatalf("normalize empty segments = (%q, %t, %v), want (/, false, nil)", empty.URL.Path, normalized, err)
	}

	long := "/" + strings.Repeat("aa/", maxRoutePathSegments-1) + "aa"
	if pathExceedsSegmentLimit(long) {
		t.Fatal("path with exactly the maximum segment count was rejected")
	}
}

func TestRouteServeHTTPRejectsEncodedSlashAndExcessiveSegments(t *testing.T) {
	for _, target := range []string{"/users/a%2Fb", "/users/a%2fb"} {
		t.Run(target, func(t *testing.T) {
			e := routeTestNewEngine(t)
			called := false
			e.register(methodGet, "/users/:id", func() string { called = true; return "unexpected" })
			e.generateRoute()
			recorder := routeTestServe(e, http.MethodGet, target)
			if recorder.Code != http.StatusBadRequest || called {
				t.Fatalf("encoded slash response = %d, called=%t", recorder.Code, called)
			}
		})
	}

	t.Run("too many segments", func(t *testing.T) {
		e := routeTestNewEngine(t)
		called := false
		e.use(func(c *Context) { called = true; c.Next() })
		e.register(methodGet, "/root/:id", func() string { return "unexpected" })
		e.generateRoute()
		target := "/" + strings.Repeat("a/", maxRoutePathSegments) + "a"
		recorder := routeTestServe(e, http.MethodGet, target)
		if recorder.Code != http.StatusRequestURITooLong || called {
			t.Fatalf("excessive path response = %d, middleware called=%t", recorder.Code, called)
		}
	})
}

func TestRouteServeHTTPRejectsNonCanonicalMethod(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/method", func() string { return "unexpected" })
	e.generateRoute()
	recorder := routeTestServe(e, "get", "/method")
	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("lowercase method response = %d, want 501", recorder.Code)
	}
}

func TestRouteDealPathNormalizes(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantPath  string
		wantMetas []segmentMeta
	}{
		{
			name:     "leading trailing and repeated separators",
			input:    "  //api///users//:id/  ",
			wantPath: "/api/users/:id",
			wantMetas: []segmentMeta{
				{segment: "api"},
				{segment: "users"},
				{segment: ":id", isVar: true, paramName: "id"},
			},
		},
		{
			name:     "brace parameter",
			input:    "/teams/{teamID}/members/{memberID}",
			wantPath: "/teams/{teamID}/members/{memberID}",
			wantMetas: []segmentMeta{
				{segment: "teams"},
				{segment: "{teamID}", isVar: true, paramName: "teamID"},
				{segment: "members"},
				{segment: "{memberID}", isVar: true, paramName: "memberID"},
			},
		},
		{
			name:      "unicode identifier",
			input:     "/用户/:编号",
			wantPath:  "/用户/:编号",
			wantMetas: []segmentMeta{{segment: "用户"}, {segment: ":编号", isVar: true, paramName: "编号"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			metas, path := e.dealPath(tt.input)
			if path != tt.wantPath {
				t.Errorf("normalized path = %q, want %q", path, tt.wantPath)
			}
			if !reflect.DeepEqual(metas, tt.wantMetas) {
				t.Errorf("segment metadata = %#v, want %#v", metas, tt.wantMetas)
			}
		})
	}
}

func TestRouteDealPathRejectsMalformedSegments(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"whitespace", " \t\n "},
		{"root", "/"},
		{"separators only", "////"},
		{"empty colon name", "/users/:"},
		{"nested colon marker", "/users/::id"},
		{"colon in literal", "/users/id:value"},
		{"empty brace name", "/users/{}"},
		{"unclosed brace", "/users/{id"},
		{"nested opening brace", "/users/{{id}}"},
		{"opening brace in literal", "/users/id{value}"},
		{"closing brace in literal", "/users/id}value"},
		{"unpaired trailing closing brace", "/users/id}"},
		{"invalid identifier character", "/users/{user-id}"},
		{"keyword colon parameter", "/users/:for"},
		{"keyword brace parameter", "/users/{range}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			testRequirePanic(t, func() { e.dealPath(tt.path) })
		})
	}
}

func TestRouteStaticAndDynamicPriority(t *testing.T) {
	for _, staticFirst := range []bool{false, true} {
		name := "dynamic registered first"
		if staticFirst {
			name = "static registered first"
		}
		t.Run(name, func(t *testing.T) {
			e := routeTestNewEngine(t)

			if staticFirst {
				e.register(methodGet, "/users/me", routeTestStaticMe)
				e.register(methodGet, "/users/{id}", routeTestEchoID)
			} else {
				e.register(methodGet, "/users/{id}", routeTestEchoID)
				e.register(methodGet, "/users/me", routeTestStaticMe)
			}
			e.generateRoute()

			for _, tt := range []struct {
				path string
				want string
			}{
				{"/users/me", "static-me"},
				{"/users/42", "42"},
				{"/users/me/", "static-me"},
				{"//users//me", "static-me"},
			} {
				t.Run(tt.path, func(t *testing.T) {
					recorder := routeTestServe(e, http.MethodGet, tt.path)
					if recorder.Code != http.StatusOK || recorder.Body.String() != tt.want {
						t.Fatalf("GET %s = (%d, %q), want (200, %q)", tt.path, recorder.Code, recorder.Body.String(), tt.want)
					}
				})
			}
		})
	}
}

func TestRouteMatchNormalizesRequestPaths(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/static/path", routeTestNoArgHandler)
	e.register(methodGet, "/users/:id/posts/:postID", routeTestEchoID)
	e.generateRoute()

	for _, tt := range []struct {
		path string
		want string
	}{
		{"/static/path", "ok"},
		{"//static//path/", "ok"},
		{"/users/42/posts/7", "42"},
		{"//users//42///posts/7/", "42"},
	} {
		t.Run(tt.path, func(t *testing.T) {
			recorder := routeTestServe(e, http.MethodGet, tt.path)
			if recorder.Code != http.StatusOK || recorder.Body.String() != tt.want {
				t.Fatalf("GET %s = (%d, %q), want (200, %q)", tt.path, recorder.Code, recorder.Body.String(), tt.want)
			}
		})
	}

	matched := e.matchNode(methodGet, "//static//path/")
	if matched == nil {
		t.Fatal("direct matchNode did not normalize a static path")
	}

	deep := "//" + strings.Repeat("a/", maxRoutePathSegments) + "a/"
	matched = e.matchNode(methodGet, deep)
	if matched != nil {
		t.Fatal("direct matchNode accepted an excessive non-normalized path")
	}
}

func TestRouteDynamicBindingDoesNotMaterializePathMap(t *testing.T) {
	e := routeTestNewEngine(t)
	e.use(func(c *Context) {
		if c.params != nil {
			t.Fatal("path map was materialized before handler binding")
		}
		c.Next()
		if c.params != nil {
			t.Fatal("handler binding materialized the path map")
		}
	})
	e.register(methodGet, "/users/:id", func(id int) int { return id })
	e.generateRoute()
	recorder := routeTestServe(e, http.MethodGet, "/users/42")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
		t.Fatalf("GET /users/42 = (%d, %q), want 200 42", recorder.Code, recorder.Body.String())
	}
}

func TestRoutePathParamMaterializesAndReleasesMap(t *testing.T) {
	e := routeTestNewEngine(t)
	e.use(func(c *Context) {
		if got := c.PathParam("id"); got != "42" {
			t.Fatalf("PathParam(id) = %q, want 42", got)
		}
		if c.params == nil {
			t.Fatal("PathParam did not materialize the path map")
		}
		c.Next()
	})
	e.register(methodGet, "/users/:id", func(id int) int { return id })
	e.generateRoute()
	recorder := routeTestServe(e, http.MethodGet, "/users/42")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
		t.Fatalf("GET /users/42 = (%d, %q), want 200 42", recorder.Code, recorder.Body.String())
	}
}

func TestContextPathParamStaticRouteIsEmpty(t *testing.T) {
	if got := (&Context{}).PathParam("id"); got != "" {
		t.Fatalf("static PathParam = %q, want empty", got)
	}
}

func TestRouteConflicts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*engine)
	}{
		{
			name: "duplicate static route",
			setup: func(e *engine) {
				e.register(methodGet, "/users/me", routeTestNoArgHandler)
				e.register(methodGet, "/users/me", routeTestNoArgHandler)
			},
		},
		{
			name: "duplicate normalized static route",
			setup: func(e *engine) {
				e.register(methodGet, "/users/me", routeTestNoArgHandler)
				e.register(methodGet, " //users//me/ ", routeTestNoArgHandler)
			},
		},
		{
			name: "duplicate dynamic route",
			setup: func(e *engine) {
				e.register(methodGet, "/users/{id}", routeTestEchoID)
				e.register(methodGet, "/users/{id}", routeTestEchoID)
			},
		},
		{
			name: "equivalent dynamic names",
			setup: func(e *engine) {
				e.register(methodGet, "/users/{id}", routeTestEchoID)
				e.register(methodGet, "/users/:userID", routeTestEchoID)
			},
		},
		{
			name: "equivalent mixed markers",
			setup: func(e *engine) {
				e.register(methodGet, "/users/:id/posts/:postID", routeTestEchoID)
				e.register(methodGet, "/users/{id}/posts/{postID}", routeTestEchoID)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			tt.setup(e)
			testRequirePanic(t, e.generateRoute)
		})
	}
}

func TestRouteDuplicatePathParameterNamesRejected(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/users/{id}/posts/{id}", routeTestEchoID)

	testRequirePanic(t, e.generateRoute)
}

func TestRouteCompatibleAndCrossMethodRegistrations(t *testing.T) {
	t.Run("dynamic prefix routes coexist", func(t *testing.T) {
		e := routeTestNewEngine(t)
		e.register(methodGet, "/users/{id}", routeTestEchoID)
		e.register(methodGet, "/users/{id}/posts/{postID}", routeTestEchoPostID)
		e.generateRoute()
		if got := routeTestServe(e, http.MethodGet, "/users/42").Body.String(); got != "42" {
			t.Fatalf("prefix route body = %q, want 42", got)
		}
		recorder := routeTestServe(e, http.MethodGet, "/users/42/posts/7")
		if recorder.Code != http.StatusOK || recorder.Body.String() != "42/7" {
			t.Fatalf("longer dynamic route = (%d, %q), want (200, 42/7)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("same path on different methods", func(t *testing.T) {
		e := routeTestNewEngine(t)
		e.register(methodGet, "/resource/{id}", routeTestEchoID)
		e.register(methodPost, "/resource/{id}", routeTestEchoID)
		e.register(methodDelete, "/resource/{id}", routeTestEchoID)
		e.generateRoute()
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			recorder := routeTestServe(e, method, "/resource/42")
			if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
				t.Errorf("%s = (%d, %q), want (200, 42)", method, recorder.Code, recorder.Body.String())
			}
		}
	})
}

func TestRouteHEADFallbackAndExplicitOverride(t *testing.T) {
	t.Run("static GET fallback", func(t *testing.T) {
		e := routeTestNewEngine(t)
		e.register(methodGet, "/resource", routeTestNoArgHandler)
		e.generateRoute()
		recorder := routeTestServe(e, http.MethodHead, "/resource")
		if recorder.Code != http.StatusOK {
			t.Fatalf("HEAD status = %d, want 200", recorder.Code)
		}
	})

	t.Run("dynamic GET fallback binds path parameters", func(t *testing.T) {
		e := routeTestNewEngine(t)
		e.register(methodGet, "/users/:id", routeTestEchoID)
		e.generateRoute()
		recorder := routeTestServe(e, http.MethodHead, "/users/42")
		if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
			t.Fatalf("HEAD fallback = (%d, %q), want handler result (200, 42)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("explicit HEAD wins", func(t *testing.T) {
		e := routeTestNewEngine(t)
		e.register(methodGet, "/resource", routeTestNoArgHandler)
		e.register(methodHead, "/resource", routeTestExplicitHead)
		e.generateRoute()
		recorder := routeTestServe(e, http.MethodHead, "/resource")
		if recorder.Code != http.StatusOK || recorder.Body.String() != "explicit-head" {
			t.Fatalf("explicit HEAD = (%d, %q), want (200, explicit-head)", recorder.Code, recorder.Body.String())
		}
	})
}

func TestRouteExplicitHeadPrecedesGetFallback(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/users/me", func() string { return "get-static" })
	e.register(methodHead, "/users/{id}", func(id string) string { return "head-dynamic:" + id })
	e.register(methodGet, "/fallback/{id}", func(id string) string { return "get-fallback:" + id })
	e.generateRoute()

	recorder := routeTestServe(e, http.MethodHead, "/users/me")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "head-dynamic:me" {
		t.Fatalf("explicit HEAD dynamic route = (%d, %q), want (200, head-dynamic:me)", recorder.Code, recorder.Body.String())
	}
	recorder = routeTestServe(e, http.MethodHead, "/fallback/42")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "get-fallback:42" {
		t.Fatalf("GET fallback = (%d, %q), want (200, get-fallback:42)", recorder.Code, recorder.Body.String())
	}
}

func TestRouteAutomaticOptionsAndAllow(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/resource/{id}", routeTestEchoID)
	e.register(methodPost, "/resource/{id}", routeTestEchoID)
	e.generateRoute()

	recorder := routeTestServe(e, http.MethodOptions, "/resource/42")
	if recorder.Code != http.StatusNoContent {
		t.Errorf("automatic OPTIONS status = %d, want 204", recorder.Code)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("automatic OPTIONS body = %q, want empty", recorder.Body.String())
	}
	routeTestRequireAllow(t, recorder.Header().Get(allow), http.MethodGet, http.MethodHead, http.MethodPost, http.MethodOptions)
}

func TestRouteServerOptionsAsteriskBypassesRoutes(t *testing.T) {
	e := routeTestNewEngine(t)
	called := 0
	e.register(methodOptions, "/*", func() string {
		called++
		return "literal"
	})
	e.register(methodOptions, "/:name", func(name string) string {
		called++
		return name
	})
	e.generateRoute()

	request := httptest.NewRequest(http.MethodOptions, "*", nil)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent || recorder.Body.Len() != 0 {
		t.Fatalf("OPTIONS * = (%d, %q), want 204 empty", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get(allow); got != "" {
		t.Fatalf("OPTIONS * Allow = %q, want empty", got)
	}
	if request.URL.Path != asterisk {
		t.Fatalf("OPTIONS * path = %q, want unchanged *", request.URL.Path)
	}
	if called != 0 {
		t.Fatalf("OPTIONS * called %d route handlers", called)
	}

	recorder = routeTestServe(e, http.MethodOptions, "/*")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "literal" || called != 1 {
		t.Fatalf("OPTIONS /* = (%d, %q), calls=%d; want 200 literal and one call",
			recorder.Code, recorder.Body.String(), called)
	}
}

func TestRouteAutomaticOptionsCanBeOverridden(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/resource", routeTestNoArgHandler)
	e.register(methodOptions, "/resource", routeTestCustomOptions)
	e.generateRoute()

	recorder := routeTestServe(e, http.MethodOptions, "/resource")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "custom-options" {
		t.Fatalf("custom OPTIONS = (%d, %q), want (200, custom-options)", recorder.Code, recorder.Body.String())
	}
}

func TestRouteMethodNotAllowedAndNotFound(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/only-get", routeTestNoArgHandler)
	e.register(methodPost, "/items/:id", routeTestEchoID)
	e.register(methodHead, "/explicit-head", routeTestExplicitHead)
	e.generateRoute()

	t.Run("405 includes GET implied HEAD and automatic OPTIONS", func(t *testing.T) {
		recorder := routeTestServe(e, http.MethodPut, "/only-get")
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("PUT /only-get status = %d, want 405", recorder.Code)
		}
		routeTestRequireAllow(t, recorder.Header().Get(allow), http.MethodGet, http.MethodHead, http.MethodOptions)
	})

	t.Run("405 on dynamic path", func(t *testing.T) {
		recorder := routeTestServe(e, http.MethodDelete, "/items/42")
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE /items/42 status = %d, want 405", recorder.Code)
		}
		routeTestRequireAllow(t, recorder.Header().Get(allow), http.MethodPost, http.MethodOptions)
	})

	t.Run("explicit methods are advertised", func(t *testing.T) {
		recorder := routeTestServe(e, http.MethodGet, "/explicit-head")
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET /explicit-head status = %d, want 405", recorder.Code)
		}
		routeTestRequireAllow(t, recorder.Header().Get(allow), http.MethodHead, http.MethodOptions)
	})

	t.Run("unknown path is 404 without Allow", func(t *testing.T) {
		recorder := routeTestServe(e, http.MethodPost, "/missing")
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("POST /missing status = %d, want 404", recorder.Code)
		}
		if got := recorder.Header().Get(allow); got != "" {
			t.Fatalf("404 Allow = %q, want empty", got)
		}
	})

	t.Run("unsupported method is 501", func(t *testing.T) {
		recorder := routeTestServe(e, http.MethodTrace, "/only-get")
		if recorder.Code != http.StatusNotImplemented {
			t.Fatalf("TRACE /only-get status = %d, want 501", recorder.Code)
		}
		if got := recorder.Header().Get(allow); got != "" {
			t.Fatalf("501 Allow = %q, want empty", got)
		}
	})
}

func TestRouteAllowForIncludesAutomaticMethods(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/users/:id", routeTestEchoID)
	e.register(methodPatch, "/users/:id", routeTestEchoID)
	e.generateRoute()
	routeTestRequireAllow(t, strings.Join(e.allowFor("/users/42"), headerComma),
		http.MethodGet, http.MethodHead, http.MethodPatch, http.MethodOptions)
}

func routeTestOrderMiddleware(name string, order *[]string) HandlerFunc {
	return func(c *Context) {
		*order = append(*order, name+":before")
		c.Next()
		*order = append(*order, name+":after")
	}
}

func TestRouteGroupPrefixAndMiddlewareOrder(t *testing.T) {
	e := routeTestNewEngine(t)
	order := make([]string, 0, 8)
	e.middlewares = []HandlerFunc{routeTestOrderMiddleware("global", &order)}

	group := e.group("/api//v1/")
	if got := group.GroupUse(routeTestOrderMiddleware("group-one", &order)); got != group {
		t.Fatal("GroupUse did not return the same group")
	}
	if got := group.Get("/users/:id", routeTestEchoID); got != group {
		t.Fatal("Get did not return the same group")
	}

	other := e.group("/other").GroupUse(routeTestOrderMiddleware("other", &order))
	other.Get("/users/:id", routeTestEchoID)
	e.register(methodGet, "/outside", routeTestNoArgHandler)
	e.generateRoute()

	recorder := routeTestServe(e, http.MethodGet, "/api/v1/users/7")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "7" {
		t.Fatalf("grouped route = (%d, %q), want (200, 7)", recorder.Code, recorder.Body.String())
	}
	wantOrder := []string{
		"global:before", "group-one:before", "group-one:after", "global:after",
	}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("middleware order = %v, want %v", order, wantOrder)
	}

	order = order[:0]
	recorder = routeTestServe(e, http.MethodGet, "/outside")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "ok" {
		t.Fatalf("outside route = (%d, %q), want (200, ok)", recorder.Code, recorder.Body.String())
	}
	if want := []string{"global:before", "global:after"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("outside middleware order = %v, want %v", order, want)
	}

	order = order[:0]
	recorder = routeTestServe(e, http.MethodGet, "/other/users/8")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "8" {
		t.Fatalf("other group route = (%d, %q), want (200, 8)", recorder.Code, recorder.Body.String())
	}
	if want := []string{"global:before", "other:before", "other:after", "global:after"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("other group middleware order = %v, want %v", order, want)
	}
}

func TestRouteGroupRegistersEveryVerb(t *testing.T) {
	e := routeTestNewEngine(t)
	group := e.group("/verbs")
	group.GroupUse(routeTestOrderMiddleware("group", new([]string)))

	registrations := []struct {
		name string
		call func(RouteGroup) RouteGroup
	}{
		{"GET", func(g RouteGroup) RouteGroup { return g.Get("/get", routeTestNoArgHandler) }},
		{"HEAD", func(g RouteGroup) RouteGroup { return g.Head("/head", routeTestNoArgHandler) }},
		{"POST", func(g RouteGroup) RouteGroup { return g.Post("/post", routeTestNoArgHandler) }},
		{"PUT", func(g RouteGroup) RouteGroup { return g.Put("/put", routeTestNoArgHandler) }},
		{"PATCH", func(g RouteGroup) RouteGroup { return g.Patch("/patch", routeTestNoArgHandler) }},
		{"DELETE", func(g RouteGroup) RouteGroup { return g.Delete("/delete", routeTestNoArgHandler) }},
		{"OPTIONS", func(g RouteGroup) RouteGroup { return g.Options("/options", routeTestNoArgHandler) }},
	}
	for _, registration := range registrations {
		if got := registration.call(group); got != group {
			t.Errorf("%s did not return the same group", registration.name)
		}
	}
	if len(e.routeMetaSlice) != len(registrations) {
		t.Fatalf("queued registrations = %d, want %d", len(e.routeMetaSlice), len(registrations))
	}
	for i, registration := range registrations {
		meta := e.routeMetaSlice[i]
		wantMethod, ok := methodOf(registration.name)
		if !ok || meta.method != wantMethod {
			t.Errorf("registration %d method = %d, want %d", i, meta.method, wantMethod)
		}
		wantPath := "/verbs/" + strings.ToLower(registration.name)
		if meta.path != wantPath {
			t.Errorf("registration %d path = %q, want %q", i, meta.path, wantPath)
		}
		if len(meta.mw) != 1 {
			t.Errorf("registration %d middleware count = %d, want 1", i, len(meta.mw))
		}
	}
}

// routeTestDWARFNameHandler provides a stable position for injected DWARF names.
func routeTestDWARFNameHandler(value int) string { return strconv.Itoa(value) }

func TestRouteGenerationUsesDWARFNames(t *testing.T) {
	e := routeTestNewEngine(t)
	value := reflect.ValueOf(routeTestDWARFNameHandler)
	file, line := runtime.FuncForPC(value.Pointer()).FileLine(value.Pointer())
	key := file + colon + strconv.Itoa(line)
	e.dwarfIndex = map[string]dwarfParamNames{key: {names: []string{"binaryName"}}}
	e.register(methodGet, "/dwarf", routeTestDWARFNameHandler)
	e.generateRoute()
	handler := e.staticRoutes[methodGet]["/dwarf"]
	var names []string
	if handler != nil {
		names = handler.paramNames
	}
	if len(names) != 1 || names[0] != "binaryName" {
		t.Fatalf("recovered names = %#v, want binaryName", names)
	}
}

func TestRouteGenerationUsesSourceNamesWhenDWARFMissing(t *testing.T) {
	e := routeTestNewEngine(t)
	e.dwarfIndex = map[string]dwarfParamNames{}
	e.register(methodGet, "/source", routeTestSourceNamed)
	e.generateRoute()
	handler := e.staticRoutes[methodGet]["/source"]
	var names []string
	if handler != nil {
		names = handler.paramNames
	}
	if !reflect.DeepEqual(names, []string{"id", "count"}) {
		t.Fatalf("source parameter names = %#v, want [id count]", names)
	}
}

func TestRouteSourceParamNameShapes(t *testing.T) {
	tests := []struct {
		name string
		fn   any
		want []string
	}{
		{name: "named", fn: routeTestSourceNamed, want: []string{"id", "count"}},
		{name: "unnamed", fn: routeTestSourceUnnamed, want: []string{"", ""}},
		{name: "blank", fn: routeTestSourceBlank, want: []string{"_", "named"}},
		{name: "closure", fn: routeTestSourceClosure(), want: []string{"closureID"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			names, resolved, ambiguous := resolveSourceParamNames(reflect.ValueOf(tt.fn))
			if ambiguous != "" || !resolved || !reflect.DeepEqual(names, tt.want) {
				t.Fatalf("source names = (%#v, %t, %q), want (%#v, true, empty)",
					names, resolved, ambiguous, tt.want)
			}
		})
	}
}

func TestRouteSourceParamNameAmbiguity(t *testing.T) {
	spans := []sourceParamSpan{
		{start: 1, end: 5, names: []string{"outer"}},
		{start: 1, end: 5, names: []string{"inner"}},
	}
	span, ambiguous := selectSourceParamSpan(spans, 3, "same.go")
	if span != nil || ambiguous != "same.go:3" {
		t.Fatalf("same-size spans = (%#v, %q), want ambiguous", span, ambiguous)
	}

	spans = []sourceParamSpan{
		{start: 1, end: 8, names: []string{"outer"}},
		{start: 2, end: 4, names: []string{"inner"}},
	}
	span, ambiguous = selectSourceParamSpan(spans, 3, "nested.go")
	if ambiguous != "" || span == nil || !reflect.DeepEqual(span.names, []string{"inner"}) {
		t.Fatalf("nested spans = (%#v, %q), want inner", span, ambiguous)
	}

	span, ambiguous = selectSourceParamSpan(spans, 20, "nested.go")
	if span != nil || ambiguous != "" {
		t.Fatalf("outside spans = (%#v, %q), want no match", span, ambiguous)
	}
}

func TestRouteSourceParamNameMissingFile(t *testing.T) {
	names, resolved, ambiguous := resolveSourceParamNames(reflect.ValueOf(routeTestSourceMissing))
	if names != nil || resolved || ambiguous != "" {
		t.Fatalf("missing source = (%#v, %t, %q), want unresolved", names, resolved, ambiguous)
	}
}

func TestRouteSourceParamNameTrimpathFallback(t *testing.T) {
	file := modulePath + "/a_paramNames.go"
	previousFile, fileLoaded := sourceParamFileCache.Load(file)
	sourceParamFileCache.Delete(file)
	t.Cleanup(func() {
		if fileLoaded {
			sourceParamFileCache.Store(file, previousFile)
		} else {
			sourceParamFileCache.Delete(file)
		}
	})
	spans, parsed := sourceSpansForFile(file)
	if !parsed || len(spans) == 0 {
		t.Fatalf("trimpath source fallback = (%d spans, %t), want parsed source", len(spans), parsed)
	}

	missing := modulePath + "/does-not-exist.go"
	previousMissing, missingLoaded := sourceParamFileCache.Load(missing)
	sourceParamFileCache.Delete(missing)
	t.Cleanup(func() {
		if missingLoaded {
			sourceParamFileCache.Store(missing, previousMissing)
		} else {
			sourceParamFileCache.Delete(missing)
		}
	})
	if spans, parsed := sourceSpansForFile(missing); parsed || len(spans) != 0 {
		t.Fatalf("missing trimpath source = (%d spans, %t), want unresolved", len(spans), parsed)
	}
}

func TestRouteLocalSourcePathWorkingDirectoryError(t *testing.T) {
	previous := sourceWorkingDir
	sourceWorkingDir = func() (string, error) { return "", fmt.Errorf("working directory unavailable") }
	t.Cleanup(func() { sourceWorkingDir = previous })
	file := modulePath + "/a_paramNames.go"
	if got := localSourcePath(file); got != file {
		t.Fatalf("localSourcePath on Getwd error = %q, want original %q", got, file)
	}
}

func TestRouteSourceParamNameDefensiveBranches(t *testing.T) {
	if names, resolved, ambiguous := resolveSourceParamNames(reflect.Value{}); names != nil ||
		resolved || ambiguous != "" {
		t.Fatalf("invalid source value = (%#v, %t, %q), want unresolved", names, resolved, ambiguous)
	}
	if names := sourceParamNames(&ast.FuncType{}); names != nil {
		t.Fatalf("parameterless source signature = %#v, want nil", names)
	}

	value := reflect.ValueOf(routeTestSourceNamed)
	file, line := runtime.FuncForPC(value.Pointer()).FileLine(value.Pointer())
	previous, loaded := sourceParamFileCache.Load(file)
	t.Cleanup(func() {
		if loaded {
			sourceParamFileCache.Store(file, previous)
		} else {
			sourceParamFileCache.Delete(file)
		}
	})

	sourceParamFileCache.Store(file, sourceParamFile{
		spans:  []sourceParamSpan{{start: line + 10, end: line + 20}},
		parsed: true,
	})
	if names, resolved, ambiguous := resolveSourceParamNames(value); names != nil ||
		resolved || ambiguous != "" {
		t.Fatalf("source line outside spans = (%#v, %t, %q), want unresolved",
			names, resolved, ambiguous)
	}

	sourceParamFileCache.Store(file, sourceParamFile{
		spans: []sourceParamSpan{
			{start: line, end: line, names: []string{"left"}},
			{start: line, end: line, names: []string{"right"}},
		},
		parsed: true,
	})
	names, resolved, ambiguous := resolveSourceParamNames(value)
	if names != nil || resolved || ambiguous == "" {
		t.Fatalf("ambiguous source line = (%#v, %t, %q), want ambiguous",
			names, resolved, ambiguous)
	}
}

func TestPathParamsPoolDropsLargeMaps(t *testing.T) {
	large := make(map[string]string, maxPooledPathParams+1)
	for i := range maxPooledPathParams + 1 {
		large[strconv.Itoa(i)] = "value"
	}
	releasePathParams(large)
	if len(large) != maxPooledPathParams+1 {
		t.Fatal("large path parameter map was cleared and pooled")
	}
	small := map[string]string{"id": "42"}
	releasePathParams(small)
	if len(small) != 0 {
		t.Fatal("small path parameter map was not cleared before pooling")
	}
}

func TestRouteRegistrationRejectsTooManySegments(t *testing.T) {
	e := routeTestNewEngine(t)
	path := "/" + strings.Repeat("a/", maxRoutePathSegments) + "a"
	panicValue := testRequirePanic(t, func() { e.dealPath(path) })
	if !strings.Contains(fmt.Sprint(panicValue), "cannot exceed 1024 segments") {
		t.Fatalf("deep route registration panic = %v", panicValue)
	}
}

func TestRouteDynamicMatchRejectsTooManySegments(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/root/:id", func() string { return "ok" })
	e.generateRoute()
	path := "/root" + strings.Repeat("/a", maxRoutePathSegments)
	handler := e.matchNode(methodGet, path)
	if handler != nil {
		t.Fatalf("dynamic route matched path with %d segments", len(strings.Split(path, "/"))-1)
	}
}

func TestRouteGoTestBinaryDetection(t *testing.T) {
	if !runningUnderGoTest() {
		t.Fatal("go test binary was not detected")
	}
}

func TestRouteNormalizeParamNames(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		count int
		want  []string
	}{
		{"exact", []string{"id", "count"}, 2, []string{"id", "count"}},
		{"padding", []string{"id"}, 3, []string{"id", "", ""}},
		{"empty slot", []string{"id", "", "count"}, 3, []string{"id", "", "count"}},
		{"truncation", []string{"a", "b", "c"}, 2, []string{"a", "b"}},
		{"all unnamed", nil, 2, []string{"", ""}},
		{"zero", nil, 0, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeParamNames(tt.names, tt.count)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("normalizeParamNames(%v, %d) = %v, want %v", tt.names, tt.count, got, tt.want)
			}
		})
	}
}

func TestRouteRejectsMissingBusinessParameterName(t *testing.T) {
	for _, name := range []string{"", "_"} {
		t.Run("name="+name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.paramNameResolver = func(reflect.Value) ([]string, bool, string) {
				return []string{name}, true, empty
			}
			e.register(methodGet, "/strict", func(id int) string { return "" })
			panicValue := testRequirePanic(t, e.generateRoute)
			if !strings.Contains(fmt.Sprint(panicValue), "has no usable name for parameter 0") {
				t.Fatalf("missing-name startup panic = %v", panicValue)
			}
		})
	}
}

func TestRouteAllowsSingleSelfDescribingStructWithoutName(t *testing.T) {
	type payload struct {
		Name string
	}
	e := routeTestNewEngine(t)
	e.register(methodGet, "/struct", func(payload) string { return "ok" })
	e.generateRoute()
	recorder := routeTestServe(e, http.MethodGet, "/struct?name=value")
	if recorder.Code != http.StatusOK || recorder.Body.String() != "ok" {
		t.Fatalf("self-describing struct response = (%d, %q)", recorder.Code, recorder.Body.String())
	}
}

func routeTestFunctionKey(t *testing.T, fn any) string {
	t.Helper()
	value := reflect.ValueOf(fn)
	fun := runtime.FuncForPC(value.Pointer())
	if fun == nil {
		t.Fatal("runtime function metadata is unavailable")
	}
	file, line := fun.FileLine(value.Pointer())
	return file + ":" + strconv.Itoa(line)
}

func TestRouteDWARFLookup(t *testing.T) {
	key := routeTestFunctionKey(t, routeTestDWARFNamed)
	tests := []struct {
		name      string
		index     map[string]dwarfParamNames
		want      []string
		resolved  bool
		ambiguous string
	}{
		{
			name:     "named entry",
			index:    map[string]dwarfParamNames{key: {names: []string{"id", "count"}}},
			want:     []string{"id", "count"},
			resolved: true,
		},
		{
			name:     "missing entry",
			index:    map[string]dwarfParamNames{},
			resolved: false,
		},
		{
			name:     "entry without names",
			index:    map[string]dwarfParamNames{key: {}},
			resolved: false,
		},
		{
			name:      "ambiguous entry",
			index:     map[string]dwarfParamNames{key: {ambiguous: true}},
			resolved:  false,
			ambiguous: key,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.dwarfIndex = tt.index
			names, resolved, ambiguous := e.lookupParamNamesDWARF(reflect.ValueOf(routeTestDWARFNamed))
			if resolved != tt.resolved || ambiguous != tt.ambiguous || !reflect.DeepEqual(names, tt.want) {
				t.Fatalf("DWARF lookup = (%v, %v, %q), want (%v, %v, %q)", names, resolved, ambiguous, tt.want, tt.resolved, tt.ambiguous)
			}
		})
	}
}

func TestRouteDWARFLookupCachesUnavailableDWARF(t *testing.T) {
	const executable = "route-test-executable"
	loads := 0
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return executable, nil
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(path string) (*dwarf.Data, error) {
		if path != executable {
			t.Fatalf("DWARF loader path = %q, want %q", path, executable)
		}
		loads++
		return nil, nil
	})

	e := routeTestNewEngine(t)
	value := reflect.ValueOf(routeTestDWARFNamed)
	for range 2 {
		names, resolved, ambiguous := e.lookupParamNamesDWARF(value)
		if names != nil || resolved || ambiguous != empty {
			t.Fatalf("DWARF lookup without debug data = (%v, %t, %q), want (nil, false, empty)",
				names, resolved, ambiguous)
		}
	}
	if loads != 1 {
		t.Fatalf("DWARF loader calls = %d, want 1 cached unavailable lookup", loads)
	}
	if e.dwarfIndex == nil || len(e.dwarfIndex) != 0 {
		t.Fatalf("cached DWARF index = %#v, want a non-nil empty map", e.dwarfIndex)
	}
	if e.dwarfIndexErr != nil {
		t.Fatalf("cached DWARF index error = %v, want nil for an absent container", e.dwarfIndexErr)
	}
}

func TestRouteDWARFLookupCachesReadError(t *testing.T) {
	const executable = "route-test-executable"
	loadErr := errors.New("DWARF read failed")
	loads := 0
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return executable, nil
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(string) (*dwarf.Data, error) {
		loads++
		return nil, loadErr
	})

	e := routeTestNewEngine(t)
	value := reflect.ValueOf(routeTestDWARFNamed)
	for range 2 {
		names, resolved, ambiguous := e.lookupParamNamesDWARF(value)
		if names != nil || resolved || ambiguous != empty {
			t.Fatalf("DWARF lookup after read error = (%v, %t, %q), want (nil, false, empty)",
				names, resolved, ambiguous)
		}
	}
	if loads != 1 {
		t.Fatalf("DWARF loader calls = %d, want 1 cached failed lookup", loads)
	}
	if !errors.Is(e.dwarfIndexErr, loadErr) {
		t.Fatalf("cached DWARF index error = %v, want %v", e.dwarfIndexErr, loadErr)
	}
}

func TestRouteDWARFIndexFromTestBinary(t *testing.T) {
	index := buildDWARFIndex()
	if index == nil {
		t.Skip("test binary has no readable DWARF; rebuild without -s or -w")
	}
	key := routeTestFunctionKey(t, routeTestDWARFNamed)
	entry, ok := index[key]
	if !ok {
		t.Fatalf("DWARF index has no entry for test handler at %s", key)
	}
	if entry.ambiguous {
		t.Fatalf("DWARF index marks test handler ambiguous at %s", key)
	}
	want := []string{"id", "count"}
	if len(entry.names) < len(want) || !reflect.DeepEqual(entry.names[:len(want)], want) {
		t.Fatalf("DWARF input names at %s = %v, want prefix %v", key, entry.names, want)
	}
}

func TestRouteOpenSelfDWARFRejectsUnreadableFiles(t *testing.T) {
	if got, err := openSelfDWARF(t.TempDir() + string(os.PathSeparator) + "missing.exe"); got != nil || err == nil {
		t.Fatalf("missing executable = (%v, %v), want nil data and a read error", got, err)
	}
	path := t.TempDir() + string(os.PathSeparator) + "not-an-executable"
	if err := os.WriteFile(path, []byte("not an executable"), 0o600); err != nil {
		t.Fatalf("write malformed executable fixture: %v", err)
	}
	if got, err := openSelfDWARF(path); got != nil || err != nil {
		t.Fatalf("malformed executable = (%v, %v), want (nil, nil) for an unknown container", got, err)
	}
}

func routeTestSourceNamed(id string, count int) string { return id }

func routeTestSourceUnnamed(string, int) string { return "ok" }

func routeTestSourceBlank(_ string, named int) int { return named }

func routeTestSourceClosure() func(string) string {
	return func(closureID string) string { return closureID }
}

//go:noinline
func routeTestDWARFNamed(id string, count int) string { return id }

func testRequirePanicMessage(t *testing.T, want string, fn func()) any {
	t.Helper()
	panicValue := testRequirePanic(t, fn)
	if message := fmt.Sprint(panicValue); !strings.Contains(message, want) {
		t.Fatalf("panic = %v, want substring %q", panicValue, want)
	}
	return panicValue
}

type routeTestMethodReceiver struct{}

func (*routeTestMethodReceiver) Lookup(id string) string { return id }

func routeTestGenericHandler[T any](value T) T { return value }

func routeTestMultipleReturns() (string, error) { return "value", nil }

func routeTestVariadicHandler(values ...string) {}

var routeTestTypedNilHandler func(string) string

type routeTestRecursiveResult struct {
	Value string                    `json:"value"`
	Next  *routeTestRecursiveResult `json:"next,omitempty"`
}

func routeTestRecursiveResultHandler() *routeTestRecursiveResult {
	return &routeTestRecursiveResult{
		Value: "root",
		Next:  &routeTestRecursiveResult{Value: "leaf"},
	}
}

func routeTestPointerChain() reflect.Type {
	output := reflect.TypeFor[int]()
	for range maxTypePointerDepth + 1 {
		output = reflect.PointerTo(output)
	}
	return output
}

func routeTestRecursivePointerReturnHandler() any {
	output := routeTestPointerChain()

	return reflect.MakeFunc(
		reflect.FuncOf(nil, []reflect.Type{output}, false),
		func([]reflect.Value) []reflect.Value { panic("recursive-pointer handler was invoked") },
	).Interface()
}

func routeTestRecursivePointerParameterHandler() any {
	input := routeTestPointerChain()
	return reflect.MakeFunc(
		reflect.FuncOf([]reflect.Type{input}, nil, false),
		func([]reflect.Value) []reflect.Value { panic("recursive-pointer handler was invoked") },
	).Interface()
}

// routeTestHandlerForParameterType builds a no-return handler with an exact
// business parameter type, including dynamic ambiguity fixtures.
func routeTestHandlerForParameterType(typ reflect.Type) any {
	return reflect.MakeFunc(
		reflect.FuncOf([]reflect.Type{typ}, nil, false),
		func([]reflect.Value) []reflect.Value { return nil },
	).Interface()
}

type routeTestExtendedWriter interface {
	http.ResponseWriter
	Extended()
}

func routeTestCountMismatchHandler(id string, count int) string { return id }

func TestRouteGroupJoinsPathSeparators(t *testing.T) {
	tests := []struct {
		prefix string
		path   string
		want   string
	}{
		{prefix: "", path: "users", want: "users"},
		{prefix: "/api", path: "users", want: "/api/users"},
		{prefix: "/api", path: "/users", want: "/api/users"},
		{prefix: "/api/", path: "/users", want: "/api/users"},
		{prefix: "/", path: "users", want: "/users"},
		{prefix: "/api", path: "", want: "/api"},
		{prefix: "/api/", path: "", want: "/api/"},
	}
	for _, tt := range tests {
		t.Run(tt.prefix+"+"+tt.path, func(t *testing.T) {
			if got := joinGroupPath(tt.prefix, tt.path); got != tt.want {
				t.Fatalf("joinGroupPath(%q, %q) = %q, want %q", tt.prefix, tt.path, got, tt.want)
			}
		})
	}
}

func TestRouteGroupVerbsUseJoinedPath(t *testing.T) {
	tests := []struct {
		name     string
		register func(RouteGroup, string, any)
	}{
		{name: "GET", register: func(g RouteGroup, path string, fn any) { g.Get(path, fn) }},
		{name: "HEAD", register: func(g RouteGroup, path string, fn any) { g.Head(path, fn) }},
		{name: "POST", register: func(g RouteGroup, path string, fn any) { g.Post(path, fn) }},
		{name: "PUT", register: func(g RouteGroup, path string, fn any) { g.Put(path, fn) }},
		{name: "PATCH", register: func(g RouteGroup, path string, fn any) { g.Patch(path, fn) }},
		{name: "DELETE", register: func(g RouteGroup, path string, fn any) { g.Delete(path, fn) }},
		{name: "OPTIONS", register: func(g RouteGroup, path string, fn any) { g.Options(path, fn) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			tt.register(e.group("/api/"), "users", func() {})
			if len(e.routeMetaSlice) != 1 {
				t.Fatalf("queued routes = %d, want 1", len(e.routeMetaSlice))
			}
			if got := e.routeMetaSlice[0].path; got != "/api/users" {
				t.Fatalf("registered path = %q, want /api/users", got)
			}
		})
	}
}

func TestRouteGenerationRejectsInvalidHandlers(t *testing.T) {
	receiver := &routeTestMethodReceiver{}
	tests := []struct {
		name string
		fn   any
		want string
	}{
		{"nil", nil, "invalid route handler"},
		{"non-function", 42, "invalid route handler"},
		{"typed nil", routeTestTypedNilHandler, "invalid route handler"},
		{"multiple returns", routeTestMultipleReturns, "at most one return value"},
		{"variadic", routeTestVariadicHandler, "variadic handlers are not supported"},
		{"method value", receiver.Lookup, "not supported: method value"},
		{"method expression", (*routeTestMethodReceiver).Lookup, "not supported: method expression"},
		{"generic instantiation", routeTestGenericHandler[int], "not supported: generic instantiation"},
		{"recursive pointer return", routeTestRecursivePointerReturnHandler(), "recursive pointer return type"},
		{"recursive pointer parameter", routeTestRecursivePointerParameterHandler(), "invalid handler parameter type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.register(methodGet, "/invalid", tt.fn)
			testRequirePanicMessage(t, tt.want, e.generateRoute)
			if e.routeMetaSlice == nil {
				t.Fatal("invalid handler cleared the registration queue")
			}
		})
	}
}

func TestRouteGenerationRejectsExplosiveFormPointerTree(t *testing.T) {
	typ := reflect.TypeFor[struct{}]()
	for range 16 {
		typ = reflect.StructOf([]reflect.StructField{
			{Name: "Left", Type: reflect.PointerTo(typ)},
			{Name: "Right", Type: reflect.PointerTo(typ)},
		})
	}
	e := routeTestNewEngine(t)
	e.register(methodGet, "/wide", routeTestHandlerForParameterType(typ))
	panicValue := testRequirePanicMessage(t, "invalid handler parameter type", e.generateRoute)
	if message := fmt.Sprint(panicValue); !strings.Contains(message, "form pointer expansion") {
		t.Fatalf("startup panic = %v, want pointer expansion rejection", panicValue)
	}
}

// TestRouteGenerationRejectsAmbiguousStructFields proves binding validation fails
// during startup, before a route can be frozen or serve a request.
func TestRouteGenerationRejectsAmbiguousStructFields(t *testing.T) {
	duplicate := correctnessBindDuplicateType()
	for _, tt := range []struct {
		name string
		typ  reflect.Type
		want []string
	}{
		{
			name: "duplicate exact tag",
			typ:  duplicate,
			want: []string{duplicate.String(), "First", "Second", "duplicate exact bind name"},
		},
		{
			name: "anonymous embedding",
			typ:  correctnessConflictType(),
			want: []string{"CorrectnessLeft.Shared", "CorrectnessRight.Shared", "shared"},
		},
		{
			name: "Unicode fold",
			typ:  reflect.TypeFor[CorrectnessBindUnicodeFoldConflict](),
			want: []string{"CorrectnessBindUnicodeFoldConflict", "K", "Kelvin", "case-folding"},
		},
		{
			name: "nested slice",
			typ:  reflect.SliceOf(duplicate),
			want: []string{duplicate.String(), "First", "Second"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.register(methodGet, "/ambiguous", routeTestHandlerForParameterType(tt.typ))
			panicValue := testRequirePanicMessage(t, "invalid handler parameter type", e.generateRoute)
			message := fmt.Sprint(panicValue)
			for _, want := range append([]string{"GET", "/ambiguous"}, tt.want...) {
				if !strings.Contains(message, want) {
					t.Errorf("startup panic = %v, want substring %q", panicValue, want)
				}
			}
			if e.routeMetaSlice == nil {
				t.Fatal("ambiguous handler cleared the registration queue")
			}
		})
	}
}

// TestRouteGenerationAllowsShallowStructDominance keeps the startup validator
// aligned with the low-level JSON promotion rule.
func TestRouteGenerationAllowsShallowStructDominance(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/shallow",
		routeTestHandlerForParameterType(reflect.TypeFor[CorrectnessShallow]()))
	e.generateRoute()
	if e.routeMetaSlice != nil {
		t.Fatal("successful generation did not release the registration queue")
	}
}

func TestRouteGenerationRejectsUnsupportedWritersAndSSE(t *testing.T) {
	tests := []struct {
		name   string
		method httpMethod
		fn     any
		want   string
	}{
		{
			name:   "concrete writer mismatch",
			method: methodGet,
			fn:     func(http.ResponseWriter, *httptest.ResponseRecorder) {},
			want:   "response writer type is not supported",
		},
		{
			name:   "extended writer interface mismatch",
			method: methodGet,
			fn:     func(routeTestExtendedWriter) {},
			want:   "response writer type is not supported",
		},
		{
			name:   "SSE on POST",
			method: methodPost,
			fn:     func(SSEWriter) {},
			want:   "SSEWriter is only supported on GET routes",
		},
		{
			name:   "SSE on HEAD",
			method: methodHead,
			fn:     func(SSEWriter) {},
			want:   "SSEWriter is only supported on GET routes",
		},
		{
			name:   "SSE with return value",
			method: methodGet,
			fn:     func(SSEWriter) string { return "not allowed" },
			want:   "SSE handler must not return a value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.register(tt.method, "/invalid", tt.fn)
			testRequirePanicMessage(t, tt.want, e.generateRoute)
		})
	}
}

func TestRouteGenerationAllowsRecursiveStructPointerReturn(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/recursive", routeTestRecursiveResultHandler)
	e.generateRoute()
	recorder := routeTestServe(e, http.MethodGet, "/recursive")
	if recorder.Code != http.StatusOK {
		t.Fatalf("recursive struct pointer status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get(contentType); got != applicationJsonCharset {
		t.Errorf("recursive struct pointer Content-Type = %q, want %q", got, applicationJsonCharset)
	}
	want := `{"value":"root","next":{"value":"leaf"}}`
	if got := recorder.Body.String(); got != want {
		t.Fatalf("recursive struct pointer body = %q, want %q", got, want)
	}
}

func TestRouteGenerationClassifiesSliceReturns(t *testing.T) {
	tests := []struct {
		name        string
		fn          any
		contentType string
		body        string
	}{
		{"bytes", func() []byte { return []byte("raw") }, textPlainCharset, "raw"},
		{"JSON", func() []int { return []int{1, 2} }, applicationJsonCharset, "[1,2]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.register(methodGet, "/slice", tt.fn)
			e.generateRoute()
			recorder := routeTestServe(e, http.MethodGet, "/slice")
			if recorder.Code != http.StatusOK || recorder.Body.String() != tt.body {
				t.Fatalf("slice response = (%d, %q), want (200, %q)", recorder.Code, recorder.Body.String(), tt.body)
			}
			if got := recorder.Header().Get(contentType); got != tt.contentType {
				t.Fatalf("slice Content-Type = %q, want %q", got, tt.contentType)
			}
		})
	}
}

func TestRouteUnsupportedReturnKindFailsWhenInvoked(t *testing.T) {
	e := routeTestNewEngine(t)
	e.register(methodGet, "/unsupported", func() chan int { return make(chan int) })

	e.generateRoute()
	recorder := routeTestServe(e, http.MethodGet, "/unsupported")
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != responseSerializationFailed {
		t.Fatalf("unsupported return response = (%d, %q), want (500, %q)",
			recorder.Code, recorder.Body.String(), responseSerializationFailed)
	}
}

// routeTestDWARFKey returns the runtime position used by the DWARF index.
func routeTestDWARFKey(fn any) string {
	value := reflect.ValueOf(fn)
	file, line := runtime.FuncForPC(value.Pointer()).FileLine(value.Pointer())
	return file + colon + strconv.Itoa(line)
}

func TestRouteGenerationRejectsUnreliableParameterNames(t *testing.T) {
	tests := []struct {
		name  string
		fn    any
		setup func(*testing.T, *engine, any)
		want  string
	}{
		{
			name: "DWARF names missing",
			fn:   routeTestCountMismatchHandler,
			setup: func(t *testing.T, e *engine, fn any) {
				e.dwarfIndex = map[string]dwarfParamNames{}
			},
			want: "no usable DWARF parameter names",
		},
		{
			name: "DWARF read error",
			fn:   routeTestCountMismatchHandler,
			setup: func(t *testing.T, e *engine, fn any) {
				e.dwarfIndex = map[string]dwarfParamNames{}
				e.dwarfIndexErr = errors.New("DWARF read failed")
			},
			want: "reading DWARF from the executable failed: DWARF read failed",
		},
		{
			name: "DWARF entry missing",
			fn:   routeTestCountMismatchHandler,
			setup: func(t *testing.T, e *engine, fn any) {
				e.dwarfIndex = map[string]dwarfParamNames{"missing.go:1": {names: []string{"id"}}}
			},
			want: "no usable DWARF parameter names",
		},
		{
			name: "DWARF ambiguity",
			fn:   routeTestCountMismatchHandler,
			setup: func(t *testing.T, e *engine, fn any) {
				e.dwarfIndex = map[string]dwarfParamNames{routeTestDWARFKey(fn): {ambiguous: true}}
			},
			want: "ambiguous parameter names",
		},
		{
			name: "DWARF count mismatch",
			fn:   routeTestCountMismatchHandler,
			setup: func(t *testing.T, e *engine, fn any) {
				e.dwarfIndex = map[string]dwarfParamNames{routeTestDWARFKey(fn): {names: []string{"id"}}}
			},
			want: "DWARF input parameter count mismatch: got 1 names for 2 handler parameters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.paramNameResolver = e.lookupParamNamesDWARF
			tt.setup(t, e, tt.fn)
			e.register(methodGet, "/names/:id", tt.fn)
			testRequirePanicMessage(t, tt.want, e.generateRoute)
		})
	}
}

var (
	routeTestMethodSink   httpMethod
	routeTestMethodOKSink bool
	routeTestPathSink     string
	routeTestMetaSink     []segmentMeta
	routeTestHandlerSink  *routeHandler
	routeTestParamsSink   *pathValueSource
	routeTestValueSink    string
	routeTestNamesSink    []string
	routeTestRouteErrSink error
)

func BenchmarkRouteMethodOf(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		routeTestMethodSink, routeTestMethodOKSink = methodOf("PATCH")
	}
	b.StopTimer()
	if !routeTestMethodOKSink || routeTestMethodSink != methodPatch {
		b.Fatalf("methodOf(PATCH) = (%v, %t), want (PATCH, true)", routeTestMethodSink, routeTestMethodOKSink)
	}
}

func BenchmarkRouteDealPath(b *testing.B) {
	e := newEngine()
	logTestStoreLogger(e, testDiscardLogger{})
	b.Cleanup(e.cancelStreams)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routeTestMetaSink, routeTestPathSink = e.dealPath(" //api///users//:id/ ")
	}
	b.StopTimer()
	if routeTestPathSink != "/api/users/:id" || len(routeTestMetaSink) != 3 {
		b.Fatalf("dealPath = (%q, %v), want normalized dynamic path", routeTestPathSink, routeTestMetaSink)
	}
}

func BenchmarkRouteStaticMatch(b *testing.B) {
	e := newEngine()
	logTestStoreLogger(e, testDiscardLogger{})
	b.Cleanup(e.cancelStreams)
	e.register(methodGet, "/api/users/me", routeTestNoArgHandler)
	e.generateRoute()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routeTestHandlerSink = e.matchNode(methodGet, "/api/users/me")
	}
	b.StopTimer()
	if routeTestHandlerSink == nil {
		b.Fatal("static route did not match")
	}
}

// BenchmarkRouteStaticNormalizeMatch measures the pooled non-normalized static probe.
func BenchmarkRouteStaticNormalizeMatch(b *testing.B) {
	e := newEngine()
	logTestStoreLogger(e, testDiscardLogger{})
	b.Cleanup(e.cancelStreams)
	e.register(methodGet, "/api/users/me", routeTestNoArgHandler)
	e.generateRoute()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		routeTestHandlerSink = e.matchNode(methodGet, "/api//users/me/")
	}
	b.StopTimer()
	if routeTestHandlerSink == nil {
		b.Fatal("normalized static route did not match")
	}
}

func BenchmarkRouteDynamicMatch(b *testing.B) {
	e := newEngine()
	logTestStoreLogger(e, testDiscardLogger{})
	b.Cleanup(e.cancelStreams)
	e.register(methodGet, "/api/users/:id/posts/:postID", routeTestNoArgHandler)
	e.generateRoute()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/api/users/42/posts/7", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routeTestHandlerSink, routeTestParamsSink, routeTestRouteErrSink = e.matchRequestNode(methodGet, request)
		if routeTestParamsSink != nil {
			routeTestValueSink = routeTestParamsSink.values[0]
			releasePathSource(routeTestParamsSink)
		}
	}
	b.StopTimer()
	if routeTestRouteErrSink != nil || routeTestHandlerSink == nil || routeTestValueSink != "42" {
		b.Fatalf("dynamic route = (%v, %v, %q), want handler and 42", routeTestHandlerSink, routeTestRouteErrSink, routeTestValueSink)
	}
}

func BenchmarkRouteMixedStaticDynamicMatch(b *testing.B) {
	e := newEngine()
	logTestStoreLogger(e, testDiscardLogger{})
	b.Cleanup(e.cancelStreams)
	e.register(methodGet, "/api/users/me", routeTestNoArgHandler)
	e.register(methodGet, "/api/users/:id/posts/:postID", routeTestNoArgHandler)
	e.generateRoute()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/api/users/42/posts/7", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		routeTestHandlerSink, routeTestParamsSink, routeTestRouteErrSink = e.matchRequestNode(methodGet, request)
		if routeTestParamsSink != nil {
			routeTestValueSink = routeTestParamsSink.values[0]
			releasePathSource(routeTestParamsSink)
		}
	}
	b.StopTimer()
	if routeTestRouteErrSink != nil || routeTestHandlerSink == nil || routeTestValueSink != "42" {
		b.Fatal("mixed static/dynamic route did not match")
	}
}

func BenchmarkRouteNormalizeParamNames(b *testing.B) {
	names := []string{"id", "", "count"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		routeTestNamesSink = normalizeParamNames(names, 4)
	}
	b.StopTimer()
	if !slices.Equal(routeTestNamesSink, []string{"id", "", "count", ""}) {
		b.Fatalf("normalizeParamNames = %v", routeTestNamesSink)
	}
}

//line missing_source.go:7
func routeTestSourceMissing(id string) string { return id }
