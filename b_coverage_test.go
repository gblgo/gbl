// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"debug/dwarf"
	"errors"
	"io"
	"net"
	"net/http"

	"os"
	"reflect"

	"runtime/debug"
	"strings"
	"sync"

	"syscall"
	"testing"

	"time"
)

type coreEdgeQueryCycle struct {
	Value string
	Next  *coreEdgeQueryCycle
}

type coreEdgeRecursiveA struct {
	B *coreEdgeRecursiveB
}

type coreEdgeRecursiveB struct {
	A *coreEdgeRecursiveA
}

type coreEdgePlainStruct struct {
	Value string
}

type coreEdgeMethodReceiver struct{}

func (coreEdgeMethodReceiver) Method() {}

func coreEdgePlainFunction(int) {}

type coreEdgeNarrowWriter interface {
	CoreEdgeNarrowWriter()
}

func coreEdgePointerType(depth int) reflect.Type {
	t := reflect.TypeFor[int]()
	for range depth {
		t = reflect.PointerTo(t)
	}
	return t
}

func TestCoreEdgeAcquireParamsGrowsAndClears(t *testing.T) {
	originalNew := paramsPool.New
	t.Cleanup(func() {
		paramsPool = sync.Pool{New: originalNew}
	})

	paramsPool = sync.Pool{New: func() any {
		params := make([]reflect.Value, 1, 1)
		params[0] = reflect.ValueOf("stale")
		return &params
	}}

	buf, params := acquireParams(16)
	if len(params) != 16 || cap(params) < 16 {
		t.Fatalf("acquireParams(16) length/capacity = %d/%d, want 16/at least 16", len(params), cap(params))
	}
	for i, value := range params {
		if value.IsValid() {
			t.Fatalf("params[%d] retained a value: %v", i, value)
		}
	}
	for i := range params {
		params[i] = reflect.ValueOf(i)
	}
	releaseParams(buf, params)
	if len(*buf) != len(params) {
		t.Fatalf("released slice length = %d, want %d", len(*buf), len(params))
	}
	for i, value := range *buf {
		if value.IsValid() {
			t.Fatalf("released params[%d] retained a value: %v", i, value)
		}
	}

	const pooledCapacity = 4
	const requestSize = 2
	paramsPool = sync.Pool{New: func() any {
		params := make([]reflect.Value, pooledCapacity, pooledCapacity)
		for i := range params {
			params[i] = reflect.ValueOf("stale")
		}
		return &params
	}}

	buf, params = acquireParams(requestSize)
	if len(params) != requestSize || cap(params) != pooledCapacity {
		t.Fatalf("acquireParams(%d) length/capacity = %d/%d, want %d/%d",
			requestSize, len(params), cap(params), requestSize, pooledCapacity)
	}
	for i, value := range params {
		if value.IsValid() {
			t.Fatalf("acquired params[%d] retained a value: %v", i, value)
		}
	}
	for i := range params {
		params[i] = reflect.ValueOf(i)
	}
	releaseParams(buf, params)
	if len(*buf) != len(params) {
		t.Fatalf("released slice length = %d, want %d", len(*buf), len(params))
	}
	for i, value := range *buf {
		if value.IsValid() {
			t.Fatalf("released backing[%d] retained a value: %v", i, value)
		}
	}
}

func TestCoreEdgeParamsPoolDropsOversizedSlice(t *testing.T) {
	originalNew := paramsPool.New
	paramsPool = sync.Pool{New: func() any {
		params := make([]reflect.Value, 0, 1)
		return &params
	}}
	t.Cleanup(func() { paramsPool = sync.Pool{New: originalNew} })

	buf, params := acquireParams(maxPooledParamsCapacity + 1)
	if cap(params) < maxPooledParamsCapacity+1 {
		t.Fatalf("acquired params capacity = %d, want at least %d", cap(params), maxPooledParamsCapacity+1)
	}
	params[0] = reflect.ValueOf("request value")
	releaseParams(buf, params)
	if params[0].IsValid() {
		t.Fatal("oversized params slice retained a request value")
	}

	probeBuf, probe := acquireParams(1)
	defer releaseParams(probeBuf, probe)
	if cap(probe) != 1 {
		t.Fatalf("pool reused oversized params capacity %d, want bounded capacity 1", cap(probe))
	}
}

