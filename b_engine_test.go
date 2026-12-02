// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"

	"fmt"

	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"

	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func configTestPanicValue(fn func()) (recovered any) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

type configTestLockCheckingLogger struct {
	*logTestCaptureLogger
	t *testing.T
	e *engine
}

func (l *configTestLockCheckingLogger) Error(msg string, kv ...any) {
	if !l.e.assemblyMu.TryLock() {
		l.t.Error("SetConfig failure ran while assemblyMu was held")
	} else {
		l.e.assemblyMu.Unlock()
	}
	l.logTestCaptureLogger.Error(msg, kv...)
}

func TestConfigDefaultsAndIndependentCopies(t *testing.T) {
	want := Config{
		Port:              "9801",
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
		useTLS:            false,
	}
	first := defaultConfig()
	second := defaultConfig()
	if first == nil || second == nil {
		t.Fatal("defaultConfig returned nil")
	}
	if *first != want || *second != want {
		t.Fatalf("defaultConfig() = %#v and %#v, want %#v", first, second, want)
	}
	if first == second {
		t.Fatal("defaultConfig calls share the same Config pointer")
	}
	first.Port = "changed"
	first.ReadTimeout = time.Nanosecond
	if *second != want {
		t.Fatalf("mutating one default changed another: %#v", second)
	}
}

func TestEngineSetConfigReplacesAndCopies(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	original := e.cfg
	originalValue := *original
	input := Config{
		Port:              "8080",
		CertFile:          "server.crt",
		KeyFile:           "server.key",
		ReadTimeout:       2 * time.Second,
		ReadHeaderTimeout: 0,
		WriteTimeout:      0,
		IdleTimeout:       0,
		useTLS:            false,
	}

	e.setConfig(&input)

	want := Config{
		Port:              "8080",
		CertFile:          "server.crt",
		KeyFile:           "server.key",
		ReadTimeout:       2 * time.Second,
		ReadHeaderTimeout: 0,
		WriteTimeout:      0,
		IdleTimeout:       0,
		useTLS:            true,
	}
	if e.cfg == original || e.cfg == &input {
		t.Fatal("SetConfig did not publish a private Config copy")
	}
	if *e.cfg != want {
		t.Fatalf("SetConfig snapshot = %#v, want %#v", e.cfg, want)
	}
	if *original != originalValue {
		t.Fatalf("SetConfig mutated the previous snapshot: %#v", original)
	}
	if input.useTLS {
		t.Fatal("SetConfig mutated the caller's derived useTLS field")
	}
	input.Port = "mutated-after-return"
	input.CertFile = "mutated.crt"
	input.ReadTimeout = time.Hour
	if *e.cfg != want {
		t.Fatalf("caller mutation changed the published snapshot: %#v", e.cfg)
	}
}

func TestEngineSetConfigDerivesTLS(t *testing.T) {
	tests := []struct {
		name       string
		input      Config
		wantUseTLS bool
	}{
		{
			name:       "empty paths ignore caller useTLS",
			input:      Config{Port: "8080", useTLS: true},
			wantUseTLS: false,
		},
		{
			name:       "paired paths enable TLS",
			input:      Config{Port: "8443", CertFile: "cert.pem", KeyFile: "key.pem", useTLS: false},
			wantUseTLS: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			e.setConfig(&tt.input)
			if e.cfg.useTLS != tt.wantUseTLS {
				t.Fatalf("useTLS = %t, want %t", e.cfg.useTLS, tt.wantUseTLS)
			}
		})
	}
}

func TestEngineSetConfigAllowsZeroTimeouts(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	input := Config{Port: "9090"}

	e.setConfig(&input)

	want := Config{Port: "9090"}
	if *e.cfg != want {
		t.Fatalf("zero-timeout Config = %#v, want %#v", e.cfg, want)
	}
}

