// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const requestStreamingTimeout = 2 * time.Second

type requestStreamingChunkBody struct {
	chunks     []string
	reads      int
	closeCalls int
}

func (b *requestStreamingChunkBody) Read(p []byte) (int, error) {
	b.reads++
	if len(b.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.chunks[0])
	if n == len(b.chunks[0]) {
		b.chunks = b.chunks[1:]
	} else {
		b.chunks[0] = b.chunks[0][n:]
	}
	return n, nil
}

func (b *requestStreamingChunkBody) Close() error {
	b.closeCalls++
	return nil
}

func TestPrepareRequestBodyAcceptsOnlyCanonicalBodyMethods(t *testing.T) {
	testWithLimits(t, 4, 8, 128)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			body := &requestStreamingChunkBody{chunks: []string{"data"}}
			r := httptest.NewRequest(method, "/", body)
			r.ContentLength = 5
			err := prepareRequestBody(httptest.NewRecorder(), r)
			if !errors.Is(err, requestBodyTooLargeError) {
				t.Fatalf("prepareRequestBody error = %v, want requestBodyTooLargeError", err)
			}
			if body.reads != 0 {
				t.Fatalf("body reads = %d, want 0 before rejection", body.reads)
			}
		})
	}
	for _, method := range []string{"post", "PoSt", "pUt", "pAtCh"} {
		t.Run(method+" is not a body method", func(t *testing.T) {
			body := &requestStreamingChunkBody{chunks: []string{"data"}}
			r := httptest.NewRequest(method, "/", body)
			r.ContentLength = 5
			if err := prepareRequestBody(httptest.NewRecorder(), r); err != nil {
				t.Fatalf("prepareRequestBody(%q) = %v, want nil", method, err)
			}
			if r.Body != body || body.reads != 0 {
				t.Fatalf("non-canonical method body was prepared or read: body=%p reads=%d", r.Body, body.reads)
			}
		})
	}
}

func TestContextBodyBoundsExplicitReadsForAllMethods(t *testing.T) {
	testWithLimits(t, 4, 8, 128)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			body := &requestStreamingChunkBody{chunks: []string{"data", "extra"}}
			r := httptest.NewRequest(method, "/", body)
			c := &Context{
				request: r,
				writer:  &pooledResponseWriter{w: httptest.NewRecorder()},
			}
			_, err := io.ReadAll(c.Body())
			var maxBytesErr *http.MaxBytesError
			if !errors.As(err, &maxBytesErr) {
				t.Fatalf("Body read error = %v, want MaxBytesError", err)
			}
			if _, ok := r.Body.(*preparedRequestBody); !ok {
				t.Fatal("explicit Body access did not install the bounded wrapper")
			}
		})
	}
}

func TestRawUnknownBodyStreamsFirstChunkAndBoundsReads(t *testing.T) {
	testWithLimits(t, 8, 8, 128)
	body := &requestStreamingChunkBody{chunks: []string{"first", "second"}}
	var (
		called      bool
		readsBefore int
		firstN      int
		firstErr    error
		firstData   string
		total       int
		readErr     error
	)
	e := requestTestEngine(t, http.MethodPost, "/raw", func(c *Context) string {
		called = true
		readsBefore = body.reads
		buf := make([]byte, len("first"))
		firstN, firstErr = c.Body().Read(buf)
		firstData = string(buf[:firstN])
		total = firstN
		for {
			n, err := c.Body().Read(make([]byte, 1))
			total += n
			if err != nil {
				readErr = err
				break
			}
		}
		return "streamed"
	}, nil)
	r := httptest.NewRequest(http.MethodPost, "/raw", body)
	r.Header.Set(contentType, "text/plain")
	r.ContentLength = -1
	r.TransferEncoding = []string{"chunked"}
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "streamed" {
		t.Fatalf("raw response = %d %q, want 200 streamed", recorder.Code, recorder.Body.String())
	}
	if !called || readsBefore != 0 {
		t.Fatalf("handler called=%v, body reads before handler=%d, want true and 0", called, readsBefore)
	}
	if firstN != len("first") || firstErr != nil || firstData != "first" {
		t.Fatalf("first read = (%d, %v, %q), want (5, nil, first)", firstN, firstErr, firstData)
	}
	var maxBytesErr *http.MaxBytesError
	if !errors.As(readErr, &maxBytesErr) {
		t.Fatalf("limiting read error = %v, want MaxBytesError", readErr)
	}
	if total != 8 {
		t.Fatalf("accepted bytes = %d, want 8", total)
	}
}

