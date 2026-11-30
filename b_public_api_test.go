package gbl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type publicTestLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *publicTestLogger) Info(msg string, kv ...any) {
	l.append("INFO", msg, kv)
}

func (l *publicTestLogger) Warn(msg string, kv ...any) {
	l.append("WARN", msg, kv)
}

func (l *publicTestLogger) Error(msg string, kv ...any) {
	l.append("ERROR", msg, kv)
}

func (l *publicTestLogger) Print(msg string, kv ...any) {
	l.append("PRINT", msg, kv)
}

func (l *publicTestLogger) append(level, msg string, kv []any) {
	l.mu.Lock()
	l.lines = append(l.lines, logLine(level, msg, kv))
	l.mu.Unlock()
}

func publicTestUseDefaultEngine(t *testing.T) *engine {
	t.Helper()
	previous := defaultEngine
	e := newEngine()
	defaultEngine = e
	t.Cleanup(func() {
		e.cancelStreams()
		defaultEngine = previous
	})
	return e
}

func TestPublicSizeSettersOnlyOnce(t *testing.T) {
	publicTestUseDefaultEngine(t)
	oldBodyLimit := maxBodySize.Load()
	oldFileLimit := maxFileMemory.Load()
	oldUploadLimit := maxUploadFileSize.Load()
	t.Cleanup(func() {
		maxBodySize.Store(oldBodyLimit)
		maxFileMemory.Store(oldFileLimit)
		maxUploadFileSize.Store(oldUploadLimit)
	})

	tests := []struct {
		name string
		set  func(ByteSize)
	}{
		{name: "SetMaxBodySize", set: SetMaxBodySize},
		{name: "SetMaxFileSize", set: SetMaxFileSize},
		{name: "SetMaxUploadFileSize", set: SetMaxUploadFileSize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.set(1)
			recovered := testRequirePanic(t, func() { tt.set(2) })
			if recovered != "gbl."+tt.name+" may only be called once" {
				t.Fatalf("second %s panic = %#v", tt.name, recovered)
			}
		})
	}
}