func TestEngineSetConfigRejectsInvalidWithoutPublishing(t *testing.T) {
	tests := []struct {
		name   string
		input  *Config
		reason string
	}{
		{name: "nil config", reason: "gbl: SetConfig requires a non-nil Config"},
		{name: "empty port", input: &Config{}, reason: "gbl: SetConfig requires a non-empty Port"},
		{name: "non-numeric port", input: &Config{Port: "http"}, reason: "gbl: SetConfig Port must be a decimal number between 0 and 65535"},
		{name: "port with whitespace", input: &Config{Port: "80 80"}, reason: "gbl: SetConfig Port must be a decimal number between 0 and 65535"},
		{name: "port above range", input: &Config{Port: "65536"}, reason: "gbl: SetConfig Port must be a decimal number between 0 and 65535"},
		{name: "port too many digits", input: &Config{Port: "000000"}, reason: "gbl: SetConfig Port must be a decimal number between 0 and 65535"},
		{name: "negative read timeout", input: &Config{Port: "8080", ReadTimeout: -time.Nanosecond}, reason: "gbl: SetConfig ReadTimeout must not be negative"},
		{name: "negative read header timeout", input: &Config{Port: "8080", ReadHeaderTimeout: -time.Nanosecond}, reason: "gbl: SetConfig ReadHeaderTimeout must not be negative"},
		{name: "negative write timeout", input: &Config{Port: "8080", WriteTimeout: -time.Nanosecond}, reason: "gbl: SetConfig WriteTimeout must not be negative"},
		{name: "negative idle timeout", input: &Config{Port: "8080", IdleTimeout: -time.Nanosecond}, reason: "gbl: SetConfig IdleTimeout must not be negative"},
		{name: "certificate only", input: &Config{Port: "8443", CertFile: "cert.pem"}, reason: "gbl: CertFile and KeyFile must both be set or both be empty"},
		{name: "key only", input: &Config{Port: "8443", KeyFile: "key.pem"}, reason: "gbl: CertFile and KeyFile must both be set or both be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			capture := &logTestCaptureLogger{}
			logTestStoreLogger(e, &configTestLockCheckingLogger{logTestCaptureLogger: capture, t: t, e: e})
			before := e.cfg
			beforeValue := *before

			recovered := configTestPanicValue(func() { e.setConfig(tt.input) })
			if recovered != tt.reason {
				t.Fatalf("invalid SetConfig panic = %#v, want %q", recovered, tt.reason)
			}
			if !e.configSet.Load() {
				t.Fatal("invalid first SetConfig did not claim the single-use slot")
			}
			if e.cfg != before || *e.cfg != beforeValue {
				t.Fatalf("invalid SetConfig published a partial snapshot: %#v", e.cfg)
			}
			if len(capture.records) != 1 {
				t.Fatalf("invalid SetConfig logged %d records, want 1", len(capture.records))
			}
			record := capture.records[0]
			if record.level != "ERROR" || record.msg != "startup aborted" || len(record.kv) != 2 || record.kv[0] != "reason" || record.kv[1] != tt.reason {
				t.Fatalf("invalid SetConfig log record = %#v", record)
			}

			recovered = configTestPanicValue(func() { e.setConfig(&Config{Port: "9090"}) })
			if recovered != "gbl: SetConfig may only be called once" {
				t.Fatalf("valid SetConfig after invalid call panic = %#v", recovered)
			}
			if e.cfg != before || *e.cfg != beforeValue {
				t.Fatalf("rejected second SetConfig changed the snapshot: %#v", e.cfg)
			}
			if len(capture.records) != 2 {
				t.Fatalf("second SetConfig logged %d total records, want 2", len(capture.records))
			}
		})
	}
}

