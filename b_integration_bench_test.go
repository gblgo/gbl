package gbl

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func integrationBenchEngine(b *testing.B) *engine {
	b.Helper()
	e := testNewEngine(b)
	e.use(func(c *Context) {
		c.Set("request-id", "benchmark")
		c.Next()
	})
	e.use(Compress(DefaultCompression))
	e.register(methodGet, "/static", func() string { return "static-response" })
	e.register(methodPost, "/json", func(user integrationTestUser) integrationTestResponse {
		return integrationTestResponse{ID: 1, Name: user.Name, RequestID: "benchmark"}
	})
	e.generateRoute()
	return e
}

// frameworkBenchBody resets benchmark input without allocating a reader per request.
type frameworkBenchBody struct {
	reader *strings.Reader
}

// Read implements io.Reader for the reusable request body.
func (b *frameworkBenchBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

// Close implements io.Closer without releasing the reusable reader.
func (b *frameworkBenchBody) Close() error { return nil }

// frameworkBenchWriter excludes net/http transport and response parsing from measurements.
type frameworkBenchWriter struct {
	header http.Header
	status int
	size   int
}

// Header returns the reusable response header map.
func (w *frameworkBenchWriter) Header() http.Header { return w.header }

// WriteHeader records the first final status.
func (w *frameworkBenchWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
}

// Write counts response bytes without allocating a transport buffer.
func (w *frameworkBenchWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.size += len(p)
	return len(p), nil
}

// benchmarkFrameworkJSONPipeline measures gbl handling with reusable input and output.
func benchmarkFrameworkJSONPipeline(b *testing.B, e *engine, compressible bool) {
	payload := `{"name":"alice"}`
	if compressible {
		payload = `{"name":"` + strings.Repeat("compressible-", 128) + `"}`
	}
	body := &frameworkBenchBody{reader: strings.NewReader(payload)}
	request := httptest.NewRequest(http.MethodPost, "/json", body)
	request.ContentLength = int64(len(payload))
	request.Header.Set(contentType, applicationJson)
	writer := &frameworkBenchWriter{header: make(http.Header, 8)}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		body.reader.Reset(payload)
		request.Body = body
		clear(writer.header)
		writer.status = 0
		writer.size = 0
		e.ServeHTTP(writer, request)
		if writer.status != http.StatusOK || writer.size == 0 {
			b.Fatalf("framework response = %d, %d bytes", writer.status, writer.size)
		}
	}
}

// BenchmarkFrameworkJSONPipeline separates core dispatch from optional middleware costs.
func BenchmarkFrameworkJSONPipeline(b *testing.B) {
	b.Run("core", func(b *testing.B) {
		e := newEngine()
		b.Cleanup(e.cancelStreams)
		e.register(methodPost, "/json", func(user integrationTestUser) integrationTestResponse {
			return integrationTestResponse{ID: 1, Name: user.Name, RequestID: "benchmark"}
		})
		e.generateRoute()
		benchmarkFrameworkJSONPipeline(b, e, false)
	})
	b.Run("with-compress", func(b *testing.B) {
		benchmarkFrameworkJSONPipeline(b, integrationBenchEngine(b), true)
	})
}

// BenchmarkFrameworkBodyReplay isolates the cost of middleware body access
// before terminal parsing. All modes consume the same bytes in the handler;
// PartialRead and FullRead additionally exercise lazy prefix recording/replay.
func BenchmarkFrameworkBodyReplay(b *testing.B) {
	payload := strings.Repeat("body-data-", 256)
	for _, mode := range []string{"NoAccess", "PartialRead", "FullRead"} {
		b.Run(mode, func(b *testing.B) {
			e := testNewEngine(b)
			prefix := make([]byte, 5)
			switch mode {
			case "NoAccess":
				e.use(func(c *Context) { c.Next() })
			case "PartialRead":
				e.use(func(c *Context) {
					_, _ = io.ReadFull(c.Body(), prefix)
					c.Next()
				})
			case "FullRead":
				e.use(func(c *Context) {
					_, _ = io.Copy(io.Discard, c.Body())
					c.Next()
				})
			}
			e.register(methodPost, "/body", func(name string, c *Context) string {
				_, _ = io.Copy(io.Discard, c.Body())
				return name
			})
			e.generateRoute()

			body := &frameworkBenchBody{reader: strings.NewReader(payload)}
			request := httptest.NewRequest(http.MethodPost, "/body?name=query", body)
			request.ContentLength = int64(len(payload))
			request.Header.Set(contentType, "text/plain")
			writer := &frameworkBenchWriter{header: make(http.Header, 8)}

			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				body.reader.Reset(payload)
				request.Body = body
				request.Form = nil
				request.PostForm = nil
				request.MultipartForm = nil
				clear(writer.header)
				writer.status = 0
				writer.size = 0
				e.ServeHTTP(writer, request)
				if writer.status != http.StatusOK || writer.size != len("query") {
					b.Fatalf("framework response = %d, %d bytes", writer.status, writer.size)
				}
			}
		})
	}
}

type bodyReplayBenchJSON struct {
	Name    string `json:"name"`
	Padding string `json:"padding"`
}

// BenchmarkFrameworkBodyReplayParsedMedia measures complete cached-body ownership
// transfer for JSON and multipart against their ordinary streaming parse path.
func BenchmarkFrameworkBodyReplayParsedMedia(b *testing.B) {
	const paddingSize = 64 << 10
	for _, media := range []string{"JSON", "Multipart"} {
		for _, mode := range []string{"NoAccess", "FullRead"} {
			b.Run(media+"/"+mode, func(b *testing.B) {
				e := testNewEngine(b)
				if mode == "FullRead" {
					e.use(func(c *Context) {
						_, _ = io.Copy(io.Discard, c.Body())
						c.Next()
					})
				}

				var (
					payload   []byte
					mediaType string
					want      string
				)
				if media == "JSON" {
					payload = []byte(`{"name":"alice","padding":"` + strings.Repeat("x", paddingSize) + `"}`)
					mediaType = applicationJson
					want = "alice"
					e.register(methodPost, "/body", func(value bodyReplayBenchJSON) string { return value.Name })
				} else {
					payload = testMultipartBody(b, nil, testUpload{
						field: "upload", filename: "a.txt", body: bytes.Repeat([]byte("x"), paddingSize),
					})
					mediaType = multipartFormData + "; boundary=" + testMultipartBoundary
					want = "a.txt"
					e.register(methodPost, "/body", func(upload multipart.FileHeader) string { return upload.Filename })
				}
				e.generateRoute()

				body := &requestTestBenchBody{Reader: bytes.NewReader(payload)}
				request := httptest.NewRequest(http.MethodPost, "/body", body)
				request.ContentLength = int64(len(payload))
				request.Header.Set(contentType, mediaType)
				writer := &frameworkBenchWriter{header: make(http.Header, 8)}

				b.ReportAllocs()
				b.SetBytes(int64(len(payload)))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					body.Reset(payload)
					request.Body = body
					request.Form = nil
					request.PostForm = nil
					request.MultipartForm = nil
					clear(writer.header)
					writer.status = 0
					writer.size = 0
					e.ServeHTTP(writer, request)
					if writer.status != http.StatusOK || writer.size != len(want) {
						b.Fatalf("framework response = %d, %d bytes", writer.status, writer.size)
					}
				}
			})
		}
	}
}