func TestRawKnownOversizeBodyIsRejectedBeforeHandler(t *testing.T) {
	testWithLimits(t, 8, 8, 128)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			called := false
			e := requestTestEngine(t, method, "/raw", func(*Context) string {
				called = true
				return "unexpected"
			}, nil)
			r := httptest.NewRequest(method, "/raw", strings.NewReader("123456789"))
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, r)
			if recorder.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("raw response = %d %q, want 413", recorder.Code, recorder.Body.String())
			}
			if called {
				t.Fatal("handler ran with a known oversized body")
			}
		})
	}
}

func TestRawChunkedBodyIsNotPreRead(t *testing.T) {
	testWithLimits(t, 8, 8, 128)
	type firstReadResult struct {
		n    int
		err  error
		data string
	}
	type finalReadResult struct {
		total int
		err   error
	}
	type responseResult struct {
		status int
		body   string
		err    error
	}
	firstRead := make(chan firstReadResult, 1)
	finalRead := make(chan finalReadResult, 1)
	e := requestTestEngine(t, http.MethodPost, "/raw", func(c *Context) string {
		buf := make([]byte, len("first"))
		n, err := c.Body().Read(buf)
		firstRead <- firstReadResult{n: n, err: err, data: string(buf[:n])}
		total := n
		for {
			n, err = c.Body().Read(make([]byte, 1))
			total += n
			if err != nil {
				finalRead <- finalReadResult{total: total, err: err}
				break
			}
		}
		return "streamed"
	}, nil)
	server := httptest.NewServer(e)
	defer server.Close()

	reader, writer := io.Pipe()
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	t.Cleanup(cancelRequest)
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, server.URL+"/raw", reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(contentType, "application/octet-stream")
	request.ContentLength = -1
	client := &http.Client{Timeout: 5 * time.Second}
	responseDone := make(chan responseResult, 1)
	go func() {
		response, err := client.Do(request)
		if err != nil {
			responseDone <- responseResult{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		responseDone <- responseResult{status: response.StatusCode, body: string(body), err: err}
	}()

	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, "first")
		writeDone <- err
	}()
	var first firstReadResult
	select {
	case first = <-firstRead:
	case <-time.After(requestStreamingTimeout):
		_ = writer.CloseWithError(errors.New("first chunk was not read"))
		t.Fatal("handler did not read the first chunk before the body completed")
	}
	if first.n != len("first") || first.err != nil || first.data != "first" {
		t.Fatalf("first chunk read = (%d, %v, %q), want (5, nil, first)", first.n, first.err, first.data)
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write first chunk: %v", err)
		}
	case <-time.After(requestStreamingTimeout):
		t.Fatal("writing the first chunk timed out")
	}

	go func() {
		_, err := io.WriteString(writer, "second")
		writeDone <- err
	}()
	var final finalReadResult
	select {
	case final = <-finalRead:
	case <-time.After(requestStreamingTimeout):
		_ = writer.CloseWithError(errors.New("body limit was not enforced"))
		t.Fatal("handler did not observe the body limit")
	}
	var maxBytesErr *http.MaxBytesError
	if !errors.As(final.err, &maxBytesErr) || final.total != 8 {
		t.Fatalf("final read = (%d, %v), want 8 bytes and MaxBytesError", final.total, final.err)
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write second chunk: %v", err)
		}
	case <-time.After(requestStreamingTimeout):
		t.Fatal("writing the second chunk timed out")
	}
	_ = writer.Close()

	var response responseResult
	select {
	case response = <-responseDone:
	case <-time.After(requestStreamingTimeout):
		t.Fatal("raw chunked response timed out")
	}
	if response.err != nil || response.status != http.StatusOK || response.body != "streamed" {
		t.Fatalf("raw chunked response = (%d, %q, %v), want (200, streamed, nil)",
			response.status, response.body, response.err)
	}
}

