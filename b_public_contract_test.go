// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gblgo/gbl"
)

const publicContractScenarioEnv = "GBL_PUBLIC_CONTRACT_SCENARIO"

type publicContractUser struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func (u publicContractUser) Validate() error {
	if u.Name == "invalid" {
		return fmt.Errorf("invalid user")
	}
	return nil
}

type publicContractForm struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

type publicContractLogger struct {
	mu        sync.Mutex
	records   []string
	listening chan string
}

func (l *publicContractLogger) Info(msg string, _ ...any)  { l.record("INFO", msg) }
func (l *publicContractLogger) Warn(msg string, _ ...any)  { l.record("WARN", msg) }
func (l *publicContractLogger) Error(msg string, _ ...any) { l.record("ERROR", msg) }

func (l *publicContractLogger) Print(msg string, _ ...any) {
	l.record("PRINT", msg)
	if l.listening == nil {
		return
	}
	for line := range strings.SplitSeq(msg, "\n") {
		if strings.HasPrefix(line, "  listening  ") {
			select {
			case l.listening <- strings.TrimSpace(strings.TrimPrefix(line, "  listening  ")):
			default:
			}
			return
		}
	}
}

func (l *publicContractLogger) record(level, msg string) {
	l.mu.Lock()
	l.records = append(l.records, level+":"+msg)
	l.mu.Unlock()
}

func (l *publicContractLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.records...)
}

type publicContractTrace struct {
	mu     sync.Mutex
	events []string
}

func (t *publicContractTrace) add(event string) {
	t.mu.Lock()
	t.events = append(t.events, event)
	t.mu.Unlock()
}

func (t *publicContractTrace) reset() {
	t.mu.Lock()
	t.events = nil
	t.mu.Unlock()
}

func (t *publicContractTrace) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.events...)
}

type publicContractResponse struct {
	status int
	header http.Header
	body   []byte
}

type publicContractServer struct {
	base   string
	client *http.Client
	done   chan struct{}
	runErr error
}

// The public API mutates one process-wide engine, so the contract suite runs in
// a fresh test subprocess instead of sharing defaultEngine with white-box tests.
func TestPublicAPIContracts(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestPublicAPIContractHelper$", "-test.v")
	cmd.Env = append(os.Environ(), publicContractScenarioEnv+"=full")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("public API contract subprocess failed: %v\n%s", err, output)
	}
	t.Logf("public API contract subprocess passed:\n%s", output)
}

func TestPublicAPIContractHelper(t *testing.T) {
	if os.Getenv(publicContractScenarioEnv) == "" {
		t.Skip("public API contract subprocess helper")
	}
	publicContractRun(t)
}