func TestCoreEdgeAppendStructQueryKeysVisitedAndDeref(t *testing.T) {
	keys := make(requestKeySet)
	visited := make(map[reflect.Type]bool)
	cycleType := reflect.TypeFor[coreEdgeQueryCycle]()
	appendStructQueryKeys(keys, cycleType, visited)
	appendStructQueryKeys(keys, cycleType, visited)
	if _, ok := keys["value"]; !ok || len(keys) != 1 {
		t.Fatalf("cycle query keys = %v, want only value", keys)
	}

	appendStructQueryKeys(keys, coreEdgePointerType(maxTypePointerDepth+1), visited)
	if len(keys) != 1 {
		t.Fatalf("over-deep type changed query keys: %v", keys)
	}

	deepFieldType := reflect.StructOf([]reflect.StructField{{
		Name: "Deep",
		Type: coreEdgePointerType(maxTypePointerDepth + 1),
	}})
	appendStructQueryKeys(keys, deepFieldType, visited)
	if _, ok := keys["deep"]; ok {
		t.Fatalf("over-deep field was added to query keys: %v", keys)
	}
}

func TestCoreEdgeIsRecursiveStructCachesResult(t *testing.T) {
	if isRecursiveStruct(reflect.TypeFor[int]()) {
		t.Fatal("non-struct type was reported as recursive")
	}
	if isRecursiveStruct(coreEdgePointerType(maxTypePointerDepth + 1)) {
		t.Fatal("over-deep pointer type was reported as recursive")
	}

	typ := reflect.TypeFor[coreEdgeRecursiveA]()
	recursiveStructCache.Delete(typ)
	if !isRecursiveStruct(typ) {
		t.Fatal("indirectly recursive struct was reported as non-recursive")
	}
	cached, ok := recursiveStructCache.Load(typ)
	if !ok || cached.(bool) != true {
		t.Fatalf("recursive cache entry = (%v, %t), want (true, true)", cached, ok)
	}
	if !isRecursiveStruct(typ) {
		t.Fatal("cached recursive result changed")
	}

	plainType := reflect.TypeFor[coreEdgePlainStruct]()
	recursiveStructCache.Delete(plainType)
	if isRecursiveStruct(plainType) {
		t.Fatal("plain struct was reported as recursive")
	}
	cached, ok = recursiveStructCache.Load(plainType)
	if !ok || cached.(bool) != false {
		t.Fatalf("non-recursive cache entry = (%v, %t), want (false, true)", cached, ok)
	}
	if isRecursiveStruct(plainType) {
		t.Fatal("cached non-recursive result changed")
	}
}

