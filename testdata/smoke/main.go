package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gblgo/gbl"
)

type smokeLogger struct {
	errors    atomic.Int64
	listening chan string
}

func (*smokeLogger) Info(string, ...any)    {}
func (*smokeLogger) Warn(string, ...any)    {}
func (l *smokeLogger) Error(string, ...any) { l.errors.Add(1) }
func (l *smokeLogger) Print(msg string, _ ...any) {
	for line := range strings.SplitSeq(msg, "\n") {
		if strings.HasPrefix(line, "  listening  ") {
			l.listening <- strings.TrimSpace(strings.TrimPrefix(line, "  listening  "))
			return
		}
	}
}

type smokeUser struct {
	Id   int    `json:"id"`
	Name string `json:"name"`
}

func (u smokeUser) Validate() error {
	if u.Name == "invalid" {
		return fmt.Errorf("invalid user")
	}
	return nil
}

type smokeSliceHolder struct {
	Values []int `json:"values"`
}

type smokeWriterInterface interface {
	http.ResponseWriter
}

type smokeTypedNilError struct{}

func (*smokeTypedNilError) Error() string { panic("typed nil receiver") }

func smokeHealth() string { return "ok" }

func smokeNormal(c *gbl.Context) string {
	global, _ := c.Get[bool]("global")
	group, _ := c.Get[bool]("group")
	return fmt.Sprintf("normal:%v:%v", global, group)
}

func smokeUserByID(id int, verbose bool) string {
	return fmt.Sprintf("%d:%v", id, verbose)
}

func smokeJSON(user smokeUser) smokeUser { return user }

func smokeForm(name string, age int) string { return fmt.Sprintf("%s:%d", name, age) }

func smokeReplay(name string) string { return name }

func smokeUpload(file multipart.FileHeader, note string) string {
	return fmt.Sprintf("%s:%s", file.Filename, note)
}

func smokePointerCount(count *int) string {
	if count == nil {
		return "nil"
	}
	return strconv.Itoa(*count)
}

func smokeSliceTop(values []int) string {
	if values == nil {
		return "nil"
	}
	return fmt.Sprintf("%v", values)
}

func smokeSliceStruct(value smokeSliceHolder) string {
	if value.Values == nil {
		return "nil"
	}
	return fmt.Sprintf("%v", value.Values)
}

func smokeQuery(name string) string { return name }

func smokeWriter(w smokeWriterInterface) string {
	_, flush := w.(http.Flusher)
	_, hijack := w.(http.Hijacker)
	_, push := w.(http.Pusher)
	return fmt.Sprintf("flush=%v hijack=%v push=%v", flush, hijack, push)
}

func smokeTypedNil() error {
	var err *smokeTypedNilError
	return err
}

func smokeRange416(w http.ResponseWriter) string {
	w.Header().Set("Content-Range", "bytes */2048")
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	return strings.Repeat("x", 2048)
}

func smokeAbortJSON(c *gbl.Context) {
	c.AbortWithStatusJSON(http.StatusInternalServerError, make(chan int))
}

func smokeFileSliceValues(files []multipart.FileHeader) string {
	if files == nil {
		return "nil"
	}
	return fmt.Sprintf("len=%d", len(files))
}

func smokeFileSlicePointers(files []*multipart.FileHeader) string {
	if files == nil {
		return "nil"
	}
	return fmt.Sprintf("len=%d", len(files))
}

func smokeGzip() string { return strings.Repeat("gbl-smoke-", 200) }

func smokeEvents(s gbl.SSEWriter) {
	_ = s.Send(map[string]int{"tick": 1})
}

func smokeConcurrentEvents(s gbl.SSEWriter) {
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = s.Send(i)
		}(i)
	}
	wg.Wait()
}

func smokePanic() string { panic("smoke panic") }

func smokeValidate(user smokeUser) string { return user.Name }

func smokeCreated(w http.ResponseWriter) chan int {
	w.WriteHeader(http.StatusCreated)
	return make(chan int)
}

func smokeMeta304(w http.ResponseWriter) {
	w.Header().Set("ETag", `"v1"`)
	w.WriteHeader(http.StatusNotModified)
}

func smokeMeta416(w http.ResponseWriter) {
	w.Header().Set("Content-Range", "bytes */100")
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

func smokeSwitch(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusSwitchingProtocols)
}

func smokeHeadGet(w http.ResponseWriter) string {
	w.Header().Set("X-Route", "get")
	return "get"
}