func TestUnsupportedMediaLimitAndReplay(t *testing.T) {
	testWithLimits(t, 4, 8, 128)
	t.Run("oversize is rejected before handler", func(t *testing.T) {
		called := false
		e := requestTestEngine(t, http.MethodPost, "/query", func(name string) string {
			called = true
			return name
		}, []string{"name"})
		r := httptest.NewRequest(http.MethodPost, "/query?name=ok", strings.NewReader("12345"))
		r.Header.Set(contentType, "text/plain")
		r.ContentLength = -1
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("unsupported-media response = %d %q, want 413", recorder.Code, recorder.Body.String())
		}
		if called {
			t.Fatal("handler ran with an oversized unsupported-media body")
		}
	})

	t.Run("parsing without query keys still enforces limit", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader("12345"))
		r.Header.Set(contentType, "text/plain")
		r.ContentLength = -1
		_, _, _, _, err := requestTestParse(t, r, nil)
		if !errors.Is(err, requestBodyTooLargeError) {
			t.Fatalf("unsupported-media error = %v, want requestBodyTooLargeError", err)
		}
	})

	t.Run("bounded body is replayed", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/query?name=ok", strings.NewReader("data"))
		r.Header.Set(contentType, "text/plain")
		r.ContentLength = -1
		form, _, _, _, err := requestTestParse(t, r, []string{"name"})
		if err != nil {
			t.Fatalf("parse bounded unsupported-media body: %v", err)
		}
		if form.Get("name") != "ok" {
			t.Fatalf("query form = %#v, want name=ok", form)
		}
		replay, ok := r.Body.(*replayRequestBody)
		if !ok || r.ContentLength != 4 {
			t.Fatalf("prepared body = %T, length=%d, want four-byte replay", r.Body, r.ContentLength)
		}
		data, err := io.ReadAll(replay)
		if err != nil || string(data) != "data" {
			t.Fatalf("replayed body = (%q, %v), want (data, nil)", data, err)
		}
	})

	t.Run("read failure remains internal", func(t *testing.T) {
		readFailure := errors.New("unsupported body read failed")
		body := &rrEdgeReadCloser{steps: []rrEdgeReadStep{{err: readFailure}}}
		r := httptest.NewRequest(http.MethodPost, "/query?name=ok", body)
		r.Header.Set(contentType, "text/plain")
		r.ContentLength = -1
		_, _, _, _, err := requestTestParse(t, r, []string{"name"})
		var internal *requestInternalError
		if !errors.As(err, &internal) || !errors.Is(err, readFailure) {
			t.Fatalf("unsupported-media error = %v, want wrapped internal read failure", err)
		}
	})
}

func TestURLEncodedBodyUsesOwnedBufferWithoutCopy(t *testing.T) {
	testWithLimits(t, 4096, 8, 128)
	value := strings.Repeat("x", 512)
	payload := "name=" + value
	r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader(payload))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, newRequestKeySet([]string{"name"}))
	if err != nil {
		t.Fatalf("parse urlencoded body: %v", err)
	}
	t.Cleanup(func() { releasePooledForm(form) })
	if got := form.values.Get("name"); got != value {
		t.Fatalf("form name = %q, want the %d-byte payload value", got, len(value))
	}
	if form.bodyBuffer.Cap() < len(payload) {
		t.Fatalf("owned buffer capacity = %d, want at least %d", form.bodyBuffer.Cap(), len(payload))
	}
	if len(form.body) == 0 || &form.body[0] != &form.bodyBuffer.Bytes()[0] {
		t.Fatal("urlencoded binding body does not alias the form-owned buffer")
	}
}