func TestCoreEdgeLowerFirstBoundaries(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "", want: ""},
		{input: "Name", want: "name"},
		{input: "name", want: "name"},
		{input: "1Name", want: "1Name"},
		{input: "Éclair", want: "éclair"},
		{input: "ǅTEST", want: "ǆTEST"},
		{input: string([]byte{0xff, 'A'}), want: string([]byte{0xff, 'A'})},
	}
	for _, tt := range tests {
		if got := lowerFirst(tt.input); got != tt.want {
			t.Errorf("lowerFirst(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestBuildBindPlanRejectsRawRequest(t *testing.T) {
	_, err := buildBindPlan(reflect.FuncOf([]reflect.Type{requestType}, nil, false))
	if err == nil || !strings.Contains(err.Error(), "use *gbl.Context accessors") {
		t.Fatalf("raw Request binding error = %v, want Context accessor guidance", err)
	}
}

func TestBindPlanMissingFileName(t *testing.T) {
	plan := bindPlan{
		types:   []reflect.Type{fileHeaderPtr},
		classes: []paramClass{classFiles},
	}
	if index, missing := plan.missingParamName([]string{""}); !missing || index != 0 {
		t.Fatalf("missing file parameter name = (%d, %t), want (0, true)", index, missing)
	}
	if _, missing := plan.missingParamName([]string{"upload"}); missing {
		t.Fatal("named file parameter reported missing")
	}
}

func TestCoreEdgeInjectedParametersSpecialAndDefensiveBranches(t *testing.T) {
	t.Run("SSE", func(t *testing.T) {
		stream := &sseWriter{}
		plan := bindPlan{
			types:   []reflect.Type{sseWriterType},
			classes: []paramClass{classSSE},
		}
		c := &Context{sse: stream, rh: &routeHandler{plan: plan, paramNames: []string{"stream"}}}
		params := make([]reflect.Value, 1)
		if err := injectedParameters(c, nil, nil, nil, false, params); err != nil {
			t.Fatalf("injectedParameters() error = %v", err)
		}
		if got := params[0].Interface(); got != stream {
			t.Fatalf("injected SSE writer = %p, want %p", got, stream)
		}
	})

	t.Run("files error", func(t *testing.T) {
		plan := bindPlan{
			types:   []reflect.Type{reflect.TypeFor[string]()},
			classes: []paramClass{classFiles},
		}
		c := &Context{rh: &routeHandler{plan: plan, paramNames: []string{"upload"}}}
		err := injectedParameters(c, nil, nil, nil, false, make([]reflect.Value, 1))
		if err == nil || !strings.Contains(err.Error(), "unsupported file parameter type") {
			t.Fatalf("injectedParameters() error = %v, want unsupported file type", err)
		}
	})

}

func TestCoreEdgeBindFormParameterDepthAndMissingScalarPointer(t *testing.T) {
	src := &nameSources{}
	dst := reflect.New(reflect.TypeFor[*int]()).Elem()
	err := bindFormParameterInto(dst, "value", src, maxTypePointerDepth, &formBindState{})
	if err == nil || !strings.Contains(err.Error(), "recursive pointer type") {
		t.Fatalf("bindFormParameterInto() error = %v, want pointer depth error", err)
	}

	got, err := bindFormParameterState(reflect.TypeFor[*int](), "missing", src, &formBindState{})
	if err != nil {
		t.Fatalf("bindFormParameterState(missing) error = %v", err)
	}
	if !got.IsValid() || got.Type() != reflect.TypeFor[*int]() || !got.IsNil() {
		t.Fatalf("missing scalar pointer = %v, want a valid nil *int", got)
	}

	fileSrc := &nameSources{files: filesMap{"missing": nil}}
	got, err = bindFormParameterState(reflect.TypeFor[*int](), "missing", fileSrc, &formBindState{})
	if err != nil {
		t.Fatalf("bindFormParameterState(file-only scalar) error = %v", err)
	}
	if !got.IsValid() || got.Type() != reflect.TypeFor[*int]() || !got.IsNil() {
		t.Fatalf("file-only scalar pointer = %v, want a valid nil *int", got)
	}

	fileSrc = &nameSources{files: filesMap{"upload": nil}}
	fileValue, err := bindFormParameterState(fileHeaderPtr, "upload", fileSrc, &formBindState{})
	if err != nil {
		t.Fatalf("bindFormParameterState(file) error = %v", err)
	}
	if !fileValue.IsValid() || fileValue.Type() != fileHeaderPtr || !fileValue.IsNil() {
		t.Fatalf("missing file pointer = %v, want a valid nil *multipart.FileHeader", fileValue)
	}
}

func TestCoreEdgeBindFileHeadersDefault(t *testing.T) {
	_, err := bindFileHeaders(reflect.TypeFor[string](), nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported file parameter type") {
		t.Fatalf("bindFileHeaders() error = %v, want unsupported file type", err)
	}
}

func TestCoreEdgeBindTextValueDepthAndEmptyValues(t *testing.T) {
	_, err := bindTextValueDepth(reflect.TypeFor[**int](), []string{"1"},
		maxTypePointerDepth-1)
	if err == nil || !strings.Contains(err.Error(), "recursive pointer type") {
		t.Fatalf("bindTextValueDepth() error = %v, want pointer depth error", err)
	}

	tests := []struct {
		name   string
		typ    reflect.Type
		values []string
		want   any
	}{
		{name: "missing scalar", typ: reflect.TypeFor[int](), want: int(0)},
		{name: "missing scalar pointer", typ: reflect.TypeFor[*int](), want: (*int)(nil)},
		{name: "empty string", typ: reflect.TypeFor[string](), values: []string{""}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := bindTextValueDepth(tt.typ, tt.values, 0)
			if err != nil {
				t.Fatalf("bindTextValueDepth() error = %v", err)
			}
			if value := got.Interface(); !reflect.DeepEqual(value, tt.want) {
				t.Fatalf("bindTextValueDepth() = %#v, want %#v", value, tt.want)
			}
		})
	}
}

func TestCoreEdgeHasNonWhitespaceUsesJSONWhitespaceOnly(t *testing.T) {
	if hasNonWhitespace([]byte(" \t\r\n")) {
		t.Fatal("JSON whitespace was reported as non-whitespace")
	}
	if !hasNonWhitespace([]byte("\u00a0")) {
		t.Fatal("Unicode whitespace was treated as JSON whitespace")
	}
}

func TestCoreEdgeEqualMethodNameRejectsDifferentLengths(t *testing.T) {
	if equalMethodName("GET", "GETS") {
		t.Fatal("equalMethodName accepted strings with different lengths")
	}
}

func TestCoreEdgeIsMethodExpressionBranches(t *testing.T) {
	var nilFunction func(int)
	if isMethodExpression(reflect.ValueOf(nilFunction), reflect.TypeOf(nilFunction)) {
		t.Fatal("nil function was reported as a method expression")
	}
	if isMethodExpressionName("len", reflect.TypeFor[int]()) {
		t.Fatal("unqualified builtin name was reported as a method expression")
	}
	receiverType := reflect.TypeFor[v3]()
	receiverPackage := receiverType.PkgPath()
	methodNameTests := []struct {
		name     string
		function string
		want     bool
	}{
		{name: "dotted package ordinary function", function: "example.com/foo.v3.H", want: false},
		{name: "same type name in another package", function: "example.com/other.v3.H", want: false},
		{name: "unqualified receiver", function: "v3.Method", want: false},
		{name: "value receiver", function: receiverPackage + ".v3.Method", want: true},
		{name: "pointer receiver", function: receiverPackage + ".(*v3).Method", want: true},
	}
	for _, tt := range methodNameTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isMethodExpressionName(tt.function, receiverType); got != tt.want {
				t.Fatalf("isMethodExpressionName(%q) = %t, want %t", tt.function, got, tt.want)
			}
		})
	}
	if isMethodExpression(reflect.ValueOf(coreEdgePlainFunction), reflect.TypeOf(coreEdgePlainFunction)) {
		t.Fatal("ordinary package function was reported as a method expression")
	}
	if isMethodExpression(reflect.ValueOf(coreEdgeNoArg), reflect.TypeOf(coreEdgeNoArg)) {
		t.Fatal("zero-argument function was reported as a method expression")
	}

	method := reflect.ValueOf(coreEdgeMethodReceiver.Method)
	if !isMethodExpression(method, method.Type()) {
		t.Fatal("method expression was not recognized")
	}
	deepReceiverType := reflect.FuncOf([]reflect.Type{
		coreEdgePointerType(maxTypePointerDepth + 1),
	}, nil, false)
	if isMethodExpression(method, deepReceiverType) {
		t.Fatal("method expression with an over-deep receiver was recognized")
	}
}