func smokeHeadHead(w http.ResponseWriter) {
	w.Header().Set("X-Route", "explicit-head")
	w.WriteHeader(http.StatusNoContent)
}

func smokeFallbackGet(w http.ResponseWriter) string {
	w.Header().Set("X-Route", "fallback-get")
	return "fallback"
}

type smokeResult struct {
	status int
	header http.Header
	body   string
}

func smokeRequest(client *http.Client, base, method, path, contentType string, body []byte, headers map[string]string) smokeResult {
	req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(err)
	}
	return smokeResult{status: resp.StatusCode, header: resp.Header.Clone(), body: string(data)}
}

func smokeDecodeGzip(body string) (string, error) {
	reader, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		return "", err
	}
	data, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil {
		return "", readErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return string(data), nil
}

func smokeMultipart(fieldName, filename string, data []byte, note string) ([]byte, string) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile(fieldName, filename)
	if err != nil {
		panic(err)
	}
	if _, err := part.Write(data); err != nil {
		panic(err)
	}
	if err := writer.WriteField("note", note); err != nil {
		panic(err)
	}
	if err := writer.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes(), writer.FormDataContentType()
}

func smokeRawSwitch(base, origin string) (*http.Response, error) {
	address := strings.TrimPrefix(base, "http://")
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, err
	}
	request := fmt.Sprintf("GET /switch HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nConnection: close\r\n\r\n", address, origin)
	if n, err := io.WriteString(conn, request); err != nil || n != len(request) {
		return nil, fmt.Errorf("write request: n=%d err=%v", n, err)
	}
	req, err := http.NewRequest(http.MethodGet, base+"/switch", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	return resp, nil
}

func smokeSSEIntegers(body string) ([]int, error) {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	var values []int
	for _, frame := range strings.Split(body, "\n\n") {
		if frame == "" {
			continue
		}
		var data []string
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		if len(data) != 1 {
			return nil, fmt.Errorf("frame %q has %d data fields, want 1", frame, len(data))
		}
		value, err := strconv.Atoi(data[0])
		if err != nil {
			return nil, fmt.Errorf("frame %q payload %q is not an integer: %w", frame, data[0], err)
		}
		values = append(values, value)
	}
	return values, nil
}