func publicContractRun(t *testing.T) {
	logger := &publicContractLogger{listening: make(chan string, 1)}
	gbl.SetLogger(logger)
	gbl.Info("info", "key", 1)
	gbl.Warn("warn", "key", 2)
	gbl.Error("error", "key", 3)
	gbl.Print("print", "key", 4)
	if got, want := logger.snapshot(), []string{"INFO:info", "WARN:warn", "ERROR:error", "PRINT:print"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("package logger records = %v, want %v", got, want)
	}

	gbl.SetConfig(&gbl.Config{
		Port:              "0",
		ReadTimeout:       5 * time.Second,
		ReadHeaderTimeout: 2 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       time.Minute,
	})
	gbl.SetCorsConfig(&gbl.CorsConfig{
		AllowedOrigins: []string{"https://allowed.example"},
		AllowedMethods: []string{http.MethodGet, http.MethodPost, http.MethodHead, http.MethodOptions},
		AllowedHeaders: []string{"Content-Type"},
		MaxAge:         time.Minute,
	})
	gbl.SetMaxBodySize(1 << 20)
	gbl.SetMaxFileSize(1024)
	gbl.SetMaxUploadFileSize(4096)
	gbl.SetCompress(gbl.DefaultCompression)

	t.Run("single-use setters", func(t *testing.T) {
		cases := []struct {
			name string
			call func()
		}{
			{name: "logger", call: func() { gbl.SetLogger(&publicContractLogger{}) }},
			{name: "config", call: func() { gbl.SetConfig(&gbl.Config{Port: "1"}) }},
			{name: "cors", call: func() { gbl.SetCorsConfig(&gbl.CorsConfig{}) }},
			{name: "body size", call: func() { gbl.SetMaxBodySize(2 << 20) }},
			{name: "file size", call: func() { gbl.SetMaxFileSize(2 << 10) }},
			{name: "upload size", call: func() { gbl.SetMaxUploadFileSize(8 << 10) }},
			{name: "compress", call: func() { gbl.SetCompress(gbl.BestSpeed) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				publicContractRequirePanic(t, tc.call)
			})
		}
	})

	trace := &publicContractTrace{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHandler)
	sseCompleted := make(chan struct{}, 1)
	var sseCompletions atomic.Int32

	gbl.Use(func(c *gbl.Context) {
		trace.add("global-before")
		c.Next()
		trace.add("global-after")
	})
	group := gbl.Group("/api")
	group = group.GroupUse(func(c *gbl.Context) {
		trace.add("group-before")
		c.Next()
		trace.add("group-after")
	})
	group.Post("/users", func(user publicContractUser) string {
		trace.add("handler")
		return user.Name
	})
	group.Get("/query", func(c *gbl.Context) string { return c.Query("name") })
	group.Post("/form", func(form publicContractForm) string {
		return fmt.Sprintf("%s:%d", form.Name, form.Age)
	})
	group.Post("/upload", func(file multipart.FileHeader, note string) string {
		return fmt.Sprintf("%s:%s", file.Filename, note)
	})
	group.Get("/abort", func(c *gbl.Context) {
		trace.add("handler")
		c.AbortWithStatusString(http.StatusConflict, "conflict")
	})

	gbl.Get("/items/:id", func(c *gbl.Context) string { return "item:" + c.PathParam("id") })
	gbl.Head("/head", func(w http.ResponseWriter) {
		w.Header().Set("X-Route", "explicit-head")
		w.WriteHeader(http.StatusNoContent)
	})
	gbl.Get("/head", func(w http.ResponseWriter) string {
		w.Header().Set("X-Route", "get")
		return "get"
	})
	gbl.Get("/text", func(w http.ResponseWriter) string {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		return "created"
	})
	gbl.Get("/cors", func() string { return "cors" })
	gbl.Get("/gzip", func() string { return strings.Repeat("gbl-contract-", 100) })
	gbl.Get("/events", func(stream gbl.SSEWriter) {
		stream.OnComplete(func() {
			if sseCompletions.Add(1) == 1 {
				sseCompleted <- struct{}{}
			}
		})
		_ = stream.Send(map[string]int{"tick": 1})
	})
	gbl.Get("/slow", func() string {
		close(entered)
		<-release
		return "done"
	})
	gbl.Get("/health", func() string { return "ok" })

	server := publicContractStartServer(t, logger)

	t.Run("routing and response contracts", func(t *testing.T) {
		resp := publicContractRequest(t, server.client, http.MethodGet, server.base+"/items/42", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "item:42")

		resp = publicContractRequest(t, server.client, http.MethodHead, server.base+"/items/42", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "")

		resp = publicContractRequest(t, server.client, http.MethodHead, server.base+"/head", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusNoContent, "")
		if got := resp.header.Get("X-Route"); got != "explicit-head" {
			t.Fatalf("explicit HEAD route = %q, want explicit-head", got)
		}

		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/missing", nil, "", nil)
		if resp.status != http.StatusNotFound || resp.header.Get("Allow") != "" {
			t.Fatalf("missing route = (%d, Allow %q), want 404 without Allow", resp.status, resp.header.Get("Allow"))
		}

		resp = publicContractRequest(t, server.client, http.MethodPut, server.base+"/items/42", nil, "", nil)
		if resp.status != http.StatusMethodNotAllowed {
			t.Fatalf("wrong method status = %d, want 405", resp.status)
		}
		publicContractRequireAllow(t, resp.header.Get("Allow"), http.MethodGet, http.MethodHead, http.MethodOptions)

		resp = publicContractRequest(t, server.client, http.MethodOptions, server.base+"/items/42", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusNoContent, "")
		publicContractRequireAllow(t, resp.header.Get("Allow"), http.MethodGet, http.MethodHead, http.MethodOptions)

		resp = publicContractRequest(t, server.client, http.MethodTrace, server.base+"/items/42", nil, "", nil)
		if resp.status != http.StatusNotImplemented || resp.header.Get("Allow") != "" {
			t.Fatalf("unsupported method = (%d, Allow %q), want 501 without Allow", resp.status, resp.header.Get("Allow"))
		}

		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/text", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusCreated, "created")
		if got := resp.header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Fatalf("text Content-Type = %q", got)
		}
	})

	t.Run("binding contracts", func(t *testing.T) {
		resp := publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/users", []byte(`{"id":7,"name":"alice"}`), "application/json", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "alice")

		resp = publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/users", []byte(`{"unknown":`), "application/json", nil)
		if resp.status != http.StatusBadRequest {
			t.Fatalf("malformed JSON status = %d, want 400", resp.status)
		}

		resp = publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/users", []byte(`{"id":1,"name":"invalid"}`), "application/json", nil)
		publicContractRequireResponse(t, resp, http.StatusBadRequest, "invalid user")

		resp = publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/form?name=query", []byte("name=body&age=9"), "application/x-www-form-urlencoded", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "body:9")

		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/api/query?name=ok", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "ok")

		body, contentType := publicContractMultipart(t, "file", "a.txt", []byte("hello"), "hello")
		resp = publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/upload", body, contentType, nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "a.txt:hello")

		body, contentType = publicContractMultipart(t, "file", "large.txt", bytes.Repeat([]byte("x"), 5000), "hello")
		resp = publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/upload", body, contentType, nil)
		if resp.status != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversize multipart file status = %d, want 413", resp.status)
		}
	})

	t.Run("middleware ordering and abort", func(t *testing.T) {
		trace.reset()
		resp := publicContractRequest(t, server.client, http.MethodPost, server.base+"/api/users", []byte(`{"id":1,"name":"alice"}`), "application/json", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "alice")
		want := []string{"global-before", "group-before", "handler", "group-after", "global-after"}
		if got := trace.snapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("middleware trace = %v, want %v", got, want)
		}

		trace.reset()
		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/api/abort", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusConflict, "conflict")
		want = []string{"global-before", "group-before", "handler"}
		if got := trace.snapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("abort trace = %v, want %v", got, want)
		}
	})

	t.Run("query parameter boundary precedes middleware", func(t *testing.T) {
		atLimit := "name=ok&" + strings.Repeat("noise=x&", maxPublicContractQueryParameters-2) + "last=x"
		trace.reset()
		resp := publicContractRequest(t, server.client, http.MethodGet, server.base+"/api/query?"+atLimit, nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "ok")

		overLimit := "name=hidden&" + strings.Repeat("noise=x&", maxPublicContractQueryParameters-1) + "last=x"
		trace.reset()
		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/api/query?"+overLimit, nil, "", nil)
		if resp.status != http.StatusBadRequest {
			t.Fatalf("over-limit query status = %d, want 400", resp.status)
		}
		if got := trace.snapshot(); len(got) != 0 {
			t.Fatalf("over-limit query entered middleware: %v", got)
		}
	})

	t.Run("CORS contracts", func(t *testing.T) {
		headers := map[string]string{"Origin": "https://allowed.example"}
		resp := publicContractRequest(t, server.client, http.MethodGet, server.base+"/cors", nil, "", headers)
		publicContractRequireResponse(t, resp, http.StatusOK, "cors")
		if got := resp.header.Get("Access-Control-Allow-Origin"); got != "https://allowed.example" {
			t.Fatalf("allowed CORS origin = %q", got)
		}

		resp = publicContractRequest(t, server.client, http.MethodGet, server.base+"/cors", nil, "", map[string]string{"Origin": "https://denied.example"})
		if got := resp.header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("denied CORS origin = %q, want absent", got)
		}

		resp = publicContractRequest(t, server.client, http.MethodOptions, server.base+"/cors", nil, "", map[string]string{
			"Origin":                        "https://allowed.example",
			"Access-Control-Request-Method": http.MethodPost,
		})
		publicContractRequireResponse(t, resp, http.StatusNoContent, "")
		if got := resp.header.Get("Access-Control-Allow-Origin"); got != "https://allowed.example" {
			t.Fatalf("preflight origin = %q", got)
		}
		if got := resp.header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodPost) {
			t.Fatalf("preflight methods = %q, want POST", got)
		}
		if got := resp.header.Get("Access-Control-Max-Age"); got != "60" {
			t.Fatalf("preflight max-age = %q, want 60", got)
		}
	})

	t.Run("compression contract", func(t *testing.T) {
		transport := &http.Transport{DisableCompression: true}
		client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
		defer transport.CloseIdleConnections()
		resp := publicContractRequest(t, client, http.MethodGet, server.base+"/gzip", nil, "", map[string]string{"Accept-Encoding": "gzip"})
		if resp.status != http.StatusOK || resp.header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("gzip response = (%d, %q)", resp.status, resp.header.Get("Content-Encoding"))
		}
		if got := strings.Join(resp.header.Values("Vary"), ","); !strings.Contains(got, "Accept-Encoding") {
			t.Fatalf("gzip Vary = %q, want Accept-Encoding", got)
		}
		reader, err := gzip.NewReader(bytes.NewReader(resp.body))
		if err != nil {
			t.Fatalf("open gzip response: %v", err)
		}
		body, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("read gzip response: read=%v close=%v", readErr, closeErr)
		}
		if want := strings.Repeat("gbl-contract-", 100); string(body) != want {
			t.Fatalf("gzip body = %q, want %q", body, want)
		}

		resp = publicContractRequest(t, client, http.MethodGet, server.base+"/gzip", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, strings.Repeat("gbl-contract-", 100))
		if got := resp.header.Get("Content-Encoding"); got != "" {
			t.Fatalf("plain response Content-Encoding = %q, want absent", got)
		}
	})

	t.Run("SSE contract", func(t *testing.T) {
		resp := publicContractRequest(t, server.client, http.MethodGet, server.base+"/events", nil, "", nil)
		publicContractRequireResponse(t, resp, http.StatusOK, "data: {\"tick\":1}\n\n")
		if got := resp.header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
			t.Fatalf("SSE Content-Type = %q", got)
		}
		select {
		case <-sseCompleted:
		case <-time.After(2 * time.Second):
			t.Fatal("SSE OnComplete callback did not run")
		}
		if got := sseCompletions.Load(); got != 1 {
			t.Fatalf("SSE OnComplete calls = %d, want 1", got)
		}
	})

	t.Run("assembly freezes after Run", func(t *testing.T) {
		publicContractRequirePanic(t, func() { gbl.Get("/late", func() string { return "late" }) })
		publicContractRequirePanic(t, func() { gbl.SetConfig(&gbl.Config{Port: "2"}) })
		publicContractRequirePanic(t, func() { gbl.SetLogger(&publicContractLogger{}) })
		publicContractRequirePanic(t, func() { gbl.SetCompress(gbl.BestSpeed) })
	})

	t.Run("Shutdown drains active requests", func(t *testing.T) {
		type requestResult struct {
			response publicContractResponse
			err      error
		}
		requestDone := make(chan requestResult, 1)
		go func() {
			response, err := publicContractDo(server.client, http.MethodGet, server.base+"/slow", nil, "", nil)
			requestDone <- requestResult{response: response, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("slow handler did not start")
		}

		shutdownDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			shutdownDone <- gbl.Shutdown(ctx)
		}()
		select {
		case err := <-shutdownDone:
			t.Fatalf("Shutdown returned before active request completed: %v", err)
		case <-time.After(50 * time.Millisecond):
		}

		releaseHandler()
		select {
		case result := <-requestDone:
			if result.err != nil {
				t.Fatalf("slow request failed: %v", result.err)
			}
			publicContractRequireResponse(t, result.response, http.StatusOK, "done")
		case <-time.After(2 * time.Second):
			t.Fatal("slow request did not complete")
		}
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Shutdown did not return")
		}
		select {
		case <-server.done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after Shutdown")
		}
		if server.runErr != nil {
			t.Fatalf("Run failed: %v", server.runErr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := gbl.Shutdown(ctx); err != nil {
			t.Fatalf("repeated Shutdown: %v", err)
		}
	})
}