type v3 struct{}

func coreEdgeNoArg() {}

func TestCoreEdgeParamNameLookupNilFunction(t *testing.T) {
	var nilFunction func(int)
	value := reflect.ValueOf(nilFunction)
	e := &engine{dwarfIndex: map[string]dwarfParamNames{
		"unused": {names: []string{"unused"}},
	}}
	names, resolved, ambiguous := e.lookupParamNamesDWARF(value)
	if names != nil || resolved || ambiguous != "" {
		t.Fatalf("lookupParamNamesDWARF(nil) = (%v, %t, %q), want (nil, false, empty)",
			names, resolved, ambiguous)
	}
}

func TestCoreEdgeFindOverlappingRouteNilAndVariableStatic(t *testing.T) {
	if found, path := findOverlappingRoute(nil, nil, 0); found || path != "" {
		t.Fatalf("findOverlappingRoute(nil) = (%t, %q), want (false, empty)", found, path)
	}

	root := newNode()
	terminal := newNode()
	terminal.exist = true
	terminal.path = "/users"
	root.staticNode["users"] = terminal
	found, path := findOverlappingRoute(root, []segmentMeta{{
		segment: ":id", isVar: true, paramName: "id",
	}}, 0)
	if !found || path != "/users" {
		t.Fatalf("variable/static overlap = (%t, %q), want (true, /users)", found, path)
	}
}