func TestEngineSetConfigClaimsSlotConcurrently(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logTestStoreLogger(e, testDiscardLogger{})
	type result struct {
		port      string
		recovered any
	}
	const callers = 16
	start := make(chan struct{})
	results := make(chan result, callers)
	for i := range callers {
		go func() {
			port := fmt.Sprintf("%d", 10000+i)
			<-start
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				e.setConfig(&Config{Port: port})
			}()
			results <- result{port: port, recovered: recovered}
		}()
	}
	close(start)

	winners := 0
	for range callers {
		select {
		case got := <-results:
			if got.recovered == nil {
				winners++
				if e.cfg.Port != got.port {
					t.Fatalf("winning SetConfig port = %q, want %q", e.cfg.Port, got.port)
				}
				continue
			}
			if got.recovered != "gbl: SetConfig may only be called once" {
				t.Fatalf("concurrent SetConfig panic = %#v", got.recovered)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent SetConfig calls did not finish")
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent SetConfig winners = %d, want 1", winners)
	}
	if !e.configSet.Load() {
		t.Fatal("concurrent SetConfig calls did not retain the claimed slot")
	}
}

func TestEngineSetConfigChecksFreezeBeforeClaim(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logTestStoreLogger(e, testDiscardLogger{})
	e.runState.Store(runStateStarting)

	recovered := configTestPanicValue(func() { e.setConfig(nil) })
	const frozen = "gbl: SetConfig must be called before Run; the engine is read-only while serving"
	if recovered != frozen {
		t.Fatalf("frozen SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.configSet.Load() {
		t.Fatal("frozen SetConfig claimed the configuration slot")
	}

	e.runState.Store(runStateIdle)
	e.setConfig(&Config{Port: "8080"})
	before := e.cfg
	e.runState.Store(runStateRunning)
	recovered = configTestPanicValue(func() { e.setConfig(&Config{Port: "9090"}) })
	if recovered != frozen {
		t.Fatalf("second frozen SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.cfg != before || e.cfg.Port != "8080" {
		t.Fatalf("frozen SetConfig changed the configuration: %#v", e.cfg)
	}
}

func TestSetConfigUsesDefaultEngine(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	input := Config{Port: "7070", ReadHeaderTimeout: 3 * time.Second}

	SetConfig(&input)

	if e.cfg.Port != "7070" || e.cfg.ReadHeaderTimeout != 3*time.Second {
		t.Fatalf("SetConfig did not replace the default engine configuration: %#v", e.cfg)
	}
	if e.cfg.ReadTimeout != 0 || e.cfg.WriteTimeout != 0 || e.cfg.IdleTimeout != 0 {
		t.Fatalf("SetConfig retained untouched defaults instead of replacing the full snapshot: %#v", e.cfg)
	}
	if defaultEngine != e {
		t.Fatal("SetConfig did not use the default engine")
	}
}

func TestSetConfigIsFrozenAfterRunClaim(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	e.runState.Store(runStateRunning)
	before := e.cfg

	recovered := configTestPanicValue(func() { SetConfig(nil) })
	const frozen = "gbl: SetConfig must be called before Run; the engine is read-only while serving"
	if recovered != frozen {
		t.Fatalf("SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.cfg != before {
		t.Fatal("rejected SetConfig changed the frozen configuration")
	}
	if e.configSet.Load() {
		t.Fatal("frozen SetConfig claimed the configuration slot")
	}
}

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
			if recovered != "gbl: "+tt.name+" may only be called once" {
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
	RegisterPanicProcessor(func(any) (any, HTTPStatus) {
		return "public panic handled", HTTPStatus(http.StatusTeapot)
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
	routeTestInjectListener(t, e, listener)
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
				if panicValue != "gbl: "+tt.api+" may only be called once" {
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
	RegisterPanicProcessor(func(any) (any, HTTPStatus) {
		return "temporary", HTTPStatus(http.StatusTeapot)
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
	RegisterPanicProcessor(func(any) (any, HTTPStatus) {
		return "original", HTTPStatus(http.StatusTeapot)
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
		{"Use", func() { Use(func(*Context) {}) }, "gbl: Use"},
		{"GroupUse", func() { group.GroupUse(func(*Context) {}) }, "gbl: GroupUse"},
		{"SetConfig nil", func() { SetConfig(nil) }, "gbl: SetConfig"},
		{"CORS config", func() { SetCorsConfig(nil) }, "gbl: SetCorsConfig"},
		{"panic processor", func() {
			RegisterPanicProcessor(func(any) (any, HTTPStatus) { return "replacement", HTTPStatus(http.StatusOK) })
		}, "gbl: RegisterPanicProcessor"},
		{"nil panic processor", func() { RegisterPanicProcessor(nil) }, "gbl: RegisterPanicProcessor"},
		{"body limit", func() { SetMaxBodySize(2048) }, "gbl: SetMaxBodySize"},
		{"file limit", func() { SetMaxFileSize(1024) }, "gbl: SetMaxFileSize"},
		{"upload limit", func() { SetMaxUploadFileSize(512) }, "gbl: SetMaxUploadFileSize"},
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
	if body != "original" || status != HTTPStatus(http.StatusTeapot) {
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

const routeTestLifecycleTimeout = 5 * time.Second

type routeTestStartedServer struct {
	engine     *engine
	address    string
	done       chan struct{}
	panicValue any
}

type routeTestHTTPResult struct {
	status int
	body   string
	err    error
}

type routeTestRunResult struct {
	index      int
	panicValue any
}

// routeTestHoldListener reserves a loopback listener without releasing it before
// Run serves on it, so another process cannot claim the port in the meantime.
func routeTestHoldListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve test listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// routeTestInjectListener makes Run serve on an already-held listener. The
// returned channel closes when Run reaches the engine's netListen seam.
func routeTestInjectListener(t *testing.T, e *engine, listener net.Listener) <-chan struct{} {
	t.Helper()
	called := make(chan struct{})
	original := e.netListen
	e.netListen = func(network, address string) (net.Listener, error) {
		close(called)
		if network != "tcp" || address != ":"+routeTestPort(listener.Addr().String()) {
			return nil, fmt.Errorf("unexpected Listen(%q, %q) for held listener", network, address)
		}
		return listener, nil
	}
	t.Cleanup(func() { e.netListen = original })
	return called
}

func routeTestPort(address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		panic(err)
	}
	return port
}

func routeTestAddressReady(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func routeTestWaitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func routeTestHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 3 * time.Second}
}

func routeTestStartServer(t *testing.T, e *engine, listener net.Listener) *routeTestStartedServer {
	t.Helper()
	address := listener.Addr().String()
	e.cfg.Port = routeTestPort(address)
	routeTestInjectListener(t, e, listener)
	server := &routeTestStartedServer{engine: e, address: address, done: make(chan struct{})}
	go func() {
		defer close(server.done)
		server.panicValue = testCapturePanic(e.run)
	}()

	t.Cleanup(func() {
		deadline := time.NewTimer(routeTestLifecycleTimeout)
		defer deadline.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = e.shutdown(ctx)
			cancel()
			e.startMu.Lock()
			live := e.server
			e.startMu.Unlock()
			if live != nil {
				_ = live.Close()
			}
			_ = listener.Close()
			e.hijacks.closeAll()

			select {
			case <-server.done:
				return
			case <-ticker.C:
			case <-deadline.C:
				t.Errorf("Run goroutine did not exit during cleanup")
				return
			}
		}
	})

	deadline := time.NewTimer(routeTestLifecycleTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-server.done:
			t.Fatalf("Run exited before serving: %v", server.panicValue)
		case <-deadline.C:
			t.Fatalf("server at %s did not start", address)
		case <-ticker.C:
			e.startMu.Lock()
			live := e.server
			e.startMu.Unlock()
			if live != nil && routeTestAddressReady(address) {
				return server
			}
		}
	}
}

func routeTestWriteTLSKeyPair(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate TLS key: %v", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create TLS certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal TLS key: %v", err)
	}
	dir := t.TempDir()
	certPath := dir + string(os.PathSeparator) + "cert.pem"
	keyPath := dir + string(os.PathSeparator) + "key.pem"
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write TLS certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write TLS key: %v", err)
	}
	return certPath, keyPath
}

func TestLifecycleShutdownBeforeRun(t *testing.T) {
	e := routeTestNewEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.shutdown(ctx); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Shutdown before Run = %v, want http.ErrServerClosed", err)
	}
	if e.shutdownDone.Load() {
		t.Fatal("Shutdown before Run latched shutdownDone")
	}
	e.startMu.Lock()
	server := e.server
	e.startMu.Unlock()
	if server != nil {
		t.Fatal("Shutdown before Run published a server")
	}
}

func routeTestRequireFailedStartupState(t *testing.T, e *engine) {
	t.Helper()
	if got := e.runState.Load(); got != runStateStopped {
		t.Errorf("failed Run state = %d, want runStateStopped", got)
	}
	select {
	case <-e.startDone:
	default:
		t.Fatal("failed Run did not release startup waiters")
	}
	e.startMu.Lock()
	server := e.server
	e.startMu.Unlock()
	if server != nil {
		_ = server.Close()
		t.Fatal("failed Run published a server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.shutdown(ctx); !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("Shutdown after failed Run = %v, want http.ErrServerClosed", err)
	}
	if e.shutdownDone.Load() {
		t.Fatal("Shutdown after failed Run latched shutdownDone")
	}
}

func TestLifecycleAssemblingUsesExclusiveLock(t *testing.T) {
	e := routeTestNewEngine(t)
	unlock := e.assertAssembling("exclusive-lock-test")
	exclusive := !e.assemblyMu.TryRLock()
	if !exclusive {
		e.assemblyMu.RUnlock()
	}
	unlock()
	if !exclusive {
		t.Fatal("assertAssembling allowed a concurrent reader while an assembling mutation was active")
	}
}

func lifecycleTestActiveServer(t *testing.T) (*http.Server, func()) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	requestDone := make(chan struct{})
	go func() {
		response, _ := server.Client().Get(server.URL)
		if response != nil {
			_ = response.Body.Close()
		}
		close(requestDone)
	}()
	testWait(t, started, "active lifecycle request")
	unblock := func() {
		releaseOnce.Do(func() { close(release) })
		testWait(t, requestDone, "active lifecycle request completion")
	}
	t.Cleanup(unblock)
	return server.Config, unblock
}

func TestLifecycleShutdownObservesCompletionWhileWaiting(t *testing.T) {
	e := routeTestNewEngine(t)
	e.runState.Store(runStateRunning)
	server, _ := lifecycleTestActiveServer(t)
	e.server = server
	e.shutdownStart = func() { e.shutdownDone.Store(true) }

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Fatalf("Shutdown after concurrent completion = %v", err)
	}
}

func TestLifecycleAssemblingRejectedAfterRunClaim(t *testing.T) {
	e := routeTestNewEngine(t)
	e.runState.Store(runStateStarting)
	panicValue := testRequirePanic(t, func() { e.assertAssembling("SetConfig") })
	if panicValue != "gbl: SetConfig must be called before Run; the engine is read-only while serving" {
		t.Fatalf("assertAssembling panic = %#v", panicValue)
	}
}

func TestLifecycleShutdownDuringStartupHonorsContext(t *testing.T) {
	tests := []struct {
		name       string
		newContext func() (context.Context, context.CancelFunc)
		want       error
	}{
		{
			name: "canceled",
			newContext: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			want: context.Canceled,
		},
		{
			name: "deadline exceeded",
			newContext: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			want: context.DeadlineExceeded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)

			e.runState.Store(runStateStarting)
			ctx, cancel := tt.newContext()
			defer cancel()
			if err := e.shutdown(ctx); !errors.Is(err, tt.want) {
				t.Fatalf("Shutdown during startup = %v, want %v", err, tt.want)
			}
			if got := e.runState.Load(); got != runStateStarting {
				t.Errorf("canceled Shutdown changed Run state to %d", got)
			}
			select {
			case <-e.startDone:
				t.Fatal("canceled Shutdown closed the unpublished server channel")
			default:
			}
			if e.shutdownDone.Load() {
				t.Fatal("canceled Shutdown latched shutdownDone")
			}
		})
	}
}

type lifecycleTestBlockingLogger struct {
	stage   string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	success atomic.Int32
}

func (l *lifecycleTestBlockingLogger) Info(msg string, _ ...any) {
	if msg == startupSuccessMessage {
		l.success.Add(1)
	}
}

func (l *lifecycleTestBlockingLogger) Warn(_ string, _ ...any)  { l.block("warn") }
func (l *lifecycleTestBlockingLogger) Error(_ string, _ ...any) {}
func (l *lifecycleTestBlockingLogger) Print(_ string, _ ...any) { l.block("print") }

func (l *lifecycleTestBlockingLogger) block(stage string) {
	if l.stage != stage {
		return
	}
	l.once.Do(func() {
		close(l.entered)
		<-l.release
	})
}

func TestLifecycleShutdownClosesListenerDuringBlockedStartupLogger(t *testing.T) {
	for _, stage := range []string{"print", "warn"} {
		t.Run(stage, func(t *testing.T) {
			e := routeTestNewEngine(t)
			listener := routeTestHoldListener(t)
			routeTestInjectListener(t, e, listener)
			e.cfg.Port = routeTestPort(listener.Addr().String())
			logger := &lifecycleTestBlockingLogger{
				stage:   stage,
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			logTestStoreLogger(e, logger)

			runDone := make(chan struct{})
			var runPanic any
			go func() {
				defer close(runDone)
				runPanic = testCapturePanic(e.run)
			}()
			var releaseOnce sync.Once
			releaseLogger := func() { releaseOnce.Do(func() { close(logger.release) }) }
			t.Cleanup(func() {
				releaseLogger()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = e.shutdown(ctx)
				_ = listener.Close()
				routeTestWaitDone(t, runDone, "Run blocked in startup Logger")
			})

			testWait(t, logger.entered, "startup Logger block")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := e.shutdown(ctx); err != nil {
				t.Fatalf("Shutdown during blocked startup Logger: %v", err)
			}
			if !e.shutdownDone.Load() {
				t.Fatal("Shutdown did not complete while startup Logger was blocked")
			}
			rebound, err := net.Listen("tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("startup listener remained bound after Shutdown: %v", err)
			}
			_ = rebound.Close()

			releaseLogger()
			routeTestWaitDone(t, runDone, "Run after startup Logger release")
			if runPanic != nil {
				t.Fatalf("Run panicked after startup Shutdown: %v", runPanic)
			}
			if got := logger.success.Load(); got != 0 {
				t.Fatalf("startup success logs after Shutdown = %d, want 0", got)
			}
		})
	}
}

func TestLifecycleRunOnlyOnce(t *testing.T) {
	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	server := routeTestStartServer(t, e, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	routeTestWaitDone(t, server.done, "Run after Shutdown")
	if server.panicValue != nil {
		t.Fatalf("Run panicked during normal shutdown: %v", server.panicValue)
	}

	panicValue := testRequirePanic(t, e.run)
	if !strings.Contains(fmt.Sprint(panicValue), "called twice") {
		t.Fatalf("second Run panic = %v, want single-use diagnostic", panicValue)
	}
}

func TestLifecycleConcurrentRunRejectsAllButOne(t *testing.T) {
	oldProcs := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(oldProcs)

	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	routeTestInjectListener(t, e, listener)
	certPath, keyPath := routeTestWriteTLSKeyPair(t)
	cfg := *e.cfg
	cfg.Port = routeTestPort(listener.Addr().String())
	cfg.CertFile = certPath
	cfg.KeyFile = keyPath
	e.setConfig(&cfg)

	const callers = 32
	start := make(chan struct{})
	results := make(chan routeTestRunResult, callers)
	var workers sync.WaitGroup
	workers.Add(callers)
	allDone := make(chan struct{})
	go func() {
		workers.Wait()
		close(allDone)
	}()
	for i := range callers {
		go func() {
			defer workers.Done()
			<-start
			results <- routeTestRunResult{index: i, panicValue: testCapturePanic(e.run)}
		}()
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = e.shutdown(ctx)
		cancel()
		e.startMu.Lock()
		server := e.server
		e.startMu.Unlock()
		if server != nil {
			_ = server.Close()
		}
		_ = listener.Close()
		e.hijacks.closeAll()
		routeTestWaitDone(t, allDone, "concurrent Run callers")
	})
	close(start)

	deadline := time.NewTimer(routeTestLifecycleTimeout)
	defer deadline.Stop()
	for range callers - 1 {
		select {
		case result := <-results:
			if result.panicValue == nil {
				t.Errorf("Run caller %d returned normally before Shutdown", result.index)
				continue
			}
			if message := fmt.Sprint(result.panicValue); !strings.Contains(message, "called twice") {
				t.Errorf("Run caller %d panic = %v, want single-use diagnostic", result.index, result.panicValue)
			}
		case <-deadline.C:
			t.Fatal("timed out waiting for rejected concurrent Run callers")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Errorf("Shutdown after concurrent Run calls: %v", err)
	}
	routeTestWaitDone(t, allDone, "all concurrent Run callers")
	select {
	case result := <-results:
		if result.panicValue != nil {
			t.Errorf("surviving Run caller %d panicked: %v", result.index, result.panicValue)
		}
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("missing result from surviving Run caller")
	}
}

func TestLifecycleShutdownDuringStartupIsNotLost(t *testing.T) {
	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	listenerInjected := routeTestInjectListener(t, e, listener)
	certPath, keyPath := routeTestWriteTLSKeyPair(t)
	cfg := *e.cfg
	cfg.Port = routeTestPort(listener.Addr().String())
	cfg.CertFile = certPath
	cfg.KeyFile = keyPath
	e.setConfig(&cfg)

	e.startMu.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(e.startMu.Unlock) }
	t.Cleanup(unlock)

	shutdownEntered := make(chan struct{})
	var shutdownEnterOnce sync.Once
	e.shutdownStart = func() { shutdownEnterOnce.Do(func() { close(shutdownEntered) }) }

	shutdownResult := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownResult <- e.shutdown(ctx)
	}()
	select {
	case <-shutdownEntered:
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("Shutdown did not reach the startup wait")
	}
	select {
	case err := <-shutdownResult:
		t.Fatalf("Shutdown returned while server publication was blocked: %v", err)
	default:
	}

	runDone := make(chan struct{})
	var runPanic any
	go func() {
		defer close(runDone)
		runPanic = testCapturePanic(e.run)
	}()
	t.Cleanup(func() {
		unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = e.shutdown(ctx)
		cancel()
		e.startMu.Lock()
		server := e.server
		e.startMu.Unlock()
		if server != nil {
			_ = server.Close()
		}
		_ = listener.Close()
		e.hijacks.closeAll()
		routeTestWaitDone(t, runDone, "startup-window Run goroutine")
	})

	routeTestWaitDone(t, listenerInjected, "Run listener injection")
	unlock()

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Errorf("Shutdown after listener creation = %v, want nil", err)
		}
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("Shutdown did not finish after listener creation")
	}

	select {
	case <-runDone:
		if runPanic != nil {
			t.Errorf("Run panicked while honoring startup Shutdown: %v", runPanic)
		}
	case <-time.After(time.Second):
		t.Error("Run kept serving after Shutdown during the listener-to-server publication window")
	}
}