func TestReplayUnsupportedRequestBodyNil(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Body = nil
	if err := replayUnsupportedRequestBody(r); err != nil {
		t.Fatalf("nil unsupported body: %v", err)
	}
}

func TestCloseBodyLimitConnectionByProtocol(t *testing.T) {
	t.Run("HTTP/1", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.ProtoMajor = 1
		recorder := httptest.NewRecorder()
		closeBodyLimitConnection(r, recorder)
		if !r.Close || recorder.Header().Get("Connection") != "close" {
			t.Fatalf("HTTP/1 close state = (%t, %q), want true and close", r.Close, recorder.Header().Get("Connection"))
		}
	})
	t.Run("HTTP/2", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.ProtoMajor = 2
		recorder := httptest.NewRecorder()
		closeBodyLimitConnection(r, recorder)
		if r.Close || recorder.Header().Get("Connection") != empty {
			t.Fatalf("HTTP/2 close state = (%t, %q), want unchanged", r.Close, recorder.Header().Get("Connection"))
		}
	})
	t.Run("nil request", func(t *testing.T) {
		closeBodyLimitConnection(nil, httptest.NewRecorder())
	})
}

func TestBodyLimitClosesHTTP1Connection(t *testing.T) {
	const limit = 32
	testWithLimits(t, limit, 8, 128)
	e := testNewEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	e.register(methodPost, "/form", func(name string) string { return name })
	e.register(methodGet, "/health", func() string { return "ok" })
	e.generateRoute()
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)

	var dials atomic.Int32
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dials.Add(1)
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	request, err := http.NewRequest(http.MethodPost, server.URL+"/form",
		io.NopCloser(strings.NewReader("name="+strings.Repeat("x", limit))))
	if err != nil {
		t.Fatalf("create oversize request: %v", err)
	}
	request.Header.Set(contentType, xWwwFormUrlencoded)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("send oversize request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d, want 413", response.StatusCode)
	}

	response, err = client.Get(server.URL + "/health")
	if err != nil {
		t.Fatalf("send follow-up request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("follow-up status = %d, want 200", response.StatusCode)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dial count = %d, want a new connection after 413", got)
	}
}

func TestParsedMediaUnknownBodyLimitReturns413(t *testing.T) {
	testWithLimits(t, 32, 8, 128)
	for _, mediaType := range []string{applicationJson, xWwwFormUrlencoded, multipartFormData} {
		t.Run(mediaType, func(t *testing.T) {
			var r *http.Request
			if mediaType == multipartFormData {
				r, _ = testNewMultipart(t, "/body", nil,
					testUpload{field: "upload", filename: "a.txt", body: []byte(strings.Repeat("x", 33))})
			} else {
				r = httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(strings.Repeat("x", 33)))
				r.Header.Set(contentType, mediaType)
			}
			r.ContentLength = -1
			called := false
			e := requestTestEngine(t, http.MethodPost, "/body", func(name string) string {
				called = true
				return name
			}, []string{"name"})
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, r)
			if recorder.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("parsed-media response = %d %q, want 413", recorder.Code, recorder.Body.String())
			}
			if called {
				t.Fatal("handler ran with an oversized parsed-media body")
			}
		})
	}
}

