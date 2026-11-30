// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

type requestTestValidated struct {
	Name string
}

var requestTestValidationError = errors.New("requestTest name is required")

func (v *requestTestValidated) Validate() error {
	if v.Name == "" {
		return requestTestValidationError
	}
	return nil
}

type requestTestReadCounter struct {
	reader io.Reader
	reads  int
}

func (r *requestTestReadCounter) Read(p []byte) (int, error) {
	r.reads++
	return r.reader.Read(p)
}

func (*requestTestReadCounter) Close() error { return nil }

type requestTestCapacityReader struct {
	reader   io.Reader
	firstCap int
}

func (r *requestTestCapacityReader) Read(p []byte) (int, error) {
	if r.firstCap == 0 {
		r.firstCap = cap(p)
	}
	return r.reader.Read(p)
}

func (*requestTestCapacityReader) Close() error { return nil }

func requestTestEngine(t *testing.T, method, path string, fn any, names []string, middleware ...HandlerFunc) *engine {
	t.Helper()
	e := testNewEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})

	m, ok := methodOf(method)
	if !ok {
		t.Fatalf("unsupported test method %q", method)
	}
	v := reflect.ValueOf(fn)
	if !v.IsValid() || v.Kind() != reflect.Func {
		t.Fatal("test route handler must be a function")
	}
	typ := v.Type()
	plan, err := buildBindPlan(typ)
	if err != nil {
		t.Fatalf("build bind plan: %v", err)
	}
	paramNames := normalizeParamNames(names, typ.NumIn())
	plan.prepareKeys(paramNames)
	chain := make([]HandlerFunc, 0, len(middleware)+1)
	chain = append(chain, middleware...)
	chain = append(chain, routeEndpoint)
	rh := &routeHandler{
		v:            v,
		t:            typ,
		paramNames:   paramNames,
		plan:         plan,
		handlers:     chain,
		contentType:  textPlainCharset,
		streamCtx:    e.streamCtx,
		writeTimeout: e.cfg.WriteTimeout,
	}
	segments, normalized := e.dealPath(path)
	isStatic := true
	for _, segment := range segments {
		if segment.isVar {
			isStatic = false
			break
		}
	}
	if isStatic {
		e.staticRoutes[m] = map[string]*routeHandler{normalized: rh}
	} else {
		e.insertNode(segments, normalized, m, rh)
	}
	return e
}

func requestTestParse(t *testing.T, r *http.Request, keys []string) (url.Values, filesMap, *bytes.Buffer, bool, error) {
	t.Helper()
	form, files, body, jsonMedia, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, newRequestKeySet(keys))
	t.Cleanup(func() {
		releasePooledForm(form)
		if body != nil {
			releaseBodyBuffer(body)
		}
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	})
	return form.urlValues(), files, body, jsonMedia, err
}

func requestTestReadHeader(tb testing.TB, header *multipart.FileHeader) ([]byte, string, error) {
	tb.Helper()
	file, err := header.Open()
	if err != nil {
		return nil, "", err
	}
	content, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil {
		return nil, "", readErr
	}
	if closeErr != nil {
		return nil, "", closeErr
	}
	var name string
	if named, ok := file.(interface{ Name() string }); ok {
		name = named.Name()
	}
	return content, name, nil
}

func requestTestIsolateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// os.TempDir consults TMPDIR on Unix and TMP/TEMP on Windows. Point all
	// three at an isolated directory so leaked multipart files are observable.
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	return dir
}

func requestTestAssertTempDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read isolated temp directory: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("temporary multipart files still exist after cleanup: %v", names)
	}
}

func TestRequestURLEncodedFormAndPostForm(t *testing.T) {
	for _, mediaType := range []string{"", xWwwFormUrlencoded, xWwwFormUrlencoded + "; charset=utf-8"} {
		t.Run(mediaType, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/form?name=query&queryOnly=yes", strings.NewReader("name=body&bodyOnly=yes&tag=a&tag=b"))
			if mediaType != "" {
				r.Header.Set(contentType, mediaType)
			}
			form, files, body, jsonMedia, err := requestTestParse(t, r, []string{"name", "queryOnly", "bodyOnly", "tag"})
			if err != nil {
				t.Fatalf("parse urlencoded body: %v", err)
			}
			if files != nil || body != nil || jsonMedia {
				t.Fatalf("urlencoded parse returned files=%v body=%v json=%v", files, body, jsonMedia)
			}
			wantForm := url.Values{
				"name":      {"body"},
				"queryOnly": {"yes"},
				"bodyOnly":  {"yes"},
				"tag":       {"a", "b"},
			}
			wantPost := url.Values{
				"name":     {"body"},
				"bodyOnly": {"yes"},
				"tag":      {"a", "b"},
			}
			if !reflect.DeepEqual(form, wantForm) {
				t.Fatalf("merged form = %#v, want %#v", form, wantForm)
			}
			if !reflect.DeepEqual(r.PostForm, wantPost) {
				t.Fatalf("Request.PostForm = %#v, want %#v", r.PostForm, wantPost)
			}
			wantNativeForm := url.Values{
				"name":      {"body", "query"},
				"queryOnly": {"yes"},
				"bodyOnly":  {"yes"},
				"tag":       {"a", "b"},
			}
			if !reflect.DeepEqual(r.Form, wantNativeForm) {
				t.Fatalf("Request.Form = %#v, want native body-then-query view %#v", r.Form, wantNativeForm)
			}
		})
	}
}

func TestRequestURLEncodedNativeSelectionBranches(t *testing.T) {
	t.Run("empty pairs are ignored", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("&name=ok&&tag=a&"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		form, _, _, _, err := requestTestParse(t, r, []string{"name", "tag"})
		if err != nil {
			t.Fatalf("parse empty query pairs: %v", err)
		}
		want := url.Values{"name": {"ok"}, "tag": {"a"}}
		if !reflect.DeepEqual(form, want) {
			t.Fatalf("selected form = %#v, want %#v", form, want)
		}
	})

	for _, body := range []string{"name=ok;tag=a", "%zz=value", "name=%zz"} {
		t.Run(body, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader(body))
			r.Header.Set(contentType, xWwwFormUrlencoded)
			_, _, _, _, err := requestTestParse(t, r, []string{"name"})
			var clientError *requestClientError
			if !errors.As(err, &clientError) {
				t.Fatalf("parse error = %v, want requestClientError", err)
			}
		})
	}
}