func TestLifecycleGracefulShutdownWaitsForActiveRequest(t *testing.T) {
	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }

	e.register(methodGet, "/slow", func(w http.ResponseWriter) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "finished")
	})
	server := routeTestStartServer(t, e, listener)
	t.Cleanup(releaseHandler)
	client := routeTestHTTPClient(t)
	requestResult := make(chan routeTestHTTPResult, 1)
	go func() {
		response, err := client.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			requestResult <- routeTestHTTPResult{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		requestResult <- routeTestHTTPResult{status: response.StatusCode, body: string(body), err: err}
	}()

	select {
	case <-entered:
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("active request did not enter handler")
	}

	shutdownResult := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownResult <- e.shutdown(ctx)
	}()

	select {
	case <-e.streamCtx.Done():
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("Shutdown did not begin draining")
	}
	select {
	case err := <-shutdownResult:
		t.Fatalf("Shutdown returned before the active request finished: %v", err)
	default:
	}

	releaseHandler()
	select {
	case result := <-requestResult:
		if result.err != nil || result.status != http.StatusOK || result.body != "finished" {
			t.Fatalf("active request = (%d, %q, %v), want (200, finished, nil)", result.status, result.body, result.err)
		}
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("active request did not finish")
	}
	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("graceful Shutdown: %v", err)
		}
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("graceful Shutdown did not finish")
	}
	routeTestWaitDone(t, server.done, "Run after graceful Shutdown")
	if server.panicValue != nil {
		t.Fatalf("Run panicked during graceful Shutdown: %v", server.panicValue)
	}

	const shutdownCallers = 16
	results := make(chan error, shutdownCallers)
	start := make(chan struct{})
	for range shutdownCallers {
		go func() {
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			results <- e.shutdown(ctx)
		}()
	}
	close(start)
	for range shutdownCallers {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("repeated concurrent Shutdown: %v", err)
			}
		case <-time.After(routeTestLifecycleTimeout):
			t.Fatal("repeated concurrent Shutdown timed out")
		}
	}
}

