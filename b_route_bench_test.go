// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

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