func TestRequestMultipartFormAndPostForm(t *testing.T) {
	r, _ := testNewMultipart(t, "/form?name=query&queryOnly=yes", url.Values{
		"name":     {"body"},
		"bodyOnly": {"yes"},
		"tag":      {"a", "b"},
		"noise":    {"ignored"},
	}, testUpload{field: "upload", filename: "a.txt", body: []byte("abc")})
	form, files, body, jsonMedia, err := requestTestParse(t, r, []string{"name", "queryOnly", "bodyOnly", "tag", "upload"})
	if err != nil {
		t.Fatalf("parse multipart body: %v", err)
	}
	if body != nil || jsonMedia {
		t.Fatalf("multipart parse returned body=%v json=%v", body, jsonMedia)
	}
	wantForm := url.Values{
		"name":      {"body"},
		"queryOnly": {"yes"},
		"bodyOnly":  {"yes"},
		"tag":       {"a", "b"},
	}
	wantPost := url.Values{
		"name":     {"body"},
		"bodyOnly": {"yes"},
		"tag":      {"a", "b"},
		"noise":    {"ignored"},
	}
	if !reflect.DeepEqual(form, wantForm) {
		t.Fatalf("selected binding form = %#v, want %#v", form, wantForm)
	}
	if !reflect.DeepEqual(r.PostForm, wantPost) {
		t.Fatalf("Request.PostForm = %#v, want %#v", r.PostForm, wantPost)
	}
	if !reflect.DeepEqual(url.Values(r.MultipartForm.Value), wantPost) {
		t.Fatalf("MultipartForm.Value = %#v, want complete body %#v", r.MultipartForm.Value, wantPost)
	}
	wantNativeForm := url.Values{
		"name":      {"query", "body"},
		"queryOnly": {"yes"},
		"bodyOnly":  {"yes"},
		"tag":       {"a", "b"},
		"noise":     {"ignored"},
	}
	if !reflect.DeepEqual(r.Form, wantNativeForm) {
		t.Fatalf("Request.Form = %#v, want the complete merged view %#v", r.Form, wantNativeForm)
	}
	r.PostForm.Set("post-only", "post")
	if got := url.Values(r.MultipartForm.Value).Get("post-only"); got != empty {
		t.Fatalf("PostForm mutation leaked into MultipartForm.Value: %q", got)
	}
	url.Values(r.MultipartForm.Value).Set("multipart-only", "multipart")
	if got := r.PostForm.Get("multipart-only"); got != empty {
		t.Fatalf("MultipartForm.Value mutation leaked into PostForm: %q", got)
	}
	headers := files["upload"]
	if len(headers) != 1 || headers[0].Filename != "a.txt" || headers[0].Size != 3 {
		t.Fatalf("multipart files = %#v, want one a.txt of size 3", headers)
	}
}

func TestRequestNativeFormRepeatedValueOrder(t *testing.T) {
	t.Run("urlencoded body then query", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/form?tag=q1&tag=q2",
			strings.NewReader("tag=b1&tag=b2"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		form, _, _, _, err := requestTestParse(t, r, []string{"tag"})
		if err != nil {
			t.Fatalf("parse urlencoded repeated values: %v", err)
		}
		wantBinding := url.Values{"tag": {"b1", "b2"}}
		if !reflect.DeepEqual(form, wantBinding) {
			t.Fatalf("binding form = %#v, want body-first %#v", form, wantBinding)
		}
		wantNative := url.Values{"tag": {"b1", "b2", "q1", "q2"}}
		if !reflect.DeepEqual(r.Form, wantNative) {
			t.Fatalf("Request.Form = %#v, want native body-then-query %#v", r.Form, wantNative)
		}
	})

	t.Run("multipart query then body", func(t *testing.T) {
		r, _ := testNewMultipart(t, "/form?tag=q1&tag=q2", url.Values{
			"tag": {"b1", "b2"},
		})
		form, _, _, _, err := requestTestParse(t, r, []string{"tag"})
		if err != nil {
			t.Fatalf("parse multipart repeated values: %v", err)
		}
		wantBinding := url.Values{"tag": {"b1", "b2"}}
		if !reflect.DeepEqual(form, wantBinding) {
			t.Fatalf("binding form = %#v, want body-first %#v", form, wantBinding)
		}
		wantNative := url.Values{"tag": {"q1", "q2", "b1", "b2"}}
		if !reflect.DeepEqual(r.Form, wantNative) {
			t.Fatalf("Request.Form = %#v, want native query-then-body %#v", r.Form, wantNative)
		}
	})
}