func TestLifecycleShutdownTimeoutCanBeRetried(t *testing.T) {
	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }

	e.register(methodGet, "/slow", func(w http.ResponseWriter) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "finished")
	})
	server := routeTestStartServer(t, e, listener)
	t.Cleanup(releaseHandler)
	client := routeTestHTTPClient(t)
	requestResult := make(chan routeTestHTTPResult, 1)
	go func() {
		response, err := client.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			requestResult <- routeTestHTTPResult{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		requestResult <- routeTestHTTPResult{status: response.StatusCode, body: string(body), err: err}
	}()
	select {
	case <-entered:
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("active request did not enter handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := e.shutdown(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with active request = %v, want context deadline exceeded", err)
	}
	if e.shutdownDone.Load() {
		t.Fatal("failed Shutdown latched shutdownDone")
	}

	releaseHandler()
	select {
	case result := <-requestResult:
		if result.err != nil || result.status != http.StatusOK || result.body != "finished" {
			t.Fatalf("request after timed-out Shutdown = (%d, %q, %v)", result.status, result.body, result.err)
		}
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("request did not finish after timed-out Shutdown")
	}

	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Fatalf("retry Shutdown: %v", err)
	}
	routeTestWaitDone(t, server.done, "Run after retried Shutdown")
	if server.panicValue != nil {
		t.Fatalf("Run panicked after retried Shutdown: %v", server.panicValue)
	}
}