func TestMultipartFailureRestoresBoundedBody(t *testing.T) {
	testWithLimits(t, 8, 8, 128)
	r, _ := testNewMultipart(t, "/upload", nil,
		testUpload{field: "upload", filename: "a.txt", body: []byte("123456789")})
	r.ContentLength = -1
	_, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, newRequestKeySet([]string{"upload"}))
	if !errors.Is(err, requestBodyTooLargeError) {
		t.Fatalf("multipart parse error = %v, want body limit", err)
	}
	prepared, ok := r.Body.(*preparedRequestBody)
	if !ok {
		t.Fatalf("restored Body = %T, want bounded prepared body", r.Body)
	}
	_, readErr := io.ReadAll(prepared)
	var maxBytesErr *http.MaxBytesError
	if !errors.As(readErr, &maxBytesErr) {
		t.Fatalf("restored Body read error = %v, want sticky MaxBytesError", readErr)
	}
}

func TestRecordedRequestBodyReplay(t *testing.T) {
	t.Run("unread body keeps streaming", func(t *testing.T) {
		body := &requestStreamingChunkBody{chunks: []string{"data"}}
		recorded := &recordedRequestBody{ReadCloser: body}
		replay := recorded.replay()
		if replay != body {
			t.Fatal("unread body was replaced before replay")
		}
		data, err := io.ReadAll(replay)
		if err != nil || string(data) != "data" {
			t.Fatalf("streamed data = (%q, %v), want (data, nil)", data, err)
		}
	})

	t.Run("partial read replays prefix then remainder", func(t *testing.T) {
		body := &requestStreamingChunkBody{chunks: []string{"abc", "def"}}
		recorded := &recordedRequestBody{ReadCloser: body}
		prefix := make([]byte, 3)
		n, err := recorded.Read(prefix)
		if err != nil || n != 3 || string(prefix) != "abc" {
			t.Fatalf("prefix read = (%d, %v, %q), want (3, nil, abc)", n, err, prefix)
		}
		replay := recorded.replay()
		data, err := io.ReadAll(replay)
		if err != nil || string(data) != "abcdef" {
			t.Fatalf("replayed data = (%q, %v), want (abcdef, nil)", data, err)
		}
		if err := replay.Close(); err != nil || body.closeCalls != 1 {
			t.Fatalf("replay Close = %v, calls=%d, want nil and one call", err, body.closeCalls)
		}
	})

	t.Run("full read replays only cached bytes", func(t *testing.T) {
		body := &requestStreamingChunkBody{chunks: []string{"abc", "def"}}
		recorded := &recordedRequestBody{ReadCloser: body}
		data, err := io.ReadAll(recorded)
		if err != nil || string(data) != "abcdef" {
			t.Fatalf("recorded data = (%q, %v), want (abcdef, nil)", data, err)
		}
		replay := recorded.replay()
		data, err = io.ReadAll(replay)
		if err != nil || string(data) != "abcdef" {
			t.Fatalf("cached replay = (%q, %v), want (abcdef, nil)", data, err)
		}
	})

	t.Run("nil closer is safe", func(t *testing.T) {
		if err := (&recordedBodyReplay{}).Close(); err != nil {
			t.Fatalf("nil replay Close = %v, want nil", err)
		}
	})

	t.Run("limit error survives replay", func(t *testing.T) {
		testWithLimits(t, 3, 8, 128)
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("abcdef"))
		r.ContentLength = -1
		if err := prepareRequestBody(httptest.NewRecorder(), r); err != nil {
			t.Fatalf("prepareRequestBody: %v", err)
		}
		prepared := r.Body.(*preparedRequestBody)
		recorded := &recordedRequestBody{ReadCloser: prepared.ReadCloser}
		prepared.ReadCloser = recorded
		prepared.recorded = recorded
		n, err := recorded.Read(make([]byte, 6))
		var maxBytesErr *http.MaxBytesError
		if n != 3 || !errors.As(err, &maxBytesErr) {
			t.Fatalf("recorded read = (%d, %v), want 3 bytes and MaxBytesError", n, err)
		}
		data, err := io.ReadAll(recorded.replay())
		if string(data) != "abc" || !errors.As(err, &maxBytesErr) {
			t.Fatalf("replayed limited body = (%q, %v), want abc and MaxBytesError", data, err)
		}
		if n, err := recorded.Read(make([]byte, 1)); n != 0 || !errors.As(err, &maxBytesErr) {
			t.Fatalf("read after limit = (%d, %v), want sticky MaxBytesError", n, err)
		}
	})

	t.Run("non sticky read error survives replay", func(t *testing.T) {
		readErr := io.ErrUnexpectedEOF
		body := &rrEdgeReadCloser{steps: []rrEdgeReadStep{{data: []byte("abc"), err: readErr}}}
		recorded := &recordedRequestBody{ReadCloser: body}
		data, err := io.ReadAll(recorded)
		if string(data) != "abc" || !errors.Is(err, readErr) {
			t.Fatalf("recorded body = (%q, %v), want abc and ErrUnexpectedEOF", data, err)
		}
		data, err = io.ReadAll(recorded.replay())
		if string(data) != "abc" || !errors.Is(err, readErr) {
			t.Fatalf("replayed body = (%q, %v), want abc and ErrUnexpectedEOF", data, err)
		}
	})
}