func TestRequestURLEncodedFormAndPostFormKeepIndependentNativeViews(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/form?name=query&queryOnly=yes",
		strings.NewReader("name=body&tag=a&tag=b&noise=ignored"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	form, _, _, _, err := requestTestParse(t, r, []string{"name", "tag", "queryOnly"})
	if err != nil {
		t.Fatalf("parse urlencoded body: %v", err)
	}
	if !reflect.DeepEqual(form, url.Values{
		"name": {"body"}, "tag": {"a", "b"}, "queryOnly": {"yes"},
	}) {
		t.Fatalf("binding selection = %#v, want planned fields only", form)
	}
	if !reflect.DeepEqual(r.PostForm, url.Values{
		"name": {"body"}, "tag": {"a", "b"}, "noise": {"ignored"},
	}) {
		t.Fatalf("Request.PostForm = %#v, want the complete body", r.PostForm)
	}
	if !reflect.DeepEqual(r.Form, url.Values{
		"name": {"body", "query"}, "tag": {"a", "b"}, "noise": {"ignored"}, "queryOnly": {"yes"},
	}) {
		t.Fatalf("Request.Form = %#v, want the complete merged view", r.Form)
	}

	r.Form.Set("formOnly", "value")
	if _, ok := r.PostForm["formOnly"]; ok {
		t.Fatal("Request.Form mutation leaked into Request.PostForm")
	}
	r.PostForm.Set("postOnly", "value")
	if _, ok := r.Form["postOnly"]; ok {
		t.Fatal("Request.PostForm mutation leaked into Request.Form")
	}
	r.Form["tag"][0] = "form"
	if got := r.PostForm["tag"][0]; got != "a" {
		t.Fatalf("Request.Form slice mutation changed PostForm: %q", got)
	}
	r.PostForm["tag"][1] = "post"
	if got := r.Form["tag"][1]; got != "b" {
		t.Fatalf("Request.PostForm slice mutation changed Form: %q", got)
	}
}

func TestRequestQuerySelectiveParsing(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/query", nil)
	r.URL.RawQuery = "id=1&id=2&name=a+b&na%6De=percent&empty=&flag&bad=%zz&semi=1;x=2&other=9&ID=wrong&=novalue&id=3"
	keys := []string{"id", "name", "empty", "flag", "bad", "semi"}
	got := queryValuesFor(r, keys)
	want := url.Values{
		"id":    {"1", "2", "3"},
		"name":  {"a b", "percent"},
		"empty": {""},
		"flag":  {""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selected query = %#v, want %#v", got, want)
	}
	if got := queryValuesFor(httptest.NewRequest(http.MethodGet, "/query", nil), keys); got != nil {
		t.Fatalf("query without RawQuery = %#v, want nil", got)
	}
	if got := queryValuesFor(r, nil); got != nil {
		t.Fatalf("query without selected keys = %#v, want nil", got)
	}
}

func TestRequestBodyMethodPolicy(t *testing.T) {
	testWithLimits(t, 16, 8, 128)
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodOptions} {
		t.Run(method+" ignores body", func(t *testing.T) {
			counter := &requestTestReadCounter{reader: strings.NewReader(strings.Repeat("x", 128))}
			r := httptest.NewRequest(method, "/body?id=7", counter)
			r.Header.Set(contentType, applicationJson)
			form, files, body, jsonMedia, err := parseRequestParameters(httptest.NewRecorder(), r, requestTestMethodOf(t, method), newRequestKeySet([]string{"id"}))
			if err != nil {
				t.Fatalf("parse non-body method: %v", err)
			}
			t.Cleanup(func() { releasePooledForm(form) })
			if counter.reads != 0 {
				t.Fatalf("body reads = %d, want 0 for %s", counter.reads, method)
			}
			if form.urlValues().Get("id") != "7" || files != nil || body != nil || jsonMedia {
				t.Fatalf("non-body parse = form %#v, files %#v, body %v, json %v", form, files, body, jsonMedia)
			}
		})
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		t.Run(method+" reads body", func(t *testing.T) {
			counter := &requestTestReadCounter{reader: strings.NewReader("id=7")}
			r := httptest.NewRequest(method, "/body", counter)
			r.Header.Set(contentType, xWwwFormUrlencoded)
			form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, requestTestMethodOf(t, method), newRequestKeySet([]string{"id"}))
			if err != nil {
				t.Fatalf("parse body method: %v", err)
			}
			t.Cleanup(func() { releasePooledForm(form) })
			if counter.reads == 0 || form.urlValues().Get("id") != "7" {
				t.Fatalf("body method parse reads=%d form=%#v", counter.reads, form)
			}
		})
	}
}

func requestTestMethodOf(t *testing.T, method string) httpMethod {
	t.Helper()
	m, ok := methodOf(method)
	if !ok {
		t.Fatalf("unsupported method %q", method)
	}
	return m
}

func TestRequestJSONMediaTypesAndEmptyBody(t *testing.T) {
	for _, mediaType := range []string{
		applicationJson,
		applicationJson + "; charset=utf-8",
		"application/vnd.api+json",
		"application/problem+json; charset=utf-8",
	} {
		t.Run(mediaType, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/json", strings.NewReader(`{"id":7}`))
			r.Header.Set(contentType, mediaType)
			form, files, body, jsonMedia, err := requestTestParse(t, r, []string{"id"})
			if err != nil {
				t.Fatalf("parse JSON media type: %v", err)
			}
			if !jsonMedia || body == nil || string(body.Bytes()) != `{"id":7}` || form != nil || files != nil {
				t.Fatalf("JSON parse = form %#v files %#v body %v json %v", form, files, body, jsonMedia)
			}
		})
	}
	for _, body := range []string{"", " \t\r\n"} {
		t.Run("empty "+body, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/json", strings.NewReader(body))
			r.Header.Set(contentType, applicationJson)
			_, _, _, _, err := requestTestParse(t, r, nil)
			if err == nil || !strings.Contains(err.Error(), "JSON body is empty") {
				t.Fatalf("empty JSON error = %v", err)
			}
			if errors.Is(err, requestBodyTooLargeError) {
				t.Fatalf("empty JSON misclassified as too large: %v", err)
			}
		})
	}
}

func TestClassifyBodyReadErrorPreservesSizeSentinel(t *testing.T) {
	if got := classifyBodyReadError(requestBodyTooLargeError); !errors.Is(got, requestBodyTooLargeError) {
		t.Fatalf("classifyBodyReadError(sentinel) = %v", got)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	const limit = 64
	testWithLimits(t, limit, 8, limit)

	jsonPrefix, jsonSuffix := `{"value":"`, `"}`
	for _, mediaType := range []string{applicationJson, xWwwFormUrlencoded} {
		t.Run(mediaType, func(t *testing.T) {
			for _, size := range []int{limit - 1, limit, limit + 1} {
				t.Run("size "+strconv.Itoa(size), func(t *testing.T) {
					payload := strings.Repeat("x", size)
					if mediaType == applicationJson {
						payload = jsonPrefix + strings.Repeat("x", size-len(jsonPrefix)-len(jsonSuffix)) + jsonSuffix
					}
					r := httptest.NewRequest(http.MethodPost, "/limit", strings.NewReader(payload))
					r.Header.Set(contentType, mediaType)
					_, _, _, _, err := requestTestParse(t, r, nil)
					if size <= limit && err != nil {
						t.Fatalf("body at or below limit rejected: %v", err)
					}
					if size > limit && !errors.Is(err, requestBodyTooLargeError) {
						t.Fatalf("oversize body error = %v, want requestBodyTooLargeError", err)
					}
				})
			}
		})
	}

	t.Run("unknown content length", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/limit", strings.NewReader(strings.Repeat("x", limit+1)))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		r.ContentLength = -1
		_, _, _, _, err := requestTestParse(t, r, nil)
		if !errors.Is(err, requestBodyTooLargeError) {
			t.Fatalf("unknown-length oversize body error = %v", err)
		}
	})

	t.Run("multipart total body", func(t *testing.T) {
		r, payload := testNewMultipart(t, "/limit", nil, testUpload{field: "upload", filename: "a.txt", body: []byte("abc")})
		maxBodySize.Store(int64(len(payload)))
		_, _, _, _, err := requestTestParse(t, r, nil)
		if err != nil {
			t.Fatalf("multipart body exactly at limit rejected: %v", err)
		}

		r, _ = testNewMultipart(t, "/limit", nil, testUpload{field: "upload", filename: "a.txt", body: []byte("abc")})
		maxBodySize.Store(int64(len(payload) - 1))
		_, _, _, _, err = requestTestParse(t, r, nil)
		if !errors.Is(err, requestBodyTooLargeError) {
			t.Fatalf("multipart body over limit error = %v", err)
		}
	})
}