func TestPublicRegistrationConfigurationAndMiddleware(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	logger := &publicTestLogger{}
	oldBodyLimit := maxBodySize.Load()
	oldFileLimit := maxFileMemory.Load()
	oldUploadLimit := maxUploadFileSize.Load()
	t.Cleanup(func() {
		maxBodySize.Store(oldBodyLimit)
		maxFileMemory.Store(oldFileLimit)
		maxUploadFileSize.Store(oldUploadLimit)
	})

	SetLogger(logger)
	SetConfig(&Config{
		Port:        "8080",
		ReadTimeout: 2 * time.Second,
	})
	SetCorsConfig(&CorsConfig{
		AllowedOrigins: []string{"https://example.com"},
		AllowedMethods: []string{http.MethodGet},
	})
	SetMaxBodySize(1024)
	SetMaxFileSize(512)
	SetMaxUploadFileSize(256)
	Use(func(c *Context) {
		c.writer.Header().Set("X-Public-Middleware", "yes")
		c.Next()
	})
	Get("/public/:id", func(id int) string { return strconv.Itoa(id) })
	Group("/group").Get("/value", func() string { return "group" })
	RegisterPanicProcessor(func(any) (any, HttpStatus) {
		return "public panic handled", HttpStatus(http.StatusTeapot)
	})
	Get("/panic", func() { panic("public panic") })
	e.generateRoute()

	if e.cfg.Port != "8080" || e.cfg.ReadTimeout != 2*time.Second {
		t.Fatalf("public SetConfig did not update engine: %#v", e.cfg)
	}
	if maxBodySize.Load() != 1024 || maxFileMemory.Load() != 512 || maxUploadFileSize.Load() != 256 {
		t.Fatalf("public size setters did not update limits: %d %d %d",
			maxBodySize.Load(), maxFileMemory.Load(), maxUploadFileSize.Load())
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/public/42", nil)
	request.Header.Set(headerOrigin, "https://example.com")
	e.buildHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "42" {
		t.Fatalf("public GET response = %d %q", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("X-Public-Middleware"); got != "yes" {
		t.Errorf("public middleware header = %q", got)
	}
	if got := recorder.Header().Get(accessControlAllowOrigin); got != "https://example.com" {
		t.Errorf("public CORS origin = %q", got)
	}

	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/group/value", nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "group" {
		t.Fatalf("public Group response = %d %q", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if recorder.Code != http.StatusTeapot || recorder.Body.String() != "public panic handled" {
		t.Fatalf("public panic response = %d %q", recorder.Code, recorder.Body.String())
	}
	if loggerLines := len(logger.lines); loggerLines != 0 {
		t.Errorf("PanicProcessor path logged %d unexpected lines", loggerLines)
	}
}

func TestPublicRunAndShutdown(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	listener := routeTestHoldListener(t)
	routeTestInjectListener(t, listener)
	SetConfig(&Config{
		Port:              routeTestPort(listener.Addr().String()),
		ReadTimeout:       2 * time.Second,
		ReadHeaderTimeout: time.Second,
		WriteTimeout:      3 * time.Second,
		IdleTimeout:       4 * time.Second,
	})
	Get("/public-run", func() string { return "public-run" })

	type runResult struct {
		panicValue any
	}
	runDone := make(chan runResult, 1)
	runExited := make(chan struct{})
	go func() {
		defer close(runExited)
		var result runResult
		defer func() {
			result.panicValue = recover()
			runDone <- result
		}()
		Run()
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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
		routeTestWaitDone(t, runExited, "public Run cleanup")
	})

	client := routeTestHTTPClient(t)
	select {
	case <-e.startDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not publish the configured server")
	}
	response, err := client.Get("http://" + listener.Addr().String() + "/public-run")
	if err != nil {
		t.Fatalf("public Run request: %v", err)
	}
	body := integrationTestReadBody(t, response)
	if response.StatusCode != http.StatusOK || string(body) != "public-run" {
		t.Fatalf("public Run response = %d %q", response.StatusCode, body)
	}
	e.startMu.Lock()
	server := e.server
	e.startMu.Unlock()
	if server == nil {
		t.Fatal("Run did not publish the configured server")
	}
	if server.ReadTimeout != 2*time.Second || server.ReadHeaderTimeout != time.Second ||
		server.WriteTimeout != 3*time.Second || server.IdleTimeout != 4*time.Second {
		t.Fatalf("SetConfig did not reach http.Server: %#v", server)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Shutdown(ctx); err != nil {
		t.Fatalf("public Shutdown: %v", err)
	}
	select {
	case result := <-runDone:
		if result.panicValue != nil {
			t.Fatalf("public Run panicked: %v", result.panicValue)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("public Run did not return after Shutdown")
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("repeated public Shutdown: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Shutdown(canceledCtx); err != nil {
		t.Fatalf("Shutdown after completion with canceled context: %v", err)
	}
}

func TestPublicShutdownBeforeRun(t *testing.T) {
	publicTestUseDefaultEngine(t)
	if err := Shutdown(context.Background()); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Shutdown before Run = %v, want http.ErrServerClosed", err)
	}
}

func TestPublicHTTPVerbRegistrations(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	tests := []struct {
		name     string
		method   httpMethod
		path     string
		register func(string, any)
	}{
		{"HEAD", methodHead, "/public-head", Head},
		{"POST", methodPost, "/public-post", Post},
		{"PUT", methodPut, "/public-put", Put},
		{"PATCH", methodPatch, "/public-patch", Patch},
		{"DELETE", methodDelete, "/public-delete", Delete},
		{"OPTIONS", methodOptions, "/public-options", Options},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.register(tt.path, func() string { return tt.name })
		})
	}
	if len(e.routeMetaSlice) != len(tests) {
		t.Fatalf("queued public registrations = %d, want %d", len(e.routeMetaSlice), len(tests))
	}
	for i, tt := range tests {
		meta := e.routeMetaSlice[i]
		if meta.method != tt.method || meta.path != tt.path {
			t.Errorf("registration %d = (%d, %q), want (%d, %q)", i, meta.method, meta.path, tt.method, tt.path)
		}
	}
	e.generateRoute()
	for _, tt := range tests {
		recorder := routeTestServe(e, methodNames[tt.method], tt.path)
		if recorder.Code != http.StatusOK || recorder.Body.String() != tt.name {
			t.Errorf("%s response = (%d, %q), want (200, %q)", tt.name, recorder.Code, recorder.Body.String(), tt.name)
		}
	}
}

func TestPublicSizeSettersRejectNonPositiveValues(t *testing.T) {
	tests := []struct {
		name    string
		api     string
		set     func(ByteSize)
		current func() int64
		message string
	}{
		{"body", "SetMaxBodySize", SetMaxBodySize, func() int64 { return maxBodySize.Load() }, "max body size must be greater than zero"},
		{"file", "SetMaxFileSize", SetMaxFileSize, func() int64 { return maxFileMemory.Load() }, "multipart memory threshold must be greater than zero"},
		{"upload", "SetMaxUploadFileSize", SetMaxUploadFileSize, func() int64 { return maxUploadFileSize.Load() }, "max upload file size must be greater than zero"},
	}
	for _, tt := range tests {
		for _, size := range []ByteSize{0, -1} {
			t.Run(tt.name+"/"+strconv.Itoa(int(size)), func(t *testing.T) {
				e := publicTestUseDefaultEngine(t)
				logTestStoreLogger(e, testDiscardLogger{})
				before := tt.current()
				panicValue := testRequirePanic(t, func() { tt.set(size) })
				if !strings.Contains(fmt.Sprint(panicValue), tt.message) {
					t.Fatalf("setter panic = %v, want %q", panicValue, tt.message)
				}
				if after := tt.current(); after != before {
					t.Fatalf("rejected size %d changed limit from %d to %d", size, before, after)
				}
				panicValue = testRequirePanic(t, func() { tt.set(1) })
				if panicValue != "gbl."+tt.api+" may only be called once" {
					t.Fatalf("valid setter after invalid call panic = %#v", panicValue)
				}
				if after := tt.current(); after != before {
					t.Fatalf("rejected second setter changed limit from %d to %d", before, after)
				}
			})
		}
	}
}

func TestPublicPanicProcessorAllowsNil(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	RegisterPanicProcessor(func(any) (any, HttpStatus) {
		return "temporary", HttpStatus(http.StatusTeapot)
	})
	RegisterPanicProcessor(nil)
	if e.panicProcessor != nil {
		t.Fatal("RegisterPanicProcessor(nil) did not clear the processor")
	}
}

func TestPublicAssemblingAPIsFreezeAfterRunClaim(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	oldBodyLimit := maxBodySize.Load()
	oldFileLimit := maxFileMemory.Load()
	oldUploadLimit := maxUploadFileSize.Load()
	t.Cleanup(func() {
		maxBodySize.Store(oldBodyLimit)
		maxFileMemory.Store(oldFileLimit)
		maxUploadFileSize.Store(oldUploadLimit)
	})

	Use(func(*Context) {})
	group := Group("/frozen")
	group.GroupUse(func(*Context) {})
	RegisterPanicProcessor(func(any) (any, HttpStatus) {
		return "original", HttpStatus(http.StatusTeapot)
	})
	Get("/frozen", func() string { return "ok" })
	SetCorsConfig(&CorsConfig{AllowedOrigins: []string{"https://example.com"}})
	e.generateRoute()
	e.runState.Store(runStateRunning)
	beforeConfig := e.cfg
	beforeCors := e.cors
	beforeCorsSet := e.corsSet.Load()
	beforeMiddleware := len(e.middlewares)
	beforeGroupMiddleware := len(group.(*routeGroup).middlewares)

	tests := []struct {
		name string
		call func()
		want string
	}{
		{"Use", func() { Use(func(*Context) {}) }, "gbl.Use"},
		{"GroupUse", func() { group.GroupUse(func(*Context) {}) }, "gbl.GroupUse"},
		{"SetConfig nil", func() { SetConfig(nil) }, "gbl.SetConfig"},
		{"CORS config", func() { SetCorsConfig(nil) }, "gbl.SetCorsConfig"},
		{"panic processor", func() {
			RegisterPanicProcessor(func(any) (any, HttpStatus) { return "replacement", HttpStatus(http.StatusOK) })
		}, "gbl.RegisterPanicProcessor"},
		{"nil panic processor", func() { RegisterPanicProcessor(nil) }, "gbl.RegisterPanicProcessor"},
		{"body limit", func() { SetMaxBodySize(2048) }, "gbl.SetMaxBodySize"},
		{"file limit", func() { SetMaxFileSize(1024) }, "gbl.SetMaxFileSize"},
		{"upload limit", func() { SetMaxUploadFileSize(512) }, "gbl.SetMaxUploadFileSize"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			panicValue := testRequirePanic(t, tt.call)
			want := tt.want + " must be called before Run; the engine is read-only while serving"
			if panicValue != want {
				t.Fatalf("freeze panic = %#v, want %q", panicValue, want)
			}
		})
	}
	if e.cfg != beforeConfig {
		t.Fatal("rejected SetConfig replaced the frozen configuration")
	}
	if e.configSet.Load() {
		t.Fatal("rejected SetConfig claimed the frozen configuration slot")
	}
	if e.cors != beforeCors || e.corsSet.Load() != beforeCorsSet {
		t.Fatal("rejected SetCorsConfig changed the frozen CORS policy")
	}
	if len(e.middlewares) != beforeMiddleware || len(group.(*routeGroup).middlewares) != beforeGroupMiddleware {
		t.Fatal("rejected middleware registration changed a frozen chain")
	}
	if maxBodySize.Load() != oldBodyLimit || maxFileMemory.Load() != oldFileLimit || maxUploadFileSize.Load() != oldUploadLimit {
		t.Fatal("rejected size setter changed a frozen limit")
	}
	body, status := e.panicProcessor("panic")
	if body != "original" || status != HttpStatus(http.StatusTeapot) {
		t.Fatalf("frozen panic processor = (%v, %d), want (original, 418)", body, status)
	}
}

func TestContextGetStoredNilInterfaces(t *testing.T) {
	type emptyInterface interface{}
	c := &Context{}
	c.Set("nil", nil)
	var pointer *strings.Builder
	c.Set("pointer", pointer)

	if got, ok := c.Get[emptyInterface]("nil"); !ok || got != nil {
		t.Fatalf("Get[emptyInterface] for stored nil = (%v, %v), want (nil, true)", got, ok)
	}
	if got, ok := c.Get[fmt.Stringer]("nil"); ok || got != nil {
		t.Fatalf("Get[fmt.Stringer] for stored nil = (%v, %v), want (nil, false)", got, ok)
	}
	if got, ok := c.Get[string]("nil"); ok || got != "" {
		t.Fatalf("Get[string] for stored nil = (%q, %v), want (empty, false)", got, ok)
	}
	if got, ok := c.Get[*strings.Builder]("pointer"); !ok || got != nil {
		t.Fatalf("Get[*strings.Builder] for typed nil = (%v, %v), want (nil, true)", got, ok)
	}
	var want fmt.Stringer = pointer
	if got, ok := c.Get[fmt.Stringer]("pointer"); !ok || got != want {
		t.Fatalf("Get[fmt.Stringer] for typed nil lost the pointer: ok=%v", ok)
	}
	if got, ok := c.Get[any]("pointer"); !ok || got == nil {
		t.Fatalf("Get[any] for typed nil lost the dynamic type: ok=%v", ok)
	}
}

func TestContextPathParamAndLookupString(t *testing.T) {
	values := map[string]string{"id": "42"}
	if got, ok := lookupString(values, "id"); !ok || got != "42" {
		t.Fatalf("lookupString = %q, %v", got, ok)
	}
	if got, ok := lookupString(values, "missing"); ok || got != "" {
		t.Fatalf("lookupString missing = %q, %v", got, ok)
	}
	c := &Context{pathValues: testPathValues(values)}
	if got := c.PathParam("id"); got != "42" {
		t.Fatalf("PathParam = %q, want 42", got)
	}
	if got := c.PathParam("missing"); got != "" {
		t.Fatalf("PathParam missing = %q, want empty", got)
	}
}