func TestLifecycleShutdownLockWaitHonorsContext(t *testing.T) {
	e := routeTestNewEngine(t)
	e.runState.Store(runStateRunning)
	e.server = &http.Server{}
	e.shutdownMu <- struct{}{}
	finished := false
	result := make(chan error, 1)
	t.Cleanup(func() {
		select {
		case <-e.shutdownMu:
		case <-time.After(routeTestLifecycleTimeout):
			t.Error("Shutdown test left the drain lock held")
		}
		if !finished {
			select {
			case <-result:
			case <-time.After(routeTestLifecycleTimeout):
				t.Error("Shutdown goroutine did not exit during cleanup")
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	go func() { result <- e.shutdown(ctx) }()
	select {
	case err := <-result:
		finished = true
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown while another drain holds the lock = %v, want context deadline exceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after its context expired while waiting for the lock")
	}
}

func TestLifecycleShutdownDoneLatchesDuringCall(t *testing.T) {
	for _, latchDuringCall := range []bool{false, true} {
		name := "latched before call"
		if latchDuringCall {
			name = "latched during call"
		}
		t.Run(name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			e.runState.Store(runStateRunning)
			server, _ := lifecycleTestActiveServer(t)
			e.server = server
			e.shutdownMu <- struct{}{}
			lockHeld := true
			t.Cleanup(func() {
				if lockHeld {
					<-e.shutdownMu
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			if !latchDuringCall {
				e.shutdownDone.Store(true)
				if err := e.shutdown(ctx); err != nil {
					t.Fatalf("Shutdown after completion = %v", err)
				}
				return
			}

			entered := make(chan struct{})
			e.shutdownStart = func() { close(entered) }
			result := make(chan error, 1)
			go func() { result <- e.shutdown(ctx) }()
			select {
			case <-entered:
			case <-time.After(routeTestLifecycleTimeout):
				t.Fatal("Shutdown did not start")
			}
			e.shutdownDone.Store(true)
			select {
			case <-e.shutdownMu:
				lockHeld = false
			case <-time.After(routeTestLifecycleTimeout):
				t.Fatal("Shutdown did not acquire the drain lock")
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatalf("Shutdown completing during call = %v", err)
				}
			case <-time.After(routeTestLifecycleTimeout):
				t.Fatal("Shutdown did not observe completion after drain release")
			}
		})
	}
}

func TestLifecycleConcurrentShutdownCalls(t *testing.T) {
	for _, callers := range []int{2, 8} {
		t.Run(fmt.Sprintf("%d callers", callers), func(t *testing.T) {
			e := routeTestNewEngine(t)
			listener := routeTestHoldListener(t)
			server := routeTestStartServer(t, e, listener)
			start := make(chan struct{})
			results := make(chan error, callers)
			for range callers {
				go func() {
					<-start
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					results <- e.shutdown(ctx)
				}()
			}
			close(start)
			for range callers {
				select {
				case err := <-results:
					if err != nil {
						t.Errorf("concurrent Shutdown = %v", err)
					}
				case <-time.After(routeTestLifecycleTimeout):
					t.Fatal("concurrent Shutdown calls did not all return")
				}
			}
			routeTestWaitDone(t, server.done, "Run after concurrent Shutdown")
			if server.panicValue != nil {
				t.Fatalf("Run panicked after concurrent Shutdown: %v", server.panicValue)
			}
		})
	}
}

func TestLifecycleShutdownClosesHijackedConnections(t *testing.T) {
	e := routeTestNewEngine(t)
	listener := routeTestHoldListener(t)
	hijacked := make(chan net.Conn, 1)
	hijackErrors := make(chan error, 1)
	e.register(methodGet, "/hijack", func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			hijackErrors <- err
			return
		}
		hijacked <- conn
	})
	server := routeTestStartServer(t, e, listener)

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial hijack route: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(routeTestLifecycleTimeout)); err != nil {
		t.Fatalf("set client deadline: %v", err)
	}
	if _, err := fmt.Fprintf(conn, "GET /hijack HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", listener.Addr().String()); err != nil {
		t.Fatalf("write hijack request: %v", err)
	}

	var owned net.Conn
	select {
	case owned = <-hijacked:
	case err := <-hijackErrors:
		t.Fatalf("Hijack: %v", err)
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("handler did not hijack the connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with hijacked connection: %v", err)
	}
	routeTestWaitDone(t, server.done, "Run after hijacked-connection Shutdown")
	if server.panicValue != nil {
		t.Fatalf("Run panicked after hijacked-connection Shutdown: %v", server.panicValue)
	}

	if err := conn.SetDeadline(time.Now().Add(routeTestLifecycleTimeout)); err != nil {
		t.Fatalf("set hijacked connection read deadline: %v", err)
	}
	buffer := make([]byte, 1)
	readStarted := time.Now()
	n, readErr := conn.Read(buffer)
	elapsed := time.Since(readStarted)
	if n != 0 || (!errors.Is(readErr, io.EOF) && !errors.Is(readErr, net.ErrClosed)) {
		if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
			t.Fatalf("hijacked connection did not close promptly after Shutdown: %v", readErr)
		}
		t.Fatalf("hijacked connection read after Shutdown = (%d, %v), want timely EOF", n, readErr)
	}
	if elapsed > routeTestLifecycleTimeout {
		t.Fatalf("hijacked connection close took %s, want less than %s", elapsed, routeTestLifecycleTimeout)
	}

	_ = owned.Close()
}

func TestLifecycleTLSStartupErrorPanicsBeforePublish(t *testing.T) {
	e := routeTestNewEngine(t)
	dir := t.TempDir()
	certPath := dir + string(os.PathSeparator) + "invalid-cert.pem"
	keyPath := dir + string(os.PathSeparator) + "invalid-key.pem"
	if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write invalid certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("not a key"), 0o600); err != nil {
		t.Fatalf("write invalid key: %v", err)
	}
	listener := routeTestHoldListener(t)
	routeTestInjectListener(t, e, listener)
	cfg := *e.cfg
	cfg.Port = routeTestPort(listener.Addr().String())
	cfg.CertFile = certPath
	cfg.KeyFile = keyPath
	e.setConfig(&cfg)
	if !e.cfg.useTLS {
		t.Fatal("paired TLS paths did not enable TLS")
	}

	panicValue := testRequirePanic(t, e.run)
	if !strings.Contains(fmt.Sprint(panicValue), "PEM") && !strings.Contains(fmt.Sprint(panicValue), "certificate") {
		t.Fatalf("TLS startup panic = %v, want key-pair loading error", panicValue)
	}
	routeTestRequireFailedStartupState(t, e)
}

func TestLifecycleListenErrorPanicsWithoutServer(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, *engine)
		want  string
	}{
		{
			name: "invalid port",
			setup: func(_ *testing.T, e *engine) {
				e.cfg.Port = "70000"
			},
			want: "invalid port",
		},
		{
			name: "address already in use",
			setup: func(t *testing.T, e *engine) {
				listener, err := net.Listen("tcp", ":0")
				if err != nil {
					t.Fatalf("reserve listening port: %v", err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				e.cfg.Port = routeTestPort(listener.Addr().String())
			},
			want: "bind",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := routeTestNewEngine(t)
			tt.setup(t, e)
			panicValue := testRequirePanic(t, e.run)
			if !strings.Contains(fmt.Sprint(panicValue), tt.want) {
				t.Fatalf("listen failure panic = %v, want substring %q", panicValue, tt.want)
			}
			routeTestRequireFailedStartupState(t, e)
		})
	}
}