func TestPooledFormValuesSurviveRelease(t *testing.T) {
	form, err := formValuesForSet(
		[]byte("name=alice&escaped=a%20b&plus=a+b"),
		newRequestKeySet([]string{"name", "escaped", "plus"}),
	)
	if err != nil {
		t.Fatalf("parse pooled form: %v", err)
	}
	name := form.values["name"][0]
	escaped := form.values["escaped"][0]
	plus := form.values["plus"][0]
	var retainedKey string
	for key := range form.values {
		retainedKey = key
	}
	releasePooledForm(form)

	if retainedKey == "" || name != "alice" || escaped != "a b" || plus != "a b" {
		t.Fatalf("retained form values changed after release: key=%q name=%q escaped=%q plus=%q", retainedKey, name, escaped, plus)
	}
}

func TestRequestBodyLimitAppliedBeforeMiddleware(t *testing.T) {
	const limit = 32
	testWithLimits(t, limit, 8, 128)

	t.Run("known oversize skips middleware", func(t *testing.T) {
		middlewareCalled := false
		e := requestTestEngine(t, http.MethodPost, "/limited", func(name string) string { return name }, []string{"name"},
			func(c *Context) {
				middlewareCalled = true
				c.Next()
			})
		payload := "name=" + strings.Repeat("x", limit)
		r := httptest.NewRequest(http.MethodPost, "/limited", strings.NewReader(payload))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		recorder := httptest.NewRecorder()

		e.ServeHTTP(recorder, r)

		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", recorder.Code)
		}
		if middlewareCalled {
			t.Fatal("middleware ran before the known body limit was enforced")
		}
	})

	t.Run("unknown length is bounded in middleware", func(t *testing.T) {
		var readErr error
		e := requestTestEngine(t, http.MethodPost, "/limited", func(name string) string { return name }, []string{"name"},
			func(c *Context) {
				_, readErr = io.ReadAll(c.Body())
				c.AbortWithStatusString(http.StatusRequestEntityTooLarge, "limited")
			})
		payload := "name=" + strings.Repeat("x", limit)
		r := httptest.NewRequest(http.MethodPost, "/limited", strings.NewReader(payload))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		r.ContentLength = -1
		recorder := httptest.NewRecorder()

		e.ServeHTTP(recorder, r)

		var maxBytesErr *http.MaxBytesError
		if !errors.As(readErr, &maxBytesErr) {
			t.Fatalf("middleware body read error = %v, want MaxBytesError", readErr)
		}
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", recorder.Code)
		}
	})

}

func TestPooledFormParseReusesBodyBuffer(t *testing.T) {
	form := acquirePooledForm(1)
	defer releasePooledForm(form)
	keys := newRequestKeySet([]string{"name"})
	if err := form.parse([]byte("name=alice"), keys); err != nil {
		t.Fatalf("first pooled form parse: %v", err)
	}
	capacity := cap(form.body)
	if err := form.parse([]byte("name=bob"), keys); err != nil {
		t.Fatalf("second pooled form parse: %v", err)
	}
	if cap(form.body) != capacity {
		t.Fatalf("pooled form body capacity changed from %d to %d", capacity, cap(form.body))
	}
}

func TestRequestURLEncodedBodyPreallocation(t *testing.T) {
	testWithLimits(t, 2*maxPooledFormBytes, 8, 128)
	for _, tc := range []struct {
		name          string
		contentLength int64
		bodySize      int
		wantPrealloc  bool
	}{
		{name: "small known", contentLength: 1024, bodySize: 1024, wantPrealloc: true},
		{name: "large known", contentLength: maxPooledFormBytes + 1, bodySize: maxPooledFormBytes + 1},
		{name: "unknown", contentLength: -1, bodySize: 1024},
		{name: "stale zero", contentLength: 0, bodySize: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := "name=" + strings.Repeat("x", tc.bodySize-len("name="))
			reader := &requestTestCapacityReader{reader: strings.NewReader(payload)}
			r := httptest.NewRequest(http.MethodPost, "/form", reader)
			r.ContentLength = tc.contentLength
			r.Header.Set(contentType, xWwwFormUrlencoded)
			form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, newRequestKeySet([]string{"name"}))
			if err != nil {
				t.Fatalf("parse urlencoded body: %v", err)
			}
			defer releasePooledForm(form)
			if tc.wantPrealloc {
				if reader.firstCap < len(payload) {
					t.Fatalf("first read capacity = %d, want at least ContentLength %d", reader.firstCap, len(payload))
				}
			} else if reader.firstCap >= len(payload) || reader.firstCap > maxPooledFormBytes {
				t.Fatalf("first read capacity = %d for body %d, want actual growth without a large preallocation", reader.firstCap, len(payload))
			}
		})
	}
}

func TestRequestURLEncodedBodyBufferOwnership(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("name=alice&noise=ignored"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, newRequestKeySet([]string{"name"}))
	if err != nil {
		t.Fatalf("parse urlencoded body: %v", err)
	}
	if !form.bodyRetained {
		t.Fatal("plain selected value did not retain the form-owned body buffer")
	}
	value := form.values["name"][0]
	if got, want := unsafe.StringData(value), (*byte)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(form.body)), len("name="))); got != want {
		t.Fatalf("selected value does not alias the read buffer: got %p, want %p", got, want)
	}
	nativeValue := r.PostForm["name"][0]
	releasePooledForm(form)
	if value != "alice" || nativeValue != "alice" {
		t.Fatalf("retained values changed after release: selected=%q native=%q", value, nativeValue)
	}

	next := acquirePooledForm(1)
	defer releasePooledForm(next)
	if err := next.parse([]byte("name=bob"), newRequestKeySet([]string{"name"})); err != nil {
		t.Fatalf("reuse pooled form: %v", err)
	}
	if value != "alice" || nativeValue != "alice" {
		t.Fatalf("pool reuse corrupted retained values: selected=%q native=%q", value, nativeValue)
	}
}