func TestCoreEdgeReleaseSegmentsOverCapacity(t *testing.T) {
	buf := new([]string)
	segments := make([]string, maxPooledPathSegments+1)
	for i := range segments {
		segments[i] = "retained"
	}
	releaseSegments(buf, segments)
	for i, segment := range segments {
		if segment != "" {
			t.Fatalf("released segments[%d] = %q, want empty", i, segment)
		}
	}
	if *buf != nil {
		t.Fatalf("over-capacity slice was pooled: %v", *buf)
	}
}

func TestCoreEdgeSearchNodeNilAndNonTerminal(t *testing.T) {
	if got := searchNode(nil, "", 0, 0); got != nil {
		t.Fatalf("searchNode(nil) = %v, want nil", got)
	}
	root := newNode()
	root.handler = &routeHandler{}
	if got := searchNode(root, "", 0, 0); got != nil {
		t.Fatalf("searchNode(non-terminal) = %v, want nil", got)
	}
	if got := searchNode(root, "/a", 0, maxRoutePathSegments); got != nil {
		t.Fatalf("searchNode(excessive depth) = %v, want nil", got)
	}
}

func TestCoreEdgePathValuePoolAndFillBoundaries(t *testing.T) {
	releasePathSource(nil)
	source := acquirePathSource(make([]pathParam, maxPooledPathValues+1))
	if len(source.values) != maxPooledPathValues+1 {
		t.Fatalf("acquired path values length = %d, want %d", len(source.values), maxPooledPathValues+1)
	}
	source.values[0] = "retained"
	releasePathSource(source)
	if source.values[0] != "" {
		t.Fatal("released path values retained request data")
	}
	fillPathValues([]pathParam{{name: "id", index: 2}}, "/a/b", []string{""})
}

func TestCoreEdgeServeHTTPCommitsStagedStatusWhenHandlerSkipped(t *testing.T) {
	e := routeTestNewEngine(t)
	handlerCalled := false
	e.register(methodGet, "/core-edge-abort", func() { handlerCalled = true })
	e.use(func(c *Context) {
		c.writer.WriteHeader(http.StatusAccepted)
		c.AbortWithStatusString(http.StatusConflict, "")
	})
	e.generateRoute()

	recorder := routeTestServe(e, http.MethodGet, "/core-edge-abort")
	if handlerCalled {
		t.Fatal("business handler ran after middleware aborted")
	}
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusAccepted)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", recorder.Body.String())
	}
}
func coverageSeamReplace[T any](t *testing.T, seam *T, replacement T) {
	t.Helper()
	original := *seam
	*seam = replacement
	t.Cleanup(func() { *seam = original })
}

func TestCoverageSeamBannerReadBuildInfoFailure(t *testing.T) {
	coverageSeamReplace(t, &readBuildInfo, func() (*debug.BuildInfo, bool) {
		return nil, false
	})
	if got := bannerVersion(); got != versionDevel {
		t.Fatalf("bannerVersion() = %q, want %q", got, versionDevel)
	}
}

type coverageSeamGzipWriter struct {
	writeErr error
	closeErr error
	calls    []string
	body     []byte
}