const maxPublicContractQueryParameters = 10000

func publicContractMultipart(t *testing.T, fieldName, filename string, data []byte, note string) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	if err := writer.WriteField("note", note); err != nil {
		t.Fatalf("write multipart note: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return body.Bytes(), writer.FormDataContentType()
}

func publicContractStartServer(t *testing.T, logger *publicContractLogger) *publicContractServer {
	t.Helper()
	server := &publicContractServer{done: make(chan struct{})}
	go func() {
		defer close(server.done)
		defer func() {
			if recovered := recover(); recovered != nil {
				server.runErr = fmt.Errorf("panic: %v", recovered)
			}
		}()
		gbl.Run()
	}()

	var base string
	select {
	case base = <-logger.listening:
	case <-server.done:
		t.Fatalf("Run exited before publishing its address: %v", server.runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not publish its listening address")
	}
	server.base = base
	server.client = &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(func() {
		server.client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = gbl.Shutdown(ctx)
		select {
		case <-server.done:
		case <-ctx.Done():
			t.Errorf("Run did not stop during cleanup: %v", ctx.Err())
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		resp, err := publicContractDo(server.client, http.MethodGet, base+"/health", nil, "", nil)
		if err == nil && resp.status == http.StatusOK {
			return server
		}
		select {
		case <-ctx.Done():
			t.Fatalf("server did not become ready: %v (last response: %+v, err: %v)", ctx.Err(), resp, err)
		case <-ticker.C:
		}
	}
}

func publicContractDo(client *http.Client, method, target string, body []byte, contentType string, headers map[string]string) (publicContractResponse, error) {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return publicContractResponse{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return publicContractResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return publicContractResponse{}, err
	}
	return publicContractResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: data}, nil
}

func publicContractRequest(t *testing.T, client *http.Client, method, target string, body []byte, contentType string, headers map[string]string) publicContractResponse {
	t.Helper()
	resp, err := publicContractDo(client, method, target, body, contentType, headers)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

func publicContractRequireResponse(t *testing.T, resp publicContractResponse, status int, body string) {
	t.Helper()
	if resp.status != status || string(resp.body) != body {
		t.Fatalf("response = (%d, %q), want (%d, %q)", resp.status, resp.body, status, body)
	}
}

func publicContractRequireAllow(t *testing.T, header string, want ...string) {
	t.Helper()
	got := make(map[string]bool)
	for _, method := range strings.Split(header, ",") {
		method = strings.TrimSpace(method)
		if method == "" {
			t.Fatalf("Allow contains an empty method: %q", header)
		}
		if got[method] {
			t.Fatalf("Allow contains duplicate method %q: %q", method, header)
		}
		got[method] = true
	}
	wantSet := make(map[string]bool, len(want))
	for _, method := range want {
		wantSet[method] = true
	}
	if !reflect.DeepEqual(got, wantSet) {
		t.Fatalf("Allow = %q (%v), want %v", header, got, want)
	}
}

func publicContractRequirePanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	fn()
}