func TestRequestUnsupportedMediaHonorsBodyLimit(t *testing.T) {
	testWithLimits(t, 32, 8, 128)
	r := httptest.NewRequest(http.MethodPost, "/raw?name=query", strings.NewReader(strings.Repeat("x", 33)))
	r.Header.Set(contentType, "text/plain")
	r.ContentLength = -1
	form, files, body, jsonMedia, err := requestTestParse(t, r, []string{"name"})
	if !errors.Is(err, requestBodyTooLargeError) {
		t.Fatalf("unsupported-media oversize error = %v, want requestBodyTooLargeError (form=%#v files=%#v body=%v json=%v)", err, form, files, body, jsonMedia)
	}
}

func TestRequestRawUnknownBodyEnforcesLimitWhileStreaming(t *testing.T) {
	testWithLimits(t, 32, 8, 128)
	called := false
	var readErr error
	e := requestTestEngine(t, http.MethodPost, "/raw", func(c *Context) string {
		called = true
		_, readErr = io.ReadAll(c.Body())
		return "ok"
	}, nil)
	r := httptest.NewRequest(http.MethodPost, "/raw", strings.NewReader(strings.Repeat("x", 33)))
	r.Header.Set(contentType, applicationJson)
	r.ContentLength = -1
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusOK {
		t.Fatalf("raw request response = %d %q, want 200", recorder.Code, recorder.Body.String())
	}
	if !called {
		t.Fatal("handler did not run for an unknown-length raw request")
	}
	var maxBytesErr *http.MaxBytesError
	if !errors.As(readErr, &maxBytesErr) {
		t.Fatalf("raw body read error = %v, want MaxBytesError", readErr)
	}
}

func TestMultipartBoundaryFast(t *testing.T) {
	if boundary, ok := multipartBoundaryFast("multipart/form-data; boundary=abc-123"); !ok || boundary != "abc-123" {
		t.Fatalf("fast boundary = (%q, %t), want abc-123", boundary, ok)
	}
	for _, header := range []string{
		"Multipart/Form-Data; boundary=abc",
		`multipart/form-data; boundary="abc"`,
		"multipart/form-data; boundary=",
		"multipart/form-data; boundary=bad;boundary",
	} {
		if boundary, ok := multipartBoundaryFast(header); ok {
			t.Fatalf("multipartBoundaryFast(%q) = %q, want fallback", header, boundary)
		}
	}
}

func TestMultipartReplayBody(t *testing.T) {
	body := &multipartReplayBody{data: []byte("abc")}
	data, err := io.ReadAll(body)
	if err != nil || string(data) != "abc" {
		t.Fatalf("replay read = (%q, %v), want abc", data, err)
	}
	if err := body.Close(); err != nil {
		t.Fatalf("replay Close: %v", err)
	}
}

func TestRequestMultipartMemoryThresholdAndCleanup(t *testing.T) {
	testWithLimits(t, 4096, 1, 128)
	tempDir := requestTestIsolateTempDir(t)
	content := []byte("file content that must spill to disk")
	r, _ := testNewMultipart(t, "/upload", nil, testUpload{field: "upload", filename: "spill.txt", body: content})
	_, files, _, _, err := requestTestParse(t, r, nil)
	if err != nil {
		t.Fatalf("parse multipart below hard limits: %v", err)
	}
	headers := files["upload"]
	if len(headers) != 1 || headers[0].Size != int64(len(content)) {
		t.Fatalf("file headers = %#v, want one file of size %d", headers, len(content))
	}
	got, name, err := requestTestReadHeader(t, headers[0])
	if err != nil {
		t.Fatalf("read spilled file: %v", err)
	}
	if !bytes.Equal(got, content) || name == "" {
		t.Fatalf("spilled file content=%q temp path=%q", got, name)
	}
	if err := r.MultipartForm.RemoveAll(); err != nil {
		t.Fatalf("remove multipart temp files: %v", err)
	}
	requestTestAssertTempDirEmpty(t, tempDir)
}

func TestRequestMultipartFileLimitCleansSpilledFiles(t *testing.T) {
	t.Run("at limit", func(t *testing.T) {
		testWithLimits(t, 4096, 1, 8)
		tempDir := requestTestIsolateTempDir(t)
		r, _ := testNewMultipart(t, "/upload", nil, testUpload{field: "upload", filename: "exact.txt", body: []byte("12345678")})
		_, files, _, _, err := requestTestParse(t, r, nil)
		if err != nil {
			t.Fatalf("file exactly at limit rejected: %v", err)
		}
		if headers := files["upload"]; len(headers) != 1 || headers[0].Size != 8 {
			t.Fatalf("file headers = %#v, want one file of size 8", headers)
		}
		if err := r.MultipartForm.RemoveAll(); err != nil {
			t.Fatalf("remove multipart temp files: %v", err)
		}
		requestTestAssertTempDirEmpty(t, tempDir)
	})

	t.Run("pre-scan rejects before multipart parser", func(t *testing.T) {
		testWithLimits(t, 4096, 1, 8)
		tempDir := requestTestIsolateTempDir(t)
		r, _ := testNewMultipart(t, "/upload", nil, testUpload{
			field: "upload", filename: "large.txt", body: []byte("123456789"),
		})
		_, _, _, _, err := requestTestParse(t, r, nil)
		if !errors.Is(err, requestBodyTooLargeError) {
			t.Fatalf("per-file pre-scan error = %v, want requestBodyTooLargeError", err)
		}
		requestTestAssertTempDirEmpty(t, tempDir)
	})

	t.Run("over limit", func(t *testing.T) {
		testWithLimits(t, 4096, 1, 8)
		tempDir := requestTestIsolateTempDir(t)
		r, _ := testNewMultipart(t, "/upload", nil, testUpload{field: "upload", filename: "large.txt", body: []byte("123456789")})
		t.Cleanup(func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		})
		_, _, _, _, err := requestTestParse(t, r, nil)
		if !errors.Is(err, requestBodyTooLargeError) {
			t.Fatalf("per-file oversize error = %v, want requestBodyTooLargeError", err)
		}
		requestTestAssertTempDirEmpty(t, tempDir)
	})
}