func (w *coverageSeamGzipWriter) Write(p []byte) (int, error) {
	w.calls = append(w.calls, "write")
	w.body = append(w.body, p...)
	return len(p), w.writeErr
}

func (w *coverageSeamGzipWriter) Close() error {
	w.calls = append(w.calls, "close")
	return w.closeErr
}

func TestCoverageSeamWriteGzipAndClose(t *testing.T) {
	writeFailure := errors.New("gzip write failed")
	closeFailure := errors.New("gzip close failed")
	tests := []struct {
		name      string
		writeErr  error
		closeErr  error
		wantWrite error
		wantClose error
	}{
		{name: "success"},
		{name: "write failure", writeErr: writeFailure, wantWrite: writeFailure},
		{name: "close failure", closeErr: closeFailure, wantClose: closeFailure},
		{name: "both failures", writeErr: writeFailure, closeErr: closeFailure, wantWrite: writeFailure, wantClose: closeFailure},
	}
	body := []byte("gzip payload")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer := &coverageSeamGzipWriter{writeErr: tt.writeErr, closeErr: tt.closeErr}
			writeErr, closeErr := writeGzipAndClose(writer, body)
			if !errors.Is(writeErr, tt.wantWrite) {
				t.Errorf("Write error = %v, want %v", writeErr, tt.wantWrite)
			}
			if !errors.Is(closeErr, tt.wantClose) {
				t.Errorf("Close error = %v, want %v", closeErr, tt.wantClose)
			}
			if got := strings.Join(writer.calls, ","); got != "write,close" {
				t.Errorf("gzip calls = %q, want write followed by close", got)
			}
			if string(writer.body) != string(body) {
				t.Errorf("gzip input = %q, want %q", writer.body, body)
			}
		})
	}
}

func TestCoverageSeamRunClosedListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("create closed-listener fixture: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener fixture: %v", err)
	}
	e := routeTestNewEngine(t)
	e.netListen = func(string, string) (net.Listener, error) {
		return listener, nil
	}

	registered := make(chan chan<- os.Signal, 1)
	notified := make(chan []os.Signal, 1)
	stopped := make(chan chan<- os.Signal, 1)
	e.signalNotify = func(stop chan<- os.Signal, sig ...os.Signal) {
		registered <- stop
		notified <- append([]os.Signal(nil), sig...)
	}
	e.signalStop = func(stop chan<- os.Signal) { stopped <- stop }

	e.cfg.Port = routeTestPort(address)
	panicValue := testRequirePanic(t, e.run)
	serveErr, ok := panicValue.(error)
	if !ok || !errors.Is(serveErr, net.ErrClosed) {
		t.Fatalf("Run panic = %#v, want a closed-listener error", panicValue)
	}
	if !errors.Is(e.streamCtx.Err(), context.Canceled) {
		t.Fatal("abnormal Serve exit did not cancel stream context")
	}
	e.hijacks.mu.Lock()
	hijacksClosed := e.hijacks.closed
	e.hijacks.mu.Unlock()
	if !hijacksClosed {
		t.Fatal("abnormal Serve exit did not close the hijack registry")
	}
	if got := e.runState.Load(); got != runStateStopped {
		t.Errorf("Run state = %d, want runStateStopped", got)
	}
	select {
	case <-e.startDone:
	default:
		t.Fatal("Run did not release startup waiters")
	}
	e.startMu.Lock()
	server := e.server
	e.startMu.Unlock()
	if server == nil {
		t.Fatal("Run did not publish the server before Serve")
	}
	_ = server.Close()

	gotSignals := testWait(t, notified, "signal notification")
	wantSignals := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if len(gotSignals) != len(wantSignals) {
		t.Fatalf("signal.Notify signals = %v, want %v", gotSignals, wantSignals)
	}
	for i, want := range wantSignals {
		if gotSignals[i] != want {
			t.Errorf("signal.Notify signal %d = %v, want %v", i, gotSignals[i], want)
		}
	}
	wantStop := testWait(t, registered, "registered signal channel")
	if got := testWait(t, stopped, "signal cleanup"); got != wantStop {
		t.Fatal("signal.Stop received a different channel")
	}
}