func TestContextBodyInstallsReplayLazily(t *testing.T) {
	newContext := func(t *testing.T, needsParse bool) *Context {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("data"))
		if err := prepareRequestBody(httptest.NewRecorder(), r); err != nil {
			t.Fatalf("prepareRequestBody: %v", err)
		}
		return &Context{request: r, rh: &routeHandler{plan: bindPlan{needsParse: needsParse}}}
	}

	t.Run("binding route records once before parsing", func(t *testing.T) {
		c := newContext(t, true)
		first := c.Body()
		prepared := c.request.Body.(*preparedRequestBody)
		if prepared.recorded == nil || c.Body() != first || c.bodyRecorder != prepared.recorded {
			t.Fatal("Context.Body did not retain one lazy recorder")
		}
		c.bodyParsed = true
		if c.Body() != first {
			t.Fatal("Context.Body replaced the parsed body stream")
		}
	})

	t.Run("raw route keeps prepared stream", func(t *testing.T) {
		c := newContext(t, false)
		body := c.Body()
		prepared := c.request.Body.(*preparedRequestBody)
		if body != prepared || prepared.recorded != nil {
			t.Fatal("raw route installed a replay recorder")
		}
	})

	t.Run("nil body stays nil", func(t *testing.T) {
		c := newContext(t, true)
		c.request.Body = nil
		if c.Body() != nil {
			t.Fatal("nil body was replaced")
		}
	})
}