func TestRequestMultipartPipelineCleansTempFilesOnAbnormalExit(t *testing.T) {
	testWithLimits(t, 4096, 1, 128)
	content := []byte("file content that must spill to disk")
	for _, scenario := range []string{"panic", "abort", "logger fatal hook"} {
		t.Run(scenario, func(t *testing.T) {
			tempDir := requestTestIsolateTempDir(t)
			handler := func(upload multipart.FileHeader, c *Context) string {
				if upload.Size != int64(len(content)) {
					t.Errorf("upload size = %d, want %d", upload.Size, len(content))
				}
				entries, err := os.ReadDir(tempDir)
				if err != nil || len(entries) == 0 {
					t.Fatalf("expected spilled file before handler exit: entries=%v err=%v", entries, err)
				}
				switch scenario {
				case "panic":
					panic("upload handler panic")
				case "abort":
					c.AbortWithStatusString(http.StatusTeapot, "stopped")
				case "logger fatal hook":
					c.logger.Error("logger failure after upload")
				}
				return "after"
			}
			e := requestTestEngine(t, http.MethodPost, "/upload", handler, []string{"upload"})
			var fatalCalls <-chan int
			if scenario == "logger fatal hook" {
				logTestDisableDiagnosticFile(t)
				logTestStoreLogger(e, &logTestPanicLogger{})
				fatalCalls = logTestCaptureFatal(t)
			}
			r, _ := testNewMultipart(t, "/upload", nil,
				testUpload{field: "upload", filename: "spill.txt", body: content})
			recorder := httptest.NewRecorder()
			logTestCaptureStderr(t, func() { e.ServeHTTP(recorder, r) })
			requestTestAssertTempDirEmpty(t, tempDir)
			if fatalCalls != nil {
				logTestRequireFatal(t, fatalCalls)
				if recorder.Code != http.StatusOK || recorder.Body.String() != "after" {
					t.Fatalf("logger-hook response = %d %q, want 200 after", recorder.Code, recorder.Body.String())
				}
				return
			}
			if scenario == "panic" {
				if recorder.Code != http.StatusInternalServerError {
					t.Fatalf("panic response status = %d, want 500", recorder.Code)
				}
			} else if recorder.Code != http.StatusTeapot || recorder.Body.String() != "stopped" {
				t.Fatalf("abort response = %d %q, want 418 stopped", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestRequestMultipartProbeDoesNotTrustContentLength(t *testing.T) {
	testWithLimits(t, 4096, 128, 8)
	r, _ := testNewMultipart(t, "/upload", nil, testUpload{
		field: "file", filename: "large.txt", body: []byte("123456789"),
	})
	r.ContentLength = 1
	_, _, _, _, err := requestTestParse(t, r, nil)
	if !errors.Is(err, requestBodyTooLargeError) {
		t.Fatalf("undersized ContentLength error = %v, want requestBodyTooLargeError", err)
	}
}

func TestRequestMultipartPipelineShapesAndCleanup(t *testing.T) {
	testWithLimits(t, 4096, 1, 128)
	tempDir := requestTestIsolateTempDir(t)
	contentA, contentB := []byte("first file content"), []byte("second file content")
	var (
		valueCount, ptrCount int
		firstValue, firstPtr []byte
		pointerContents      [][]byte
		valueContents        [][]byte
		note                 string
		readErr              error
	)
	e := requestTestEngine(t, http.MethodPost, "/upload", func(
		value multipart.FileHeader,
		pointer *multipart.FileHeader,
		pointers []*multipart.FileHeader,
		values []multipart.FileHeader,
		noteValue string,
	) string {
		note = noteValue
		firstValue, _, readErr = requestTestReadHeader(t, &value)
		if readErr != nil {
			return "read failed"
		}
		if pointer != nil {
			firstPtr, _, readErr = requestTestReadHeader(t, pointer)
		}
		ptrCount = len(pointers)
		for _, header := range pointers {
			content, _, err := requestTestReadHeader(t, header)
			if err != nil {
				readErr = err
			}
			pointerContents = append(pointerContents, content)
		}
		valueCount = len(values)
		for i := range values {
			content, _, err := requestTestReadHeader(t, &values[i])
			if err != nil {
				readErr = err
			}
			valueContents = append(valueContents, content)
		}
		entries, err := os.ReadDir(tempDir)
		if err != nil {
			readErr = err
		} else if len(entries) == 0 {
			readErr = errors.New("small aggregate memory threshold did not spill any file to disk")
		}
		return "ok"
	}, []string{"value", "pointer", "pointers", "values", "noteValue"})
	r, _ := testNewMultipart(t, "/upload?noteValue=query", url.Values{"noteValue": {"body"}},
		testUpload{field: "value", filename: "a.txt", body: contentA},
		testUpload{field: "value", filename: "b.txt", body: contentB},
		testUpload{field: "pointer", filename: "p.txt", body: contentA},
		testUpload{field: "pointers", filename: "ps1.txt", body: contentA},
		testUpload{field: "pointers", filename: "ps2.txt", body: contentB},
		testUpload{field: "values", filename: "vs1.txt", body: contentA},
		testUpload{field: "values", filename: "vs2.txt", body: contentB},
	)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if readErr != nil {
		t.Fatalf("read bound file: %v", readErr)
	}
	if recorder.Code != http.StatusOK || recorder.Body.String() != "ok" {
		t.Fatalf("response = %d %q, want 200 ok", recorder.Code, recorder.Body.String())
	}
	if !bytes.Equal(firstValue, contentA) || !bytes.Equal(firstPtr, contentA) {
		t.Fatalf("single file contents = %q and %q, want first upload", firstValue, firstPtr)
	}
	wantSlices := [][]byte{contentA, contentB}
	if ptrCount != 2 || valueCount != 2 || !reflect.DeepEqual(pointerContents, wantSlices) || !reflect.DeepEqual(valueContents, wantSlices) {
		t.Fatalf("slice shapes: pointers=%d %q values=%d %q", ptrCount, pointerContents, valueCount, valueContents)
	}
	if note != "body" {
		t.Fatalf("multipart body field = %q, want body to win over query", note)
	}
	requestTestAssertTempDirEmpty(t, tempDir)
}

func TestRequestNestedFileFieldIgnoresCollidingPath(t *testing.T) {
	type uploadPayload struct {
		Upload *multipart.FileHeader `json:"upload"`
	}
	testWithLimits(t, 4096, 8, 128)
	e := requestTestEngine(t, http.MethodPost, "/u/{upload}", func(payload uploadPayload) string {
		if payload.Upload == nil {
			return "missing"
		}
		return payload.Upload.Filename
	}, nil)
	r, _ := testNewMultipart(t, "/u/path-value", nil,
		testUpload{field: "upload", filename: "nested.txt", body: []byte("content")})
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "nested.txt" {
		t.Fatalf("nested file response = (%d, %q), want (200, nested.txt)", recorder.Code, recorder.Body.String())
	}
}

func TestRequestFormKeepsFullViewWhileBindingStaysSelected(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/parse?name=query&tracking=query",
		strings.NewReader("name=body&avatar=alice&noise=ignored"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r,
		methodPost, newRequestKeySet([]string{"name"}))
	if err != nil {
		t.Fatalf("parse selected form: %v", err)
	}
	t.Cleanup(func() { releasePooledForm(form) })
	if !reflect.DeepEqual(form.urlValues(), url.Values{"name": {"body"}}) {
		t.Fatalf("selected binding form = %#v, want only body-winning name", form.urlValues())
	}
	wantPost := url.Values{"name": {"body"}, "avatar": {"alice"}, "noise": {"ignored"}}
	if !reflect.DeepEqual(r.PostForm, wantPost) {
		t.Fatalf("PostForm = %#v, want the complete body %#v", r.PostForm, wantPost)
	}
	wantForm := url.Values{
		"name":     {"body", "query"},
		"avatar":   {"alice"},
		"noise":    {"ignored"},
		"tracking": {"query"},
	}
	if !reflect.DeepEqual(r.Form, wantForm) {
		t.Fatalf("Request.Form = %#v, want the complete merged view %#v", r.Form, wantForm)
	}
}

func TestRequestNativeFormOutlivesPooledBindingSelection(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	var capturedName, capturedNoise string
	e.register(methodPost, "/pooled", func(c *Context, name string) string {
		capturedName = c.FormValue("name")
		capturedNoise = c.PostFormValue("noise")
		return name
	})
	e.generateRoute()
	r := httptest.NewRequest(http.MethodPost, "/pooled", strings.NewReader("name=alice&noise=retained"))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, r)
	if recorder.Code != http.StatusOK || recorder.Body.String() != "alice" {
		t.Fatalf("pooled form response = (%d, %q)", recorder.Code, recorder.Body.String())
	}
	if capturedName != "alice" || capturedNoise != "retained" {
		t.Fatalf("native form values after request = (%q, %q), want (alice, retained)", capturedName, capturedNoise)
	}
}

func TestRequestPooledQueryEmptyAndUnsupportedBranches(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/query?id=1", nil)
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodGet, nil)
	if err != nil || form != nil {
		t.Fatalf("non-body parse without keys = (%#v, %v), want nil", form, err)
	}

	r = httptest.NewRequest(http.MethodPost, "/form", nil)
	r.Body = nil
	r.Header.Set(contentType, xWwwFormUrlencoded)
	form, _, _, _, err = parseRequestParameters(httptest.NewRecorder(), r,
		methodPost, newRequestKeySet([]string{"name"}))
	if err != nil || form == nil || len(form.values) != 0 || r.Form == nil || r.PostForm == nil {
		t.Fatalf("empty selective form = (%#v, %v)", form, err)
	}
	releasePooledForm(form)

	r = httptest.NewRequest(http.MethodPost, "/query?other=1", nil)
	r.Header.Set(contentType, "text/plain")
	form, _, _, _, err = parseRequestParameters(httptest.NewRecorder(), r,
		methodPost, newRequestKeySet([]string{"name"}))
	if err != nil || form != nil {
		t.Fatalf("unsupported media without selected query = (%#v, %v), want nil", form, err)
	}
}

func TestMultipartReadTrackerRestoresPreparedBody(t *testing.T) {
	r, _ := testNewMultipart(t, "/upload", url.Values{"name": {"alice"}}, testUpload{
		field: "file", filename: "a.txt", body: []byte("content"),
	})
	form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r,
		methodPost, newRequestKeySet([]string{"name", "file"}))
	if err != nil {
		t.Fatalf("parse multipart: %v", err)
	}
	if _, ok := r.Body.(*preparedRequestBody); !ok {
		t.Fatalf("Request.Body = %T, want the bounded prepared body after multipart parsing", r.Body)
	}
	if form == nil || form.values.Get("name") != "alice" {
		t.Fatalf("multipart form = %#v", form)
	}
	releasePooledForm(form)
}

func TestMultipartMalformedQueryDoesNotRejectUpload(t *testing.T) {
	testWithLimits(t, 4096, 128, 128)
	r, _ := testNewMultipart(t, "/upload", url.Values{"name": {"body"}}, testUpload{
		field: "file", filename: "a.txt", body: []byte("content"),
	})
	r.URL.RawQuery = "unrelated=%zz"
	r.RequestURI = "/upload?unrelated=%zz"
	form, files, _, _, err := requestTestParse(t, r, []string{"name", "file"})
	if err != nil {
		t.Fatalf("multipart with malformed unrelated query: %v", err)
	}
	if form.Get("name") != "body" || len(files["file"]) != 1 {
		t.Fatalf("multipart form/files = (%#v, %#v), want body field and upload", form, files)
	}
}

func TestValidateMultipartFileSizesRejectsMalformedBodies(t *testing.T) {
	const boundary = "boundary"
	for _, body := range []string{
		"not multipart",
		"--boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\nabc",
	} {
		if err := validateMultipartFileSizes([]byte(body), boundary, 8); err == nil {
			t.Fatalf("validateMultipartFileSizes(%q) unexpectedly succeeded", body)
		}
	}
}

func TestRequestMultipartPreScanClassifiesMalformedBody(t *testing.T) {
	testWithLimits(t, 128, 8, 8)
	r := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("not multipart"))
	r.Header.Set(contentType, multipartFormData+"; boundary=boundary")
	_, _, _, _, err := requestTestParse(t, r, nil)
	var clientErr *requestClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("malformed multipart error = %T %v, want requestClientError", err, err)
	}
}

func TestRequestMultipartRejectsAndCleansPreparsedForm(t *testing.T) {
	testWithLimits(t, 4096, 128, 128)
	tempDir := requestTestIsolateTempDir(t)
	r, _ := testNewMultipart(t, "/upload", url.Values{"name": {"middleware"}}, testUpload{
		field: "file", filename: "spilled.txt", body: []byte(strings.Repeat("x", 32)),
	})
	if err := r.ParseMultipartForm(1); err != nil {
		t.Fatalf("prepare middleware-owned multipart form: %v", err)
	}
	if r.MultipartForm == nil {
		t.Fatal("standard parser did not populate MultipartForm")
	}
	_, _, _, _, err := requestTestParse(t, r, nil)
	var clientErr *requestClientError
	if !errors.As(err, &clientErr) || !strings.Contains(err.Error(), "pre-populated Request.MultipartForm") {
		t.Fatalf("preparsed multipart error = %T %v, want explicit rejection", err, err)
	}
	if r.MultipartForm != nil {
		t.Fatal("rejected MultipartForm was not cleared")
	}
	requestTestAssertTempDirEmpty(t, tempDir)
}

func TestMultipartStorageErrorsRemainInternal(t *testing.T) {
	pathErr := &os.PathError{Op: "create", Path: "upload.tmp", Err: errors.New("disk full")}
	err := classifyMultipartParseError(pathErr)
	var internal *requestInternalError
	if !errors.As(err, &internal) {
		t.Fatalf("storage error = %T, want requestInternalError", err)
	}
	status, body := requestErrorResponse(err)
	if status != http.StatusInternalServerError ||
		body != http.StatusText(http.StatusInternalServerError) {
		t.Fatalf("storage response = (%d, %q), want generic 500", status, body)
	}
}

func TestRequestParseErrorClassification(t *testing.T) {
	testWithLimits(t, 128, 8, 128)
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "invalid content type", contentType: "application/json; charset", body: `{}`},
		{name: "malformed urlencoded", contentType: xWwwFormUrlencoded, body: "value=%zz"},
		{name: "missing multipart boundary", contentType: multipartFormData, body: "not multipart"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/parse", strings.NewReader(tt.body))
			r.Header.Set(contentType, tt.contentType)
			_, _, _, _, err := requestTestParse(t, r, nil)
			if err == nil {
				t.Fatal("parseRequestParameters() succeeded, want an error")
			}
			if errors.Is(err, requestBodyTooLargeError) {
				t.Fatalf("malformed request misclassified as too large: %v", err)
			}
		})
	}
}