func TestCoverageSeamRunSignalShutdownTimeoutForcesClose(t *testing.T) {
	e := routeTestNewEngine(t)
	e.shutdownGracePeriod = 20 * time.Millisecond
	registered := make(chan chan<- os.Signal, 1)
	notified := make(chan []os.Signal, 1)
	stopped := make(chan chan<- os.Signal, 1)
	e.signalNotify = func(stop chan<- os.Signal, sig ...os.Signal) {
		registered <- stop
		notified <- append([]os.Signal(nil), sig...)
	}
	e.signalStop = func(stop chan<- os.Signal) { stopped <- stop }

	listener := routeTestHoldListener(t)
	routeTestInjectListener(t, e, listener)

	e.cfg.Port = routeTestPort(listener.Addr().String())
	logger := &logTestCaptureLogger{}
	logTestStoreLogger(e, logger)
	requestEntered := make(chan struct{})
	requestCanceled := make(chan struct{})
	e.register(methodGet, "/slow", func(c *Context) {
		close(requestEntered)
		<-c.Context().Done()
		close(requestCanceled)
	})

	owned, peer := net.Pipe()
	t.Cleanup(func() {
		_ = owned.Close()
		_ = peer.Close()
	})
	if _, ok := e.hijacks.track(owned); !ok {
		t.Fatal("failed to track hijacked connection")
	}
	runDone := make(chan struct{})
	var runPanic any
	go func() {
		defer close(runDone)
		runPanic = testCapturePanic(e.run)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testAsyncTimeout)
		defer cancel()
		_ = e.shutdown(ctx)
		e.startMu.Lock()
		server := e.server
		e.startMu.Unlock()
		if server != nil {
			_ = server.Close()
		}
		_ = listener.Close()
		e.hijacks.closeAll()
		testWait(t, runDone, "Run cleanup")
	})

	testWait(t, e.startDone, "server publication")
	e.startMu.Lock()
	server := e.server
	e.startMu.Unlock()
	if server == nil {
		testWait(t, runDone, "failed Run exit")
		t.Fatalf("Run exited before serving: %v", runPanic)
	}
	gotSignals := testWait(t, notified, "signal notification")
	wantSignals := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if len(gotSignals) != len(wantSignals) || gotSignals[0] != wantSignals[0] || gotSignals[1] != wantSignals[1] {
		t.Fatalf("signal.Notify signals = %v, want %v", gotSignals, wantSignals)
	}
	signals := testWait(t, registered, "registered signal channel")

	client := routeTestHTTPClient(t)
	client.Timeout = 0
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+listener.Addr().String()+"/slow", nil)
	if err != nil {
		t.Fatalf("create slow request: %v", err)
	}
	requestResult := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		requestResult <- err
	}()
	testWait(t, requestEntered, "active request")
	if err := requestCtx.Err(); err != nil {
		t.Fatalf("slow request context canceled before signal injection: %v", err)
	}

	signals <- syscall.SIGTERM
	testWait(t, requestCanceled, "forced request-context cancellation")
	testWait(t, runDone, "Run after forced shutdown")
	if runPanic != nil {
		t.Fatalf("Run panicked after forced shutdown: %v", runPanic)
	}
	if err := testWait(t, requestResult, "client request exit"); err == nil {
		t.Fatal("active request succeeded after its connection was force-closed")
	}
	if got := testWait(t, stopped, "signal cleanup"); got != signals {
		t.Fatal("signal.Stop received a different channel")
	}

	if err := peer.SetReadDeadline(time.Now().Add(testAsyncTimeout)); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("set hijacked-connection read deadline: %v", err)
	}
	buffer := make([]byte, 1)
	n, readErr := peer.Read(buffer)
	if n != 0 || !errors.Is(readErr, io.EOF) {
		t.Fatalf("hijacked connection read after forced shutdown = (%d, %v), want (0, EOF)", n, readErr)
	}

	foundWarning := false
	for _, record := range logger.records {
		if record.level != "WARN" || record.msg != "graceful shutdown failed; forcing connections closed" {
			continue
		}
		foundWarning = true
		if len(record.kv) != 2 || record.kv[0] != "error" {
			t.Errorf("shutdown warning fields = %v, want error field", record.kv)
			continue
		}
		shutdownErr, ok := record.kv[1].(error)
		if !ok || !errors.Is(shutdownErr, context.DeadlineExceeded) {
			t.Errorf("shutdown warning error = %#v, want context deadline exceeded", record.kv[1])
		}
	}
	if !foundWarning {
		t.Fatal("signal-triggered shutdown timeout did not log forced closure")
	}
}