func TestBindingRoutesReplayBodyReadByMiddleware(t *testing.T) {
	testWithLimits(t, 4096, 8, 128)
	modes := []struct {
		name string
		read func(io.ReadCloser) error
	}{
		{name: "full", read: func(body io.ReadCloser) error {
			_, err := io.ReadAll(body)
			return err
		}},
		{name: "partial", read: func(body io.ReadCloser) error {
			_, err := io.ReadFull(body, make([]byte, 5))
			return err
		}},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			middleware := func(c *Context) {
				if err := mode.read(c.Body()); err != nil {
					t.Errorf("middleware body read: %v", err)
				}
				c.Next()
			}

			t.Run("urlencoded", func(t *testing.T) {
				e := requestTestEngine(t, http.MethodPost, "/form", func(name string) string { return name },
					[]string{"name"}, middleware)
				r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("name=alice&tag=kept"))
				r.Header.Set(contentType, xWwwFormUrlencoded)
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusOK || recorder.Body.String() != "alice" {
					t.Fatalf("form response = %d %q, want 200 alice", recorder.Code, recorder.Body.String())
				}
			})

			t.Run("json", func(t *testing.T) {
				e := requestTestEngine(t, http.MethodPost, "/json",
					func(payload requestTestValidated) string { return payload.Name }, nil, middleware)
				r := httptest.NewRequest(http.MethodPost, "/json", strings.NewReader(`{"name":"alice"}`))
				r.Header.Set(contentType, applicationJson)
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusOK || recorder.Body.String() != "alice" {
					t.Fatalf("JSON response = %d %q, want 200 alice", recorder.Code, recorder.Body.String())
				}
			})

			t.Run("multipart", func(t *testing.T) {
				e := requestTestEngine(t, http.MethodPost, "/upload",
					func(upload multipart.FileHeader, note string) string {
						return upload.Filename + ":" + note
					}, []string{"upload", "note"}, middleware)
				r, _ := testNewMultipart(t, "/upload", url.Values{"note": {"memo"}},
					testUpload{field: "upload", filename: "a.txt", body: []byte("content")})
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusOK || recorder.Body.String() != "a.txt:memo" {
					t.Fatalf("multipart response = %d %q, want 200 a.txt:memo", recorder.Code, recorder.Body.String())
				}
			})

			t.Run("unsupported media remains readable", func(t *testing.T) {
				e := requestTestEngine(t, http.MethodPost, "/raw",
					func(name string, c *Context) string {
						data, err := io.ReadAll(c.Body())
						if err != nil {
							return "error:" + err.Error()
						}
						return name + ":" + string(data)
					}, []string{"name"}, middleware)
				r := httptest.NewRequest(http.MethodPost, "/raw?name=query", strings.NewReader("raw-body"))
				r.Header.Set(contentType, "text/plain")
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusOK || recorder.Body.String() != "query:raw-body" {
					t.Fatalf("raw response = %d %q, want 200 query:raw-body", recorder.Code, recorder.Body.String())
				}
			})
		})
	}
}

func TestRecordedRequestBodyPool(t *testing.T) {
	t.Run("release resets request state", func(t *testing.T) {
		firstBody := &requestStreamingChunkBody{chunks: []string{"first"}}
		recorded := acquireRecordedRequestBody(firstBody)
		_, _ = recorded.prefix.WriteString("prefix")
		recorded.err = io.ErrUnexpectedEOF
		releaseRecordedRequestBody(recorded)
		if recorded.ReadCloser != nil || recorded.err != nil || recorded.prefix.Len() != 0 {
			t.Fatalf("released recorder retained request state: body=%v err=%v prefix=%q",
				recorded.ReadCloser, recorded.err, recorded.prefix.Bytes())
		}
		secondBody := &requestStreamingChunkBody{chunks: []string{"second"}}
		recorded = acquireRecordedRequestBody(secondBody)
		if recorded.ReadCloser != secondBody || recorded.err != nil || recorded.prefix.Len() != 0 {
			t.Fatal("acquired recorder was not reset for a new request")
		}
		releaseRecordedRequestBody(recorded)
	})

	t.Run("oversized prefix is dropped", func(t *testing.T) {
		recorded := acquireRecordedRequestBody(http.NoBody)
		recorded.prefix.Grow(maxPooledBodyCapacity + 1)
		releaseRecordedRequestBody(recorded)
		if recorded.prefix.Cap() != 0 {
			t.Fatalf("oversized prefix capacity = %d, want dropped buffer", recorded.prefix.Cap())
		}
	})

	t.Run("nil release is safe", func(t *testing.T) {
		releaseRecordedRequestBody(nil)
	})
}