func TestRequestHTTPErrorClassification(t *testing.T) {
	testWithLimits(t, 64, 8, 64)
	tests := []struct {
		name        string
		contentType string
		body        string
		fn          any
		names       []string
		wantStatus  int
		wantBody    string
	}{
		{
			name: "invalid content type is a parse error", contentType: "application/json; charset", body: `{}`,
			fn: func(id int) string { return "ok" }, names: []string{"id"},
			wantStatus: http.StatusBadRequest, wantBody: "invalid Content-Type",
		},
		{
			name: "empty JSON is a parse error", contentType: applicationJson, body: " \n",
			fn: func(id int) string { return "ok" }, names: []string{"id"},
			wantStatus: http.StatusBadRequest, wantBody: "JSON body is empty",
		},
		{
			name: "malformed form is a parse error", contentType: xWwwFormUrlencoded, body: "id=%zz",
			fn: func(id int) string { return "ok" }, names: []string{"id"},
			wantStatus: http.StatusBadRequest, wantBody: "invalid URL escape",
		},
		{
			name: "scalar conversion is a generic binding error", contentType: xWwwFormUrlencoded, body: "id=secret-invalid-number",
			fn: func(id int) string { return "ok" }, names: []string{"id"},
			wantStatus: http.StatusBadRequest, wantBody: http.StatusText(http.StatusBadRequest),
		},
		{
			name: "JSON type is a generic binding error", contentType: applicationJson, body: `{"id":"secret-invalid-type"}`,
			fn: func(id int, name string) string { return "ok" }, names: []string{"id", "name"},
			wantStatus: http.StatusBadRequest, wantBody: http.StatusText(http.StatusBadRequest),
		},
		{
			name: "oversize body is 413", contentType: xWwwFormUrlencoded, body: strings.Repeat("x", 65),
			fn: func(id int) string { return "ok" }, names: []string{"id"},
			wantStatus: http.StatusRequestEntityTooLarge, wantBody: http.StatusText(http.StatusRequestEntityTooLarge),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := requestTestEngine(t, http.MethodPost, "/errors", tt.fn, tt.names)
			r := httptest.NewRequest(http.MethodPost, "/errors", strings.NewReader(tt.body))
			r.Header.Set(contentType, tt.contentType)
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, r)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%q", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), tt.wantBody) {
				t.Fatalf("body = %q, want it to contain %q", recorder.Body.String(), tt.wantBody)
			}
			if strings.Contains(tt.name, "binding error") && strings.Contains(recorder.Body.String(), "secret-") {
				t.Fatalf("binding error leaked internals: %q", recorder.Body.String())
			}
		})
	}

	t.Run("validation error keeps application message", func(t *testing.T) {
		e := requestTestEngine(t, http.MethodPost, "/validate", func(value requestTestValidated) string {
			t.Fatal("handler ran after validation failed")
			return ""
		}, nil)
		r := httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader(""))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusBadRequest || recorder.Body.String() != requestTestValidationError.Error() {
			t.Fatalf("validation response = %d %q, want 400 %q", recorder.Code, recorder.Body.String(), requestTestValidationError)
		}
	})
}

func TestRequestBodyLimitFallback(t *testing.T) {
	testWithLimits(t, 0, 0, 0)
	payload := strings.Repeat("x", defaultMaxBodySize+1)
	r := httptest.NewRequest(http.MethodPost, "/limit", strings.NewReader(payload))
	r.Header.Set(contentType, xWwwFormUrlencoded)
	_, _, _, _, err := requestTestParse(t, r, nil)
	if !errors.Is(err, requestBodyTooLargeError) {
		t.Fatalf("corrupt body limit fallback error = %v", err)
	}
}