func TestCoverageSeamDWARFExecutableError(t *testing.T) {
	executableFailure := errors.New("executable lookup failed")
	loaderCalled := false
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return "", executableFailure
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(string) (*dwarf.Data, error) {
		loaderCalled = true
		return nil, nil
	})
	if got, err := buildDWARFIndexFor(nil); got != nil || !errors.Is(err, executableFailure) {
		t.Fatalf("DWARF index after executable error = (%v, %v), want (nil, %v)", got, err, executableFailure)
	}
	if loaderCalled {
		t.Fatal("DWARF loader ran after executable lookup failed")
	}
}

func TestCoverageSeamDWARFLoaderNil(t *testing.T) {
	const executable = "coverage-seam-executable"
	var loadedPath string
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return executable, nil
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(path string) (*dwarf.Data, error) {
		loadedPath = path
		return nil, nil
	})
	if got, err := buildDWARFIndexFor(nil); got != nil || err != nil {
		t.Fatalf("DWARF index without loader data = (%v, %v), want (nil, nil)", got, err)
	}
	if loadedPath != executable {
		t.Fatalf("DWARF loader path = %q, want %q", loadedPath, executable)
	}
}

func TestCoverageSeamDWARFLoaderError(t *testing.T) {
	const executable = "coverage-seam-executable"
	loadErr := errors.New("DWARF read failed")
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return executable, nil
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(path string) (*dwarf.Data, error) {
		return nil, loadErr
	})
	if got, err := buildDWARFIndexFor(nil); got != nil || !errors.Is(err, loadErr) {
		t.Fatalf("DWARF index after loader error = (%v, %v), want (nil, %v)", got, err, loadErr)
	}
}

func TestCoverageSeamDWARFLoaderData(t *testing.T) {
	data, positions := dwarfTestBuildFixture(t)
	key := positions.functions["named"]
	const executable = "coverage-seam-executable"
	var loadedPath string
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return executable, nil
	})
	coverageSeamReplace(t, &selfDWARFLoader, func(path string) (*dwarf.Data, error) {
		loadedPath = path
		return data, nil
	})
	index, err := buildDWARFIndexFor(map[string]struct{}{key: {}})
	if err != nil {
		t.Fatalf("targeted DWARF index error = %v, want nil", err)
	}
	if loadedPath != executable {
		t.Fatalf("DWARF loader path = %q, want %q", loadedPath, executable)
	}
	if len(index) != 1 {
		t.Fatalf("targeted DWARF index has %d entries, want 1: %v", len(index), index)
	}
	dwarfTestCheckEntry(t, index, key, []string{"first", "", "third"}, false)
}

func TestCoverageSeamCompressWriteFailure(t *testing.T) {
	failure := errors.New("injected gzip failure")
	writeAndClose := func(io.WriteCloser, []byte) (error, error) { return failure, nil }
	body := strings.Repeat("compressible failure payload", 100)
	e := mwTestNewEngine(t, func() string { return body }, compress(DefaultCompression, writeAndClose))
	recorder := mwTestGzipResponse(e, encodingGzip)
	mwTestRequirePlainBody(t, recorder, []byte(body))
	if got := recorder.Header().Get(contentEncoding); got != empty {
		t.Fatalf("Content-Encoding = %q, want empty after gzip failure", got)
	}
}