func TestContextRecycleDetachesRecordedBody(t *testing.T) {
	for _, parsed := range []bool{false, true} {
		name := "abort before parse"
		if parsed {
			name = "replay after parse"
		}
		t.Run(name, func(t *testing.T) {
			body := &requestStreamingChunkBody{chunks: []string{"abcdef"}}
			r := httptest.NewRequest(http.MethodPost, "/", body)
			if err := prepareRequestBody(httptest.NewRecorder(), r); err != nil {
				t.Fatalf("prepareRequestBody: %v", err)
			}
			c := &Context{request: r, rh: &routeHandler{plan: bindPlan{needsParse: true}}}
			_ = c.Body()
			prepared := r.Body.(*preparedRequestBody)
			recorder := c.bodyRecorder
			underlying := recorder.ReadCloser
			if parsed {
				_, _ = recorder.Read(make([]byte, 3))
				replayRecordedRequestBody(r)
			}

			c.recycle()

			if recorder.ReadCloser != nil || recorder.err != nil || recorder.prefix.Len() != 0 {
				t.Fatal("recycled recorder retained request state")
			}
			if !parsed {
				if prepared.recorded != nil || prepared.ReadCloser != underlying {
					t.Fatal("recycle did not detach the recorder before the server Close")
				}
				if err := prepared.Close(); err != nil {
					t.Fatalf("prepared body Close after recycle: %v", err)
				}
			} else if err := r.Body.Close(); err != nil {
				t.Fatalf("replay body Close after recycle: %v", err)
			}
			if body.closeCalls != 1 {
				t.Fatalf("original body close calls = %d, want 1", body.closeCalls)
			}
		})
	}
}

func TestBodyReplayLimitsAbortAndLazyAccess(t *testing.T) {
	t.Run("middleware overlimit still returns 413", func(t *testing.T) {
		testWithLimits(t, 8, 8, 128)
		called := false
		var readErr error
		e := requestTestEngine(t, http.MethodPost, "/form", func(name string) string {
			called = true
			return name
		}, []string{"name"}, func(c *Context) {
			_, readErr = io.ReadAll(c.Body())
			c.Next()
		})
		r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("name=alice"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		r.ContentLength = -1
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		var maxBytesErr *http.MaxBytesError
		if !errors.As(readErr, &maxBytesErr) || recorder.Code != http.StatusRequestEntityTooLarge || called {
			t.Fatalf("read error=%v response=%d called=%t, want MaxBytesError, 413, false",
				readErr, recorder.Code, called)
		}
	})

	t.Run("abort after read skips parsing", func(t *testing.T) {
		called := false
		e := requestTestEngine(t, http.MethodPost, "/form", func(name string) string {
			called = true
			return name
		}, []string{"name"}, func(c *Context) {
			_, _ = io.ReadAll(c.Body())
			c.AbortWithStatusString(http.StatusTeapot, "stopped")
		})
		r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("name=alice"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusTeapot || recorder.Body.String() != "stopped" || called {
			t.Fatalf("abort response = %d %q called=%t, want 418 stopped false",
				recorder.Code, recorder.Body.String(), called)
		}
	})

	t.Run("full multipart replay still rejects oversized file", func(t *testing.T) {
		testWithLimits(t, 4096, 8, 8)
		called := false
		e := requestTestEngine(t, http.MethodPost, "/upload", func(upload multipart.FileHeader) string {
			called = true
			return upload.Filename
		}, []string{"upload"}, func(c *Context) {
			_, _ = io.Copy(io.Discard, c.Body())
			c.Next()
		})
		r, _ := testNewMultipart(t, "/upload", nil,
			testUpload{field: "upload", filename: "large.txt", body: []byte("123456789")})
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusRequestEntityTooLarge || called {
			t.Fatalf("multipart response = %d called=%t, want 413 and false",
				recorder.Code, called)
		}
	})

	t.Run("no Body access installs no recorder", func(t *testing.T) {
		recorded := true
		e := requestTestEngine(t, http.MethodPost, "/form", func(name string, c *Context) string {
			prepared, ok := c.request.Body.(*preparedRequestBody)
			recorded = ok && (prepared.recorded != nil || c.bodyRecorder != nil)
			return name
		}, []string{"name"})
		r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("name=alice"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusOK || recorder.Body.String() != "alice" || recorded {
			t.Fatalf("response = %d %q recorder=%t, want 200 alice and no recorder",
				recorder.Code, recorder.Body.String(), recorded)
		}
	})
}