func smokeConfigure(logger *smokeLogger) {
	gbl.SetLogger(logger)
	gbl.SetConfig(&gbl.Config{
		Port:              "0",
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
	})
	gbl.SetMaxBodySize(1 << 20)
	gbl.SetMaxFileSize(1024)
	gbl.SetMaxUploadFileSize(4096)
	gbl.SetCorsConfig(&gbl.CorsConfig{
		AllowedOrigins: []string{"https://allowed.example"},
		AllowedMethods: []string{"GET", "POST", "HEAD", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type"},
		ExposedHeaders: []string{"X-Test"},
		MaxAge:         time.Minute,
	})

	gbl.Use(func(c *gbl.Context) {
		c.Set("global", true)
		if c.Path() == "/replay" {
			prefix := make([]byte, 1)
			if _, err := io.ReadFull(c.Body(), prefix); err != nil {
				panic(err)
			}
		}
		c.Next()
	})
	gbl.Use(gbl.Compress(gbl.BestSpeed))

	api := gbl.Group("/api")
	api.GroupUse(func(c *gbl.Context) {
		c.Set("group", true)
		c.Next()
	})
	api.Get("/normal", smokeNormal)

	gbl.Get("/health", smokeHealth)
	gbl.Get("/normal", smokeNormal)
	gbl.Get("/user/:id", smokeUserByID)
	gbl.Post("/json", smokeJSON)
	gbl.Post("/form", smokeForm)
	gbl.Post("/replay", smokeReplay)
	gbl.Post("/upload", smokeUpload)
	gbl.Post("/pointer-count", smokePointerCount)
	gbl.Get("/slice-top", smokeSliceTop)
	gbl.Get("/slice-struct", smokeSliceStruct)
	gbl.Get("/query", smokeQuery)
	gbl.Get("/writer", smokeWriter)
	gbl.Get("/typed-nil", smokeTypedNil)
	gbl.Get("/range416", smokeRange416)
	gbl.Get("/abort-json", smokeAbortJSON)
	gbl.Post("/file-slice-values", smokeFileSliceValues)
	gbl.Post("/file-slice-pointers", smokeFileSlicePointers)
	gbl.Get("/gzip", smokeGzip)
	gbl.Get("/events", smokeEvents)
	gbl.Get("/concurrent-events", smokeConcurrentEvents)
	gbl.Get("/panic", smokePanic)
	gbl.Post("/validate", smokeValidate)
	gbl.Get("/created", smokeCreated)
	gbl.Get("/meta304", smokeMeta304)
	gbl.Get("/meta416", smokeMeta416)
	gbl.Get("/switch", smokeSwitch)
	gbl.Get("/head", smokeHeadGet)
	gbl.Head("/head", smokeHeadHead)
	gbl.Get("/fallback", smokeFallbackGet)
}

func smokeWaitReady(client *http.Client, base string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
		if err != nil {
			panic(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			lastErr = fmt.Errorf("health status = %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			panic(fmt.Sprintf("smoke server did not become ready: %v (last error: %v)", ctx.Err(), lastErr))
		case <-ticker.C:
		}
	}
}

func smokeShutdown(client *http.Client, runDone <-chan struct{}) {
	client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := gbl.Shutdown(ctx); err != nil {
		panic(err)
	}
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		panic("smoke Run did not return after Shutdown")
	}
}

func smokeCheck(name string, ok bool, detail string) {
	if !ok {
		fmt.Fprintf(os.Stderr, "FAIL %s: %s\n", name, detail)
		os.Exit(1)
	}
	fmt.Printf("PASS %s\n", name)
}

func smokeRunChecks(client *http.Client, base string, logger *smokeLogger) {
	res := smokeRequest(client, base, http.MethodGet, "/api/normal", "", nil, nil)
	smokeCheck("group middleware", res.status == 200 && res.body == "normal:true:true", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodGet, "/user/42?verbose=true", "", nil, nil)
	smokeCheck("path and query binding", res.status == 200 && res.body == "42:true", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodPost, "/json", "application/json", []byte(`{"id":7,"name":"alice"}`), nil)
	var gotUser smokeUser
	jsonErr := json.Unmarshal([]byte(res.body), &gotUser)
	smokeCheck("JSON binding", res.status == http.StatusOK && jsonErr == nil &&
		strings.HasPrefix(res.header.Get("Content-Type"), "application/json") && gotUser == (smokeUser{Id: 7, Name: "alice"}),
		fmt.Sprintf("status=%d content_type=%q body=%q decode_err=%v", res.status, res.header.Get("Content-Type"), res.body, jsonErr))
	res = smokeRequest(client, base, http.MethodPost, "/json", "application/json", []byte(`{"unknown":`), nil)
	smokeCheck("malformed flat JSON", res.status == http.StatusBadRequest, fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodPost, "/form", "application/x-www-form-urlencoded", []byte("name=alice&age=9"), nil)
	smokeCheck("form binding", res.status == 200 && res.body == "alice:9", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodPost, "/replay", "application/x-www-form-urlencoded", []byte("name=replayed"), nil)
	smokeCheck("body replay", res.status == 200 && res.body == "replayed", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	mp, mpType := smokeMultipart("file", "a.txt", bytes.Repeat([]byte("x"), 3000), "hello")
	res = smokeRequest(client, base, http.MethodPost, "/upload", mpType, mp, nil)
	smokeCheck("multipart binding", res.status == 200 && res.body == "a.txt:hello", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	mp, mpType = smokeMultipart("file", "big.txt", bytes.Repeat([]byte("x"), 5000), "hello")
	res = smokeRequest(client, base, http.MethodPost, "/upload", mpType, mp, nil)
	smokeCheck("multipart hard cap", res.status == http.StatusRequestEntityTooLarge, fmt.Sprintf("status=%d", res.status))

	mp, mpType = smokeMultipart("count", "count.txt", []byte("x"), "")
	res = smokeRequest(client, base, http.MethodPost, "/pointer-count", mpType, mp, nil)
	smokeCheck("file does not activate scalar pointer", res.status == 200 && res.body == "nil", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodGet, "/slice-top", "", nil, nil)
	smokeCheck("missing top-level slice", res.status == 200 && res.body == "nil", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	res = smokeRequest(client, base, http.MethodGet, "/slice-struct", "", nil, nil)
	smokeCheck("missing struct slice", res.status == 200 && res.body == "nil", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodGet, "/query?name=ok", "", nil, nil)
	smokeCheck("query binding", res.status == 200 && res.body == "ok", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	var queryMany strings.Builder
	queryMany.WriteString("name=hidden")
	for i := 0; i < 10000; i++ {
		queryMany.WriteString("&x")
		queryMany.WriteString(strconv.Itoa(i))
		queryMany.WriteString("=1")
	}
	res = smokeRequest(client, base, http.MethodGet, "/query?"+queryMany.String(), "", nil, nil)
	smokeCheck("query parameter limit", res.status == http.StatusBadRequest, fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodGet, "/writer", "", nil, nil)
	smokeCheck("custom writer capabilities", res.status == 200 && res.body == "flush=true hijack=true push=false", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	res = smokeRequest(client, base, http.MethodGet, "/typed-nil", "", nil, nil)
	smokeCheck("typed nil error", res.status == 200 && res.body == "", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	res = smokeRequest(client, base, http.MethodGet, "/range416", "", nil, map[string]string{"Accept-Encoding": "gzip"})
	smokeCheck("compressed 416 metadata", res.status == http.StatusRequestedRangeNotSatisfiable &&
		res.header.Get("Content-Range") == "bytes */2048" && res.header.Get("Content-Encoding") == "gzip",
		fmt.Sprintf("status=%d range=%q encoding=%q", res.status, res.header.Get("Content-Range"), res.header.Get("Content-Encoding")))
	abortErrorsBefore := logger.errors.Load()
	res = smokeRequest(client, base, http.MethodGet, "/abort-json", "", nil, nil)
	smokeCheck("abort JSON serialization log", res.status == 500 && res.body == "response serialization failed" &&
		logger.errors.Load() == abortErrorsBefore+1,
		fmt.Sprintf("status=%d body=%q error_logs=%d", res.status, res.body, logger.errors.Load()-abortErrorsBefore))
	res = smokeRequest(client, base, http.MethodPost, "/file-slice-values", "multipart/form-data; boundary=empty", []byte("--empty--\r\n"), nil)
	smokeCheck("missing file value slice", res.status == 200 && res.body == "nil", fmt.Sprintf("status=%d body=%q", res.status, res.body))
	res = smokeRequest(client, base, http.MethodPost, "/file-slice-pointers", "multipart/form-data; boundary=empty", []byte("--empty--\r\n"), nil)
	smokeCheck("missing file pointer slice", res.status == 200 && res.body == "nil", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	gzipClient := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableCompression: true}}
	defer gzipClient.CloseIdleConnections()
	res = smokeRequest(gzipClient, base, http.MethodGet, "/gzip", "", nil, map[string]string{"Accept-Encoding": "gzip"})
	gzipBody, gzipErr := smokeDecodeGzip(res.body)
	smokeCheck("gzip", res.status == http.StatusOK && res.header.Get("Content-Encoding") == "gzip" &&
		gzipErr == nil && gzipBody == strings.Repeat("gbl-smoke-", 200),
		fmt.Sprintf("status=%d encoding=%q decoded_bytes=%d decode_err=%v", res.status, res.header.Get("Content-Encoding"), len(gzipBody), gzipErr))

	res = smokeRequest(client, base, http.MethodGet, "/events", "", nil, nil)
	smokeCheck("SSE", res.status == 200 && strings.HasPrefix(res.header.Get("Content-Type"), "text/event-stream") &&
		strings.Contains(res.body, `data: {"tick":1}`), fmt.Sprintf("status=%d body=%q", res.status, res.body))
	res = smokeRequest(client, base, http.MethodGet, "/concurrent-events", "", nil, nil)
	sseValues, sseErr := smokeSSEIntegers(res.body)
	var sseSeen [16]bool
	sseUnique := sseErr == nil && len(sseValues) == len(sseSeen)
	if sseUnique {
		for _, value := range sseValues {
			if value < 0 || value >= len(sseSeen) || sseSeen[value] {
				sseUnique = false
				break
			}
			sseSeen[value] = true
		}
	}
	smokeCheck("concurrent SSE", res.status == http.StatusOK &&
		strings.HasPrefix(res.header.Get("Content-Type"), "text/event-stream") && sseUnique,
		fmt.Sprintf("status=%d events=%v parse_err=%v", res.status, sseValues, sseErr))

	res = smokeRequest(client, base, http.MethodGet, "/panic", "", nil, nil)
	smokeCheck("panic recovery", res.status == 500 && res.body == "Internal Server Error", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	res = smokeRequest(client, base, http.MethodPost, "/validate", "application/json", []byte(`{"id":1,"name":"invalid"}`), nil)
	smokeCheck("validation", res.status == 400 && res.body == "invalid user", fmt.Sprintf("status=%d body=%q", res.status, res.body))

	errorsBefore := logger.errors.Load()
	res = smokeRequest(client, base, http.MethodGet, "/created", "", nil, nil)
	smokeCheck("serialization failure after 201", res.status == 201 && res.body == "" && logger.errors.Load() == errorsBefore+1,
		fmt.Sprintf("status=%d body=%q error_logs=%d", res.status, res.body, logger.errors.Load()-errorsBefore))

	res = smokeRequest(client, base, http.MethodGet, "/meta304", "", nil, nil)
	smokeCheck("304 metadata", res.status == 304 && res.header.Get("ETag") == `"v1"`, fmt.Sprintf("status=%d etag=%q", res.status, res.header.Get("ETag")))
	res = smokeRequest(client, base, http.MethodGet, "/meta416", "", nil, nil)
	smokeCheck("416 metadata", res.status == 416 && res.header.Get("Content-Range") == "bytes */100", fmt.Sprintf("status=%d range=%q", res.status, res.header.Get("Content-Range")))

	res = smokeRequest(client, base, http.MethodGet, "/normal", "", nil, map[string]string{"Origin": "https://allowed.example"})
	smokeCheck("CORS allowed origin", res.header.Get("Access-Control-Allow-Origin") == "https://allowed.example", fmt.Sprintf("allow-origin=%q", res.header.Get("Access-Control-Allow-Origin")))
	raw, rawErr := smokeRawSwitch(base, "https://denied.example")
	corsStatus := 0
	hasAllowOrigin := false
	if rawErr == nil {
		corsStatus = raw.StatusCode
		_, hasAllowOrigin = raw.Header[http.CanonicalHeaderKey("Access-Control-Allow-Origin")]
	}
	smokeCheck("CORS 101 policy", rawErr == nil && corsStatus == http.StatusSwitchingProtocols && !hasAllowOrigin,
		fmt.Sprintf("err=%v status=%d allow_origin_present=%t", rawErr, corsStatus, hasAllowOrigin))

	res = smokeRequest(client, base, http.MethodHead, "/head", "", nil, nil)
	smokeCheck("explicit HEAD", res.status == 204 && res.header.Get("X-Route") == "explicit-head" && res.body == "", fmt.Sprintf("status=%d route=%q", res.status, res.header.Get("X-Route")))
	res = smokeRequest(client, base, http.MethodHead, "/fallback", "", nil, nil)
	smokeCheck("HEAD fallback", res.status == 200 && res.header.Get("X-Route") == "fallback-get" && res.body == "", fmt.Sprintf("status=%d route=%q", res.status, res.header.Get("X-Route")))
	res = smokeRequest(client, base, http.MethodOptions, "/normal", "", nil, nil)
	smokeCheck("automatic OPTIONS", res.status == 204 && strings.Contains(res.header.Get("Allow"), "GET"), fmt.Sprintf("status=%d allow=%q", res.status, res.header.Get("Allow")))

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := fmt.Sprintf("/user/%d?verbose=true", i)
			got := smokeRequest(client, base, http.MethodGet, path, "", nil, nil)
			if got.status != 200 || got.body != fmt.Sprintf("%d:true", i) {
				errCh <- fmt.Sprintf("%s status=%d body=%q", path, got.status, got.body)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	smokeCheck("concurrent requests", len(errCh) == 0, fmt.Sprintf("workers=%d failures=%d", workers, len(errCh)))
}

func main() {
	signalMode := flag.Bool("signal", false, "wait for SIGINT/SIGTERM after startup")
	readyFile := flag.String("ready-file", "", "write the listening URL before waiting for a signal")
	flag.Parse()

	logger := &smokeLogger{listening: make(chan string, 1)}
	smokeConfigure(logger)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		gbl.Run()
	}()

	var base string
	select {
	case base = <-logger.listening:
	case <-time.After(5 * time.Second):
		panic("smoke server did not publish its listening address")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	smokeWaitReady(client, base)

	if *signalMode {
		if *readyFile == "" {
			panic("signal mode requires -ready-file")
		}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
		if err := os.WriteFile(*readyFile, []byte(base), 0o600); err != nil {
			panic(err)
		}
		select {
		case <-signals:
		case <-runDone:
			select {
			case <-signals:
				fmt.Println("PASS signal shutdown")
			default:
				panic("Run exited before shutdown signal")
			}
			return
		case <-time.After(15 * time.Second):
			panic("timed out waiting for shutdown signal")
		}
		select {
		case <-runDone:
			fmt.Println("PASS signal shutdown")
		case <-time.After(5 * time.Second):
			panic("Run did not return after shutdown signal")
		}
		return
	}

	smokeRunChecks(client, base, logger)
	smokeShutdown(client, runDone)
	fmt.Println("EXTERNAL SMOKE: PASS")
}
