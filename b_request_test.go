// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bufio"
	"bytes"
	"context"

	"encoding/json"
	"errors"

	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"

	"sync"
	"sync/atomic"

	"testing"
	"time"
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
	r.URL.RawQuery = "id=1&id=2&name=a+b&na%6De=percent&empty=&flag&other=9&ID=wrong&=novalue&id=3"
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

	// Malformed queries are rejected as a whole, matching urlencoded bodies.
	for _, raw := range []string{"id=1&bad=%zz", "id=1&semi=1;x=2", "id=1&other=%zz"} {
		r.URL.RawQuery = raw
		if got := queryValuesFor(r, keys); got != nil {
			t.Fatalf("malformed query %q = %#v, want nil", raw, got)
		}
		_, _, _, _, err := parseRequestParameters(
			httptest.NewRecorder(), r, methodGet, newRequestKeySet(keys),
		)
		if err == nil {
			t.Fatalf("malformed query %q was accepted", raw)
		}
	}
}

func TestQueryAndFormBodyRejectSameMalformedSyntax(t *testing.T) {
	keys := newRequestKeySet([]string{"name"})
	for _, raw := range []string{"name=one;bad", "name=%zz"} {
		queryRequest := httptest.NewRequest(http.MethodGet, "/", nil)
		queryRequest.URL.RawQuery = raw
		_, _, _, _, queryErr := parseRequestParameters(
			httptest.NewRecorder(), queryRequest, methodGet, keys,
		)

		bodyRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(raw))
		bodyRequest.Header.Set(contentType, xWwwFormUrlencoded)
		_, _, _, _, bodyErr := parseRequestParameters(
			httptest.NewRecorder(), bodyRequest, methodPost, keys,
		)

		if queryErr == nil || bodyErr == nil {
			t.Fatalf("malformed input %q accepted: query=%v body=%v", raw, queryErr, bodyErr)
		}
		if queryErr.Error() != bodyErr.Error() {
			t.Fatalf("malformed input %q errors differ: query=%v body=%v", raw, queryErr, bodyErr)
		}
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
			if errors.Is(err, errRequestBodyTooLarge) {
				t.Fatalf("empty JSON misclassified as too large: %v", err)
			}
		})
	}
}

func TestClassifyBodyReadErrorPreservesSizeSentinel(t *testing.T) {
	if got := classifyBodyReadError(errRequestBodyTooLarge); !errors.Is(got, errRequestBodyTooLarge) {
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
					if size > limit && !errors.Is(err, errRequestBodyTooLarge) {
						t.Fatalf("oversize body error = %v, want errRequestBodyTooLarge", err)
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
		if !errors.Is(err, errRequestBodyTooLarge) {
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
		if !errors.Is(err, errRequestBodyTooLarge) {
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
	if len(form.values) != 0 || len(form.objects) != 0 || len(form.sets) != 0 ||
		len(form.body) != 0 || form.bodyRetained {
		t.Fatalf("released form retained binding state: %+v", form)
	}
}

func TestRequestUnsupportedMediaHonorsBodyLimit(t *testing.T) {
	testWithLimits(t, 32, 8, 128)
	r := httptest.NewRequest(http.MethodPost, "/raw?name=query", strings.NewReader(strings.Repeat("x", 33)))
	r.Header.Set(contentType, "text/plain")
	r.ContentLength = -1
	form, files, body, jsonMedia, err := requestTestParse(t, r, []string{"name"})
	if !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("unsupported-media oversize error = %v, want errRequestBodyTooLarge (form=%#v files=%#v body=%v json=%v)", err, form, files, body, jsonMedia)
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
		if !errors.Is(err, errRequestBodyTooLarge) {
			t.Fatalf("per-file pre-scan error = %v, want errRequestBodyTooLarge", err)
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
		if !errors.Is(err, errRequestBodyTooLarge) {
			t.Fatalf("per-file oversize error = %v, want errRequestBodyTooLarge", err)
		}
		requestTestAssertTempDirEmpty(t, tempDir)
	})
}

func TestRequestMultipartPipelineCleansTempFilesOnAbnormalExit(t *testing.T) {
	testWithLimits(t, 4096, 1, 128)
	content := []byte("file content that must spill to disk")
	for _, scenario := range []string{"panic", "abort"} {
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
				}
				return "after"
			}
			e := requestTestEngine(t, http.MethodPost, "/upload", handler, []string{"upload"})
			r, _ := testNewMultipart(t, "/upload", nil,
				testUpload{field: "upload", filename: "spill.txt", body: content})
			recorder := httptest.NewRecorder()
			logTestCaptureStderr(t, func() { e.ServeHTTP(recorder, r) })
			requestTestAssertTempDirEmpty(t, tempDir)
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
	if !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("undersized ContentLength error = %v, want errRequestBodyTooLarge", err)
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

func TestMultipartMalformedQueryRejectsUpload(t *testing.T) {
	testWithLimits(t, 4096, 128, 128)
	r, _ := testNewMultipart(t, "/upload", url.Values{"name": {"body"}}, testUpload{
		field: "file", filename: "a.txt", body: []byte("content"),
	})
	r.URL.RawQuery = "unrelated=%zz"
	r.RequestURI = "/upload?unrelated=%zz"
	form, files, _, _, err := requestTestParse(t, r, []string{"name", "file"})
	if err == nil || !strings.Contains(err.Error(), "invalid URL escape") {
		t.Fatalf("multipart with malformed unrelated query error = %v", err)
	}
	if form != nil || files != nil {
		t.Fatalf("rejected multipart form/files = (%#v, %#v), want nil", form, files)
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
			if errors.Is(err, errRequestBodyTooLarge) {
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
	if !errors.Is(err, errRequestBodyTooLarge) {
		t.Fatalf("corrupt body limit fallback error = %v", err)
	}
}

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
			if !errors.Is(err, errRequestBodyTooLarge) {
				t.Fatalf("prepareRequestBody error = %v, want errRequestBodyTooLarge", err)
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
		if !errors.Is(err, errRequestBodyTooLarge) {
			t.Fatalf("unsupported-media error = %v, want errRequestBodyTooLarge", err)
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
	if !errors.Is(err, errRequestBodyTooLarge) {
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

const rrEdgeTestTimeout = 2 * time.Second

// rrEdgeRun gives every operation using an injected reader or writer a cancellable
// context. The worker never calls testing.T: failures are returned to the test
// goroutine. Callbacks must keep injected I/O nonblocking or observe ctx; after a
// timeout rrEdgeRun cancels the context and bounds the wait for worker exit.
func rrEdgeRun(t *testing.T, fn func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rrEdgeTestTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("panic: %v", recovered)
			}
			done <- err
		}()
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
			return
		}
		err = fn(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("request/response edge operation failed while canceling: %v", err)
			}
		case <-time.After(rrEdgeTestTimeout):
			t.Fatal("request/response edge worker did not exit after cancellation")
		}
		t.Fatalf("request/response edge operation timed out after %s", rrEdgeTestTimeout)
	}
}

type rrEdgeReadStep struct {
	data []byte
	err  error
}

// rrEdgeReadCloser is a deterministic, concurrency-safe fault-injecting body.
// A step may return data and an error together, which exercises parsers that
// buffer a complete final read before observing its error.
type rrEdgeReadCloser struct {
	mu         sync.Mutex
	steps      []rrEdgeReadStep
	index      int
	offset     int
	calls      int
	closeCalls int
	closeErr   error
}

func (r *rrEdgeReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.index >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.index]
	n := copy(p, step.data[r.offset:])
	r.offset += n
	if r.offset == len(step.data) {
		r.index++
		r.offset = 0
	}
	return n, step.err
}

func (r *rrEdgeReadCloser) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeCalls++
	return r.closeErr
}

func (r *rrEdgeReadCloser) snapshot() (calls, closeCalls int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.closeCalls
}

type rrEdgeWriter struct {
	mu         sync.Mutex
	header     http.Header
	statuses   []int
	body       bytes.Buffer
	writeCalls int
	writeN     int
	writeErr   error
}

func rrEdgeNewWriter() *rrEdgeWriter {
	return &rrEdgeWriter{header: make(http.Header), writeN: -1}
}

func (w *rrEdgeWriter) Header() http.Header {
	return w.header
}

func (w *rrEdgeWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.statuses = append(w.statuses, code)
}

func (w *rrEdgeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeCalls++
	n := len(p)
	if w.writeErr != nil && w.writeN >= 0 && w.writeN < n {
		n = w.writeN
	}
	if n > 0 {
		_, _ = w.body.Write(p[:n])
	}
	return n, w.writeErr
}

func (w *rrEdgeWriter) snapshot() (http.Header, []int, string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header.Clone(), append([]int(nil), w.statuses...), w.body.String(), w.writeCalls
}

type rrEdgeFlushWriter struct {
	*rrEdgeWriter
	mu            sync.Mutex
	flushCalls    int
	deadlineCalls int
	flushErr      error
	deadlineErr   error
}

func (w *rrEdgeFlushWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushCalls++
	return w.flushErr
}

func (w *rrEdgeFlushWriter) SetWriteDeadline(time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadlineCalls++
	return w.deadlineErr
}

func (w *rrEdgeFlushWriter) flushSnapshot() (flushes, deadlines int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushCalls, w.deadlineCalls
}

type rrEdgeHijackWriter struct {
	*rrEdgeWriter
	mu       sync.Mutex
	calls    int
	conn     net.Conn
	buffered *bufio.ReadWriter
	err      error
}

func (w *rrEdgeHijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return w.conn, w.buffered, w.err
}

type rrEdgeUnwrapWriter struct {
	http.ResponseWriter
}

func (w *rrEdgeUnwrapWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type rrEdgeLogEntry struct {
	message string
	kv      []any
}

type rrEdgeLogger struct {
	mu      sync.Mutex
	entries []rrEdgeLogEntry
}

func (*rrEdgeLogger) Info(string, ...any)  {}
func (*rrEdgeLogger) Warn(string, ...any)  {}
func (*rrEdgeLogger) Print(string, ...any) {}
func (l *rrEdgeLogger) Error(message string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, rrEdgeLogEntry{message: message, kv: append([]any(nil), kv...)})
}

func (l *rrEdgeLogger) snapshot() []rrEdgeLogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := make([]rrEdgeLogEntry, len(l.entries))
	copy(entries, l.entries)
	return entries
}

func rrEdgeParse(t *testing.T, r *http.Request, keys any) (url.Values, filesMap, *bytes.Buffer, bool, error) {
	t.Helper()
	_, keySet, _ := requestKeySource(keys)
	form, files, body, jsonMedia, err := parseRequestParameters(rrEdgeNewWriter(), r, methodPost, keySet)
	parsedMultipart := r.MultipartForm
	t.Cleanup(func() {
		if form != nil {
			releasePooledForm(form)
		}
		if body != nil {
			releaseBodyBuffer(body)
		}
		if parsedMultipart != nil {
			_ = parsedMultipart.RemoveAll()
		}
	})
	return form.urlValues(), files, body, jsonMedia, err
}

func rrEdgeAbort(t *testing.T, fn func()) responseAbort {
	t.Helper()
	var halt responseAbort
	rrEdgeRun(t, func(ctx context.Context) error {
		recovered := testCapturePanic(fn)
		if recovered == nil {
			return errors.New("writeRequestError returned without aborting")
		}
		var ok bool
		halt, ok = recovered.(responseAbort)
		if !ok {
			return fmt.Errorf("writeRequestError panicked with %T, want responseAbort", recovered)
		}
		return nil
	})
	return halt
}

func TestRequestResponseEdgeErrorsAndReplayBody(t *testing.T) {
	cause := errors.New("edge cause")
	client := &requestClientError{err: cause}
	internal := &requestInternalError{err: cause}
	if client.Error() != cause.Error() || client.Unwrap() != cause || !errors.Is(client, cause) {
		t.Fatalf("client error did not preserve its cause: %#v", client)
	}
	if internal.Error() != cause.Error() || internal.Unwrap() != cause || !errors.Is(internal, cause) {
		t.Fatalf("internal error did not preserve its cause: %#v", internal)
	}

	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{name: "nil", status: http.StatusInternalServerError, body: "Internal Server Error"},
		{name: "generic", err: errors.New("secret"), status: http.StatusInternalServerError, body: "Internal Server Error"},
		{name: "internal", err: internal, status: http.StatusInternalServerError, body: "Internal Server Error"},
		{name: "client", err: client, status: http.StatusBadRequest, body: cause.Error()},
		{name: "wrapped client", err: fmt.Errorf("outer: %w", client), status: http.StatusBadRequest, body: cause.Error()},
		{name: "too large", err: errRequestBodyTooLarge, status: http.StatusRequestEntityTooLarge, body: "Request Entity Too Large"},
		{name: "wrapped too large", err: fmt.Errorf("outer: %w", errRequestBodyTooLarge), status: http.StatusRequestEntityTooLarge, body: "Request Entity Too Large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := requestErrorResponse(tc.err)
			if status != tc.status || body != tc.body {
				t.Fatalf("requestErrorResponse = (%d, %q), want (%d, %q)", status, body, tc.status, tc.body)
			}
		})
	}

	if err := (&replayRequestBody{Reader: bytes.NewReader(nil)}).Close(); err != nil {
		t.Fatalf("Close with nil closer: %v", err)
	}
	for _, closeErr := range []error{nil, errors.New("close failed")} {
		closer := &rrEdgeReadCloser{closeErr: closeErr}
		body := &replayRequestBody{Reader: bytes.NewReader([]byte("replay")), closer: closer}
		var got error
		rrEdgeRun(t, func(ctx context.Context) error { got = body.Close(); return nil })
		_, calls := closer.snapshot()
		if calls != 1 || !errors.Is(got, closeErr) {
			t.Fatalf("Close = %v, calls=%d, want %v and one call", got, calls, closeErr)
		}
	}
}

func TestRequestResponseEdgePrepareRequestBody(t *testing.T) {
	testWithLimits(t, 4, 8, 128)
	for _, tc := range []struct {
		name          string
		method        string
		contentLength int64
		steps         []rrEdgeReadStep
		nilBody       bool
		noBody        bool
		limit         int64
		wantErr       error
		wantData      string
		wantCalls     int
	}{
		{name: "non body method", method: http.MethodGet, contentLength: 99, steps: []rrEdgeReadStep{{data: []byte("data")}}, limit: 4},
		{name: "nil body", method: http.MethodPost, nilBody: true, limit: 4},
		{name: "known no body", method: http.MethodPost, noBody: true, limit: 4},
		{name: "known oversize", method: http.MethodPost, contentLength: 5, steps: []rrEdgeReadStep{{data: []byte("data")}}, limit: 4, wantErr: errRequestBodyTooLarge},
		{name: "known exact", method: http.MethodPut, contentLength: 4, steps: []rrEdgeReadStep{{data: []byte("data")}}, limit: 4, wantData: "data"},
		{name: "unknown length", method: http.MethodPatch, contentLength: -1, steps: []rrEdgeReadStep{{data: []byte("data")}}, limit: 4, wantData: "data"},
		{name: "zero with body", method: http.MethodPost, steps: []rrEdgeReadStep{{data: []byte("data")}}, limit: 4, wantData: "data"},
		{name: "non positive limit falls back", method: http.MethodPost, contentLength: -1, steps: []rrEdgeReadStep{{data: []byte("ok")}}, limit: 0, wantData: "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maxBodySize.Store(tc.limit)
			body := &rrEdgeReadCloser{steps: tc.steps}
			r := httptest.NewRequest(tc.method, "/", nil)
			r.ContentLength = tc.contentLength
			switch {
			case tc.nilBody:
				r.Body = nil
			case tc.noBody:
				r.Body = http.NoBody
			default:
				r.Body = body
			}
			original := r.Body
			var err error
			rrEdgeRun(t, func(ctx context.Context) error {
				err = prepareRequestBody(rrEdgeNewWriter(), r)
				return nil
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("prepareRequestBody error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("prepareRequestBody: %v", err)
			}
			calls, _ := body.snapshot()
			if calls != tc.wantCalls {
				t.Fatalf("body reads = %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantData != "" {
				if _, ok := r.Body.(*replayRequestBody); ok {
					t.Fatal("unknown-length raw body was replaced with a replay buffer")
				}
				if r.ContentLength != tc.contentLength {
					t.Fatalf("prepared content length = %d, want unchanged %d", r.ContentLength, tc.contentLength)
				}
				var data []byte
				rrEdgeRun(t, func(ctx context.Context) error {
					var readErr error
					data, readErr = io.ReadAll(r.Body)
					return readErr
				})
				if string(data) != tc.wantData {
					t.Fatalf("streamed data = %q, want %q", data, tc.wantData)
				}
				rrEdgeRun(t, func(ctx context.Context) error { return r.Body.Close() })
				_, closeCalls := body.snapshot()
				if closeCalls != 1 {
					t.Fatalf("original body close calls = %d, want 1", closeCalls)
				}
			} else if tc.wantErr == nil && r.Body != original {
				t.Fatal("body that did not need streaming protection was replaced")
			}
		})
	}
}

func TestRequestResponseEdgeQueryAndKeySources(t *testing.T) {
	keys := newRequestKeySet([]string{"name", "tag"})
	for _, tc := range []struct {
		name  string
		query string
		keys  requestKeySet
		want  url.Values
	}{
		{name: "empty query", query: "", keys: keys},
		{name: "no keys", query: "name=ignored", keys: nil},
		{name: "single pair", query: "name=one", keys: keys, want: url.Values{"name": {"one"}}},
		{name: "repeated and unrelated", query: "name=one&tag=a&tag=b&other=x", keys: keys, want: url.Values{"name": {"one"}, "tag": {"a", "b"}}},
		{name: "empty parts", query: "&&name=one&&", keys: keys, want: url.Values{"name": {"one"}}},
		{name: "semicolon rejected", query: "name=one;bad&tag=ok", keys: keys},
		{name: "malformed key", query: "%zz=bad&name=ok", keys: keys},
		{name: "malformed value", query: "name=%zz&tag=ok", keys: keys},
		{name: "unselected key", query: "other=x&name=ok", keys: keys, want: url.Values{"name": {"ok"}}},
		{name: "unselected malformed value", query: "other=%zz&name=ok", keys: keys},
		{name: "escaped key", query: "na%6de=ok&name=second", keys: keys, want: url.Values{"name": {"ok", "second"}}},
		{name: "decoding", query: "name=a+b&name=c%20d", keys: keys, want: url.Values{"name": {"a b", "c d"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Request{URL: &url.URL{RawQuery: tc.query}}
			if got := queryValuesForSet(r, tc.keys); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("queryValuesForSet = %#v, want %#v", got, tc.want)
			}
		})
	}

	iterator := queryIterator{raw: "&&name=ok"}
	if key, value, ok := iterator.nextDecodedTolerant(); !ok || key != "name" || value != "ok" {
		t.Fatalf("nextDecodedTolerant with empty parts = (%q, %q, %t), want name ok true", key, value, ok)
	}

	count, set, selected := requestKeySource(keys)
	if count != 2 || len(set) != 2 || !selected {
		t.Fatalf("set source = (%d, %#v, %t), want two selected keys", count, set, selected)
	}
	count, set, selected = requestKeySource([]string{"name", "name", "tag"})
	if count != 3 || len(set) != 2 || !selected {
		t.Fatalf("slice source = (%d, %#v, %t), want count 3 and two unique keys", count, set, selected)
	}
	count, set, selected = requestKeySource("unsupported")
	if count != 0 || set != nil || selected {
		t.Fatalf("unsupported source = (%d, %#v, %t), want (0, nil, false)", count, set, selected)
	}

	r := httptest.NewRequest(http.MethodGet, "/?name=query&other=ignored", strings.NewReader("untouched"))
	form, files, body, jsonMedia, err := parseRequestParameters(rrEdgeNewWriter(), r, methodGet, keys)
	if err != nil || !reflect.DeepEqual(form.urlValues(), url.Values{"name": {"query"}}) ||
		files != nil || body != nil || jsonMedia {
		t.Fatalf("non-body parse = (%#v, %#v, %v, %v, %v)", form, files, body, jsonMedia, err)
	}

	r = httptest.NewRequest(http.MethodPost, "/?name=query&other=ignored", nil)
	r.Header.Set(contentType, "text/plain")
	values, _, _, _, err := rrEdgeParse(t, r, keys)
	if err != nil || !reflect.DeepEqual(values, url.Values{"name": {"query"}}) {
		t.Fatalf("unsupported-media query parse = (%#v, %v)", values, err)
	}

	r = httptest.NewRequest(http.MethodPost, "/?name=query", nil)
	r.Header.Set(contentType, "text/plain")
	values, _, _, _, err = rrEdgeParse(t, r, keys)
	if err != nil || !reflect.DeepEqual(values, url.Values{"name": {"query"}}) {
		t.Fatalf("unsupported-media single query parse = (%#v, %v)", values, err)
	}
}

func TestQueryParameterLimitIsShared(t *testing.T) {
	atLimit := strings.Repeat("noise=x&", maxQueryParameters-1) + "name=ok"
	overLimit := strings.Repeat("noise=x&", maxQueryParameters) + "name=hidden"
	if !queryWithinParameterLimit(atLimit) || queryWithinParameterLimit(overLimit) {
		t.Fatal("query parameter limit boundary is incorrect")
	}
	keys := newRequestKeySet([]string{"name"})
	r := &http.Request{URL: &url.URL{RawQuery: atLimit}}
	if got := queryValuesForSet(r, keys).Get("name"); got != "ok" {
		t.Fatalf("at-limit selected name = %q, want ok", got)
	}
	r.URL.RawQuery = overLimit
	if got := queryValuesForSet(r, keys); len(got) != 0 {
		t.Fatalf("over-limit selected query = %#v, want empty", got)
	}
	queryContext := &Context{request: r}
	if got := queryContext.queryValues(); len(got) != 0 {
		t.Fatalf("over-limit native query = %#v, want empty", got)
	}
	if got := queryMapCapacity(overLimit, 3); got != 3 {
		t.Fatalf("over-limit query capacity = %d, want base 3", got)
	}

	for _, tc := range []struct {
		name string
		body string
		over bool
	}{
		{name: "at limit", body: atLimit},
		{name: "over limit", body: overLimit, over: true},
	} {
		t.Run("urlencoded/"+tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			r.Header.Set(contentType, xWwwFormUrlencoded)
			form, _, _, _, err := parseRequestParameters(httptest.NewRecorder(), r, methodPost, keys)
			if tc.over {
				if err == nil || !strings.Contains(err.Error(), "number of URL query parameters exceeded limit") {
					t.Fatalf("over-limit urlencoded error = %v", err)
				}
				return
			}
			if err != nil || form.urlValues().Get("name") != "ok" {
				t.Fatalf("at-limit urlencoded form/error = (%#v, %v)", form.urlValues(), err)
			}
		})
	}

	native := url.Values{"name": {"body"}}
	if err := appendQueryValues(native, overLimit); err != nil {
		t.Fatalf("over-limit native query error: %v", err)
	}
	form := acquirePooledForm(len(keys))
	form.appendValue("name", "body")
	if err := mergeQueryViews(r, native, form, keys); err != nil {
		releasePooledForm(form)
		t.Fatalf("over-limit merge error: %v", err)
	}
	if !reflect.DeepEqual(native, url.Values{"name": {"body"}}) ||
		!reflect.DeepEqual(form.values, url.Values{"name": {"body"}}) {
		t.Fatalf("over-limit query changed body views: native=%#v selected=%#v", native, form.values)
	}
	releasePooledForm(form)

	c := &Context{request: r}
	if got := c.Query("name"); got != empty {
		t.Fatalf("Context.Query over limit = %q, want empty", got)
	}
}

func TestQueryParameterLimitRejectsBeforeMiddleware(t *testing.T) {
	e := testNewEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	middlewareCalled := false
	handlerCalled := false
	e.use(func(c *Context) {
		middlewareCalled = true
		c.Next()
	})
	e.register(methodGet, "/query", func(name string) string {
		handlerCalled = true
		return name
	})
	e.generateRoute()
	raw := strings.Repeat("noise=x&", maxQueryParameters) + "name=hidden"
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/query?"+raw, nil))
	if rec.Code != http.StatusBadRequest || rec.Body.String() != errQueryParameterLimit.Error() {
		t.Fatalf("over-limit query response = (%d, %q), want 400 limit error", rec.Code, rec.Body.String())
	}
	if middlewareCalled || handlerCalled {
		t.Fatalf("over-limit query reached middleware=%t handler=%t", middlewareCalled, handlerCalled)
	}
}

func TestRequestResponseEdgeParseInputErrors(t *testing.T) {
	testWithLimits(t, 128, 8, 128)
	readFailure := errors.New("parser read failed")
	maxBytes := &http.MaxBytesError{Limit: 128}
	for _, mediaType := range []string{applicationJson, xWwwFormUrlencoded} {
		for _, tc := range []struct {
			name         string
			readErr      error
			wantTooLarge bool
			wantClient   bool
		}{
			{name: "I/O error", readErr: readFailure},
			{name: "unexpected EOF", readErr: io.ErrUnexpectedEOF, wantClient: true},
			{name: "MaxBytes error", readErr: maxBytes, wantTooLarge: true},
		} {
			t.Run(mediaType+"/"+tc.name, func(t *testing.T) {
				body := &rrEdgeReadCloser{steps: []rrEdgeReadStep{{err: tc.readErr}}}
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.Body = body
				r.ContentLength = 1
				r.Header.Set(contentType, mediaType)
				_, _, _, _, err := rrEdgeRunParse(t, r)
				if tc.wantTooLarge {
					if !errors.Is(err, errRequestBodyTooLarge) {
						t.Fatalf("parse error = %v, want errRequestBodyTooLarge", err)
					}
				} else if tc.wantClient {
					var client *requestClientError
					if !errors.As(err, &client) {
						t.Fatalf("parse error = %v, want client read failure", err)
					}
				} else {
					var internal *requestInternalError
					if !errors.As(err, &internal) || !errors.Is(err, readFailure) {
						t.Fatalf("parse error = %v, want internal read failure", err)
					}
				}
			})
		}
	}

	t.Run("nil JSON body", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = nil
		r.Header.Set(contentType, applicationJson)
		_, _, body, jsonMedia, err := rrEdgeRunParse(t, r)
		if err != nil || body != nil || jsonMedia {
			t.Fatalf("nil JSON parse = (%v, %v, %v)", body, jsonMedia, err)
		}
	})

	t.Run("nil urlencoded body initializes PostForm", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = nil
		form, _, _, _, err := rrEdgeRunParse(t, r)
		if err != nil || form == nil || r.PostForm == nil || r.Form == nil || len(r.PostForm) != 0 {
			t.Fatalf("nil form parse = (%#v, %#v, %#v, %v)", form, r.PostForm, r.Form, err)
		}
	})

	t.Run("unsupported media unexpected EOF is a client error", func(t *testing.T) {
		body := &rrEdgeReadCloser{steps: []rrEdgeReadStep{{err: io.ErrUnexpectedEOF}}}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = -1
		r.Header.Set(contentType, "text/plain")
		_, _, _, _, err := rrEdgeRunParse(t, r)
		var client *requestClientError
		if !errors.As(err, &client) {
			t.Fatalf("parse error = %v, want client read failure", err)
		}
	})

	t.Run("malformed urlencoded body", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("name=%zz"))
		r.Header.Set(contentType, xWwwFormUrlencoded)
		_, _, _, _, err := rrEdgeRunParse(t, r)
		var client *requestClientError
		if !errors.As(err, &client) {
			t.Fatalf("parse error = %v, want requestClientError", err)
		}
	})
}

func TestRequestResponseEdgeSelectedFormParserBranches(t *testing.T) {
	keys := requestKeySet{"name": {}}
	form, err := formValuesForSet([]byte("name=alice&noise=ignored"), keys)
	if err != nil || !reflect.DeepEqual(form.urlValues(), url.Values{"name": {"alice"}}) {
		releasePooledForm(form)
		t.Fatalf("small selected form = (%#v, %v)", form, err)
	}
	releasePooledForm(form)
	prefix := "name=alice&&noise=ignored&"
	form, err = formValuesForSet([]byte(prefix+strings.Repeat("other=x&", 8)), keys)
	if err != nil || !reflect.DeepEqual(form.urlValues(), url.Values{"name": {"alice"}}) {
		releasePooledForm(form)
		t.Fatalf("large selected form with empty pair = (%#v, %v)", form, err)
	}
	releasePooledForm(form)
	tests := []struct {
		name string
		body string
	}{
		{name: "semicolon", body: prefix + "bad;key=x&" + strings.Repeat("other=x&", 8)},
		{name: "invalid key escape", body: prefix + "%zz=x&" + strings.Repeat("other=x&", 8)},
		{name: "invalid value escape", body: prefix + "name=%zz&" + strings.Repeat("other=x&", 8)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := formValuesForSet([]byte(tc.body), keys); err == nil {
				t.Fatal("malformed selected form succeeded")
			}
		})
	}
	form, err = formValuesForSet(nil, keys)
	if err != nil || form == nil || len(form.values) != 0 {
		t.Fatalf("empty selected form = (%#v, %v), want empty form", form, err)
	}
	releasePooledForm(form)

	large := "name=alice&" + strings.Repeat("noise=x&", maxPooledFormBytes/4)
	form, err = formValuesForSet([]byte(large), keys)
	if err != nil || form.urlValues().Get("name") != "alice" || !form.large {
		t.Fatalf("large selected form = (%#v, %v)", form, err)
	}
	releasePooledForm(form)
}

func TestPooledQuerySelectionBranches(t *testing.T) {
	emptyNative := make(url.Values)
	if err := appendQueryValues(emptyNative, empty); err != nil {
		t.Fatalf("empty native query error: %v", err)
	}
	if len(emptyNative) != 0 {
		t.Fatalf("empty native query = %#v, want empty", emptyNative)
	}
	nativeQuery := make(url.Values)
	if err := appendQueryValues(nativeQuery, "name=alice&name=bob&other=y"); err != nil {
		t.Fatalf("native query error: %v", err)
	}
	if want := (url.Values{"name": {"alice", "bob"}, "other": {"y"}}); !reflect.DeepEqual(nativeQuery, want) {
		t.Fatalf("native query = %#v, want %#v", nativeQuery, want)
	}
	for _, raw := range []string{"name=alice&bad;key=x", "name=alice&%zz=x"} {
		if err := appendQueryValues(make(url.Values), raw); err == nil {
			t.Fatalf("malformed native query %q was accepted", raw)
		}
	}
	keys := requestKeySet{"name": {}}
	r := &http.Request{URL: &url.URL{RawQuery: "&&name=alice&other=x"}}
	form := acquirePooledForm(len(keys))
	if err := form.parseQuery(r, keys); err != nil {
		releasePooledForm(form)
		t.Fatalf("selected query error: %v", err)
	}
	if !reflect.DeepEqual(form.values, url.Values{"name": {"alice"}}) {
		releasePooledForm(form)
		t.Fatalf("selected query = %#v, want only selected name", form.values)
	}
	releasePooledForm(form)

	form = acquirePooledForm(len(keys))
	for _, raw := range []string{"&&name=alice&bad;key=x", "name=alice&%zz=x", "name=alice&name=%zz"} {
		r.URL.RawQuery = raw
		if err := form.parseQuery(r, keys); err == nil {
			releasePooledForm(form)
			t.Fatalf("malformed selected query %q was accepted", raw)
		}
		clear(form.values)
	}
	releasePooledForm(form)

	form = acquirePooledForm(len(keys))
	if err := form.parseQuery(&http.Request{URL: &url.URL{}}, keys); err != nil {
		releasePooledForm(form)
		t.Fatalf("empty query selection error: %v", err)
	}
	if err := form.parseQuery(r, nil); err != nil {
		releasePooledForm(form)
		t.Fatalf("nil selected keys error: %v", err)
	}
	if len(form.values) != 0 {
		releasePooledForm(form)
		t.Fatalf("empty query selection = %#v, want empty", form.values)
	}
	releasePooledForm(form)

	body, err := formValuesForSet([]byte("name=body"), keys)
	if err != nil {
		t.Fatalf("parse precedence body: %v", err)
	}
	queryRequest := &http.Request{URL: &url.URL{RawQuery: "name=query&queryOnly=yes&other=x"}}
	native := make(url.Values)
	if err := mergeQueryViews(queryRequest, native, body, requestKeySet{"name": {}, "queryOnly": {}}); err != nil {
		releasePooledForm(body)
		t.Fatalf("merge valid query error: %v", err)
	}
	want := url.Values{"name": {"body"}, "queryOnly": {"yes"}}
	if !reflect.DeepEqual(body.values, want) {
		releasePooledForm(body)
		t.Fatalf("merged query = %#v, want %#v", body.values, want)
	}
	if native.Get("name") != "query" || native.Get("other") != "x" {
		releasePooledForm(body)
		t.Fatalf("native query = %#v, want every decoded query key", native)
	}
	releasePooledForm(body)

	form = acquirePooledForm(len(keys))
	native = make(url.Values)
	if err := mergeQueryViews(&http.Request{URL: &url.URL{RawQuery: "other=x"}}, native, form, keys); err != nil {
		releasePooledForm(form)
		t.Fatalf("merge unselected query error: %v", err)
	}
	if len(form.values) != 0 {
		releasePooledForm(form)
		t.Fatalf("invalid query value was retained: %#v", form.values)
	}
	if native.Get("other") != "x" {
		releasePooledForm(form)
		t.Fatalf("unselected native query = %#v, want unrelated key", native)
	}
	releasePooledForm(form)
}

func TestMergeSelectedFormInPlacePrecedence(t *testing.T) {
	body := url.Values{"name": {"body"}}
	query := url.Values{"name": {"query"}, "queryOnly": {"yes"}}
	got := mergeSelectedFormInPlace(query, body)
	want := url.Values{"name": {"body"}, "queryOnly": {"yes"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merged selected form = %#v, want %#v", got, want)
	}
}

func rrEdgeRunParse(t *testing.T, r *http.Request) (url.Values, filesMap, *bytes.Buffer, bool, error) {
	t.Helper()
	var form url.Values
	var files filesMap
	var body *bytes.Buffer
	var jsonMedia bool
	var err error
	rrEdgeRun(t, func(ctx context.Context) error {
		*r = *r.WithContext(ctx)
		form, files, body, jsonMedia, err = rrEdgeParse(t, r, nil)
		return ctx.Err()
	})
	return form, files, body, jsonMedia, err
}

func TestRequestResponseEdgeMultipartBranches(t *testing.T) {
	testWithLimits(t, 4096, 8, 128)
	payload := testMultipartBody(t, url.Values{"name": {"value"}},
		testUpload{field: "upload", filename: "edge.txt", body: []byte("upload")})
	mediaType := multipartFormData + "; boundary=" + testMultipartBoundary
	readFailure := errors.New("multipart read failed")
	maxBytes := &http.MaxBytesError{Limit: 4096}
	for _, tc := range []struct {
		name         string
		steps        []rrEdgeReadStep
		nilBody      bool
		wantTooLarge bool
		wantClient   bool
	}{
		{name: "nil body", nilBody: true, wantClient: true},
		{name: "read error", steps: []rrEdgeReadStep{{err: readFailure}}},
		{name: "unexpected EOF is client error", steps: []rrEdgeReadStep{{err: io.ErrUnexpectedEOF}}, wantClient: true},
		{name: "MaxBytes read error", steps: []rrEdgeReadStep{{err: maxBytes}}, wantTooLarge: true},
		{name: "error after complete body", steps: []rrEdgeReadStep{{data: payload, err: readFailure}}},
		{name: "unexpected EOF after complete body", steps: []rrEdgeReadStep{{data: payload, err: io.ErrUnexpectedEOF}}, wantClient: true},
		{name: "MaxBytes after complete body", steps: []rrEdgeReadStep{{data: payload, err: maxBytes}}, wantTooLarge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &rrEdgeReadCloser{steps: tc.steps}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Header.Set(contentType, mediaType)
			if tc.nilBody {
				r.Body = nil
			} else {
				r.Body = body
				r.ContentLength = int64(len(payload))
			}
			_, _, _, _, err := rrEdgeRunParse(t, r)
			switch {
			case tc.wantTooLarge:
				if !errors.Is(err, errRequestBodyTooLarge) {
					t.Fatalf("multipart error = %v, want errRequestBodyTooLarge", err)
				}
			case tc.wantClient:
				var client *requestClientError
				if !errors.As(err, &client) {
					t.Fatalf("multipart error = %T %v, want requestClientError", err, err)
				}
			default:
				var internal *requestInternalError
				if !errors.As(err, &internal) || !errors.Is(err, readFailure) {
					t.Fatalf("multipart error = %T %v, want internal read failure", err, err)
				}
			}
		})
	}

	t.Run("tracked MaxBytes masked by malformed header", func(t *testing.T) {
		const boundary = "rrEdgeBoundary"
		malformed := []byte("--" + boundary + "\r\nnot-a-header\r\n\r\n")
		body := &rrEdgeReadCloser{steps: []rrEdgeReadStep{{data: malformed, err: maxBytes}}}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = int64(len(malformed))
		r.Header.Set(contentType, multipartFormData+"; boundary="+boundary)
		_, _, _, _, err := rrEdgeRunParse(t, r)
		if !errors.Is(err, errRequestBodyTooLarge) {
			t.Fatalf("masked MaxBytes error = %T %v, want errRequestBodyTooLarge", err, err)
		}
	})

	t.Run("non positive multipart limits fall back", func(t *testing.T) {
		maxFileMemory.Store(0)
		maxUploadFileSize.Store(0)
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
		r.Header.Set(contentType, mediaType)
		form, files, _, _, err := rrEdgeRunParse(t, r)
		if err != nil || form.Get("name") != "value" || len(files["upload"]) != 1 {
			t.Fatalf("multipart fallback parse = (%#v, %#v, %v, query=%q, content-type=%q)", form, files, err, r.URL.RawQuery, r.Header.Get(contentType))
		}
	})

	t.Run("preparsed multipart is rejected", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set(contentType, mediaType)
		r.Form = make(url.Values)
		r.PostForm = make(url.Values)
		r.MultipartForm = &multipart.Form{Value: make(url.Values)}
		form, _, _, _, err := rrEdgeRunParse(t, r)
		var clientErr *requestClientError
		if !errors.As(err, &clientErr) || !strings.Contains(err.Error(), "pre-populated Request.MultipartForm") || form != nil {
			t.Fatalf("preparsed multipart = (%#v, %T %v), want explicit rejection", form, err, err)
		}
		if r.MultipartForm != nil {
			t.Fatal("rejected MultipartForm was not cleared")
		}
	})
}

func TestReleaseBodyBufferZeroesPooledContent(t *testing.T) {
	buf := bytes.NewBuffer(make([]byte, 0, 64))
	_, _ = buf.WriteString("secret-token")
	used := buf.Bytes()
	releaseBodyBuffer(buf)
	for i, current := range used {
		if current != 0 {
			t.Fatalf("pooled body byte %d = %d, want zeroed", i, current)
		}
	}
}

func TestRequestResponseEdgePoolAndCleanup(t *testing.T) {
	bodyBuffer := bytes.NewBuffer(make([]byte, 0, maxPooledBodyCapacity+1))
	bodyBuffer.WriteString("oversized body buffer")
	releaseBodyBuffer(bodyBuffer)
	if bodyBuffer.String() != "oversized body buffer" {
		t.Fatal("oversized body buffer was reset instead of discarded")
	}
	responseBuffer := bytes.NewBuffer(make([]byte, 0, maxPooledResponseCapacity+1))
	responseBuffer.WriteString("oversized response buffer")
	releaseResponseBuffer(responseBuffer)
	if responseBuffer.String() != "oversized response buffer" {
		t.Fatal("oversized response buffer was reset instead of discarded")
	}

	cleanupMultipart(&http.Request{})
	cleanupMultipart(&http.Request{MultipartForm: &multipart.Form{}})
	cleanupMultipart(nil)
	cleanupMultipart(&http.Request{MultipartForm: &multipart.Form{}})
}

func TestRequestResponseEdgeJSONKeyTable(t *testing.T) {
	keys := []string{"", "name", "Name", "alpha", "beta", "gamma", "世界", "quoted\"key"}
	for i := range 32 {
		keys = append(keys, fmt.Sprintf("key-%d", i))
	}
	if table := buildJSONKeyTable(keys[:jsonKeyLinearScanLimit]); table != nil {
		t.Fatalf("small JSON key table = %#v, want linear scan", table)
	}
	table := buildJSONKeyTable(keys)
	if len(table) != len(keys) {
		t.Fatalf("JSON key table size = %d, want %d", len(table), len(keys))
	}
	for i, key := range keys {
		if got := jsonKeyIndexTable(table, []byte(key)); got != i {
			t.Errorf("byte lookup for %q = %d, want %d", key, got, i)
		}
		if got := jsonKeyIndexTableString(table, key); got != i {
			t.Errorf("string lookup for %q = %d, want %d", key, got, i)
		}
	}
	for _, missing := range []string{"missing", "NAME", "key-32", "世界x"} {
		if got := jsonKeyIndexTable(table, []byte(missing)); got != -1 {
			t.Errorf("byte lookup for missing %q = %d, want -1", missing, got)
		}
		if got := jsonKeyIndexTableString(table, missing); got != -1 {
			t.Errorf("string lookup for missing %q = %d, want -1", missing, got)
		}
	}
	if jsonKeyIndexTable(nil, []byte("name")) != -1 || jsonKeyIndexTableString(nil, "name") != -1 {
		t.Fatal("nil JSON key table reported a match")
	}

	body := []byte(`{"name":"first","\u006eame":"last","Name":9,"\u004eame":10,"unknown":true}`)
	fields := make(map[string]json.RawMessage)
	if err := decodeJSONFieldsInto(body, keys, table, fields); err != nil {
		t.Fatalf("decode JSON fields through table: %v", err)
	}
	if string(fields["name"]) != `"last"` || string(fields["Name"]) != "10" || len(fields) != 2 {
		t.Fatalf("table-selected fields = %#v, want last escaped name and case-sensitive Name", fields)
	}
}

func TestDecodeJSONSequenceNilTarget(t *testing.T) {
	if _, err := decodeJSONSequence(nil, []json.RawMessage{json.RawMessage(`1`)}, false); err == nil {
		t.Fatal("decodeJSONSequence accepted a nil target")
	}
}

func TestDecodeJSONDuplicateBudget(t *testing.T) {
	keys := []string{"value"}
	atLimit := []byte(`{"value":0,` + strings.Repeat(`"value":0,`, maxJSONDuplicateValues-1) + `"value":0}`)
	overLimit := []byte(`{"value":0,` + strings.Repeat(`"value":0,`, maxJSONDuplicateValues) + `"value":0}`)

	fields := make(map[string]json.RawMessage)
	duplicates, err := decodeJSONFieldsIntoState(atLimit, keys, nil, fields)
	if err != nil || len(duplicates["value"]) != maxJSONDuplicateValues+1 {
		t.Fatalf("at-limit duplicates/error = (%d, %v), want (%d, nil)", len(duplicates["value"]), err, maxJSONDuplicateValues+1)
	}

	fields = make(map[string]json.RawMessage)
	_, err = decodeJSONFieldsIntoState(overLimit, keys, nil, fields)
	if !errors.Is(err, errJSONDuplicateLimit) {
		t.Fatalf("over-limit duplicate error = %v, want errJSONDuplicateLimit", err)
	}
}

func TestRequestResponseEdgeJSONDecodeAndScanners(t *testing.T) {
	fields, err := decodeJSONFields([]byte(`{"name":"first","name":"last","other":1}`), []string{"name"})
	if err != nil || string(fields["name"]) != `"last"` || len(fields) != 1 {
		t.Fatalf("decodeJSONFields = (%#v, %v), want last name", fields, err)
	}
	_, err = decodeJSONFields([]byte(`{`), []string{"name"})
	var syntaxErr *json.SyntaxError
	if err == nil || !errors.As(err, &syntaxErr) || !strings.Contains(err.Error(), "invalid JSON body") {
		t.Fatalf("invalid JSON error = %v, want wrapped syntax error", err)
	}
	fields, err = decodeJSONFieldsSet([]byte(`{}`), newRequestKeySet([]string{"name"}))
	if err != nil || fields == nil || len(fields) != 0 {
		t.Fatalf("empty object decode = (%#v, %v)", fields, err)
	}
	if _, err = decodeJSONFieldsSet([]byte(`null`), nil); !errors.Is(err, errMultipleRequire) {
		t.Fatalf("null decode error = %v, want errMultipleRequire", err)
	}
	if _, err = decodeJSONFieldsSet([]byte(`[]`), nil); err == nil {
		t.Fatal("array decode succeeded, want object error")
	}

	if got := skipJSONSpace(nil, 0); got != 0 {
		t.Fatalf("skipJSONSpace(nil) = %d, want 0", got)
	}
	if got := skipJSONSpace([]byte(" \t\r\n"), 2); got != 4 {
		t.Fatalf("skipJSONSpace(end) = %d, want 4", got)
	}
	for _, input := range []string{`{"a":1`, `[1,2`, `true`, `123`} {
		if got := skipJSONValueEnd([]byte(input), 0); got != len(input) {
			t.Fatalf("skipJSONValueEnd(%q) = %d, want %d", input, got, len(input))
		}
	}
	if got := scanJSONStringEnd([]byte(`"a\\\"b"`), 0); got != len(`"a\\\"b"`) {
		t.Fatalf("scanJSONStringEnd escaped string = %d, want %d", got, len(`"a\\\"b"`))
	}
	if got := jsonFirstNonSpace([]byte(" \n\t")); got != 0 {
		t.Fatalf("jsonFirstNonSpace(empty) = %d, want 0", got)
	}
	visits := 0
	stopped := visitJSONArray([]byte(`[1,2,3]`), func([]byte) bool {
		visits++
		return visits == 2
	})
	if !stopped || visits != 2 {
		t.Fatalf("visitJSONArray early stop = (%v, %d), want (true, 2)", stopped, visits)
	}
}

type rrEdgeJSONItem struct {
	Value int `json:"value"`
}

type rrEdgeJSONExact struct {
	Value int `json:"value"`
}

type rrEdgeJSONCustom struct {
	Seen map[string]json.RawMessage
}

func (v *rrEdgeJSONCustom) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &v.Seen)
}

type rrEdgeEndlessPointer *rrEdgeEndlessPointer

func TestRequestResponseEdgeFilterExactJSONValue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		typ   reflect.Type
		want  string
	}{
		{name: "struct wrong case and duplicates", input: ` {"Value":99,"value":1,"value":2,"other":3} `, typ: reflect.TypeFor[rrEdgeJSONItem](), want: `{"value":1,"value":2}`},
		{name: "struct non object", input: `[{"value":1}]`, typ: reflect.TypeFor[rrEdgeJSONItem](), want: `[{"value":1}]`},
		{name: "map nested structs", input: `{"a":{"Value":9,"value":1},"b":{"value":2}}`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), want: `{"a":{"value":1},"b":{"value":2}}`},
		{name: "map non object", input: `[]`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), want: `[]`},
		{name: "slice nested structs", input: `[{"Value":9,"value":1},null,{"value":2}]`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), want: `[{"value":1},null,{"value":2}]`},
		{name: "array nested structs", input: `[{"value":1},{"Value":9,"value":2}]`, typ: reflect.TypeFor[[2]rrEdgeJSONItem](), want: `[{"value":1},{"value":2}]`},
		{name: "slice non array", input: `{}`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), want: `{}`},
		{name: "byte slice unchanged", input: `"YQ=="`, typ: reflect.TypeFor[[]byte](), want: `"YQ=="`},
		{name: "scalar unchanged", input: `42`, typ: reflect.TypeFor[int](), want: `42`},
		{name: "custom decoder unchanged", input: `{"Value":7}`, typ: reflect.TypeFor[rrEdgeJSONCustom](), want: `{"Value":7}`},
		{name: "pointer depth fallback", input: `{"value":1}`, typ: reflect.TypeFor[rrEdgeEndlessPointer](), want: `{"value":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(filterExactJSONValue([]byte(tc.input), tc.typ)); got != tc.want {
				t.Fatalf("filterExactJSONValue = %s, want %s", got, tc.want)
			}
		})
	}

	value, err := decodeJSONExactStruct(reflect.TypeFor[rrEdgeJSONExact](), []byte(`{"value":2,"Value":9}`))
	if err != nil || value.Interface().(rrEdgeJSONExact).Value != 2 {
		t.Fatalf("exact struct decode = (%v, %v), want value 2", value, err)
	}
	sliceValue, err := decodeJSONExactStruct(reflect.TypeFor[[]rrEdgeJSONItem](), []byte(`[{"Value":9}]`))
	if err != nil {
		t.Fatalf("exact slice decode: %v", err)
	}
	if got := sliceValue.Interface().([]rrEdgeJSONItem)[0].Value; got != 0 {
		t.Fatalf("top-level slice bound wrong-case field: got %d, want 0", got)
	}
	mapValue, err := decodeJSONExactStruct(reflect.TypeFor[map[string]rrEdgeJSONItem](), []byte(`{"item":{"Value":9}}`))
	if err != nil {
		t.Fatalf("exact map decode: %v", err)
	}
	if got := mapValue.Interface().(map[string]rrEdgeJSONItem)["item"].Value; got != 0 {
		t.Fatalf("top-level map bound wrong-case field: got %d, want 0", got)
	}
	_, err = decodeJSONExactStruct(reflect.TypeFor[rrEdgeJSONExact](), []byte(`{"value":"bad","value":2}`))
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) {
		t.Fatalf("duplicate field decode error = %v, want earlier duplicate type error", err)
	}
	custom, err := decodeJSONExactStruct(reflect.TypeFor[rrEdgeJSONCustom](), []byte(`{"Value":7}`))
	if err != nil || custom.Interface().(rrEdgeJSONCustom).Seen["Value"] == nil {
		t.Fatalf("custom decoder = (%v, %v), want original member name", custom, err)
	}
	if _, err = decodeJSONExactStruct(nil, []byte(`{}`)); err == nil {
		t.Fatal("nil exact JSON target succeeded")
	}
	if _, err = decodeJSONExactStruct(reflect.TypeFor[rrEdgeJSONExact](), []byte(`{`)); err == nil {
		t.Fatal("invalid exact JSON succeeded")
	}
	if _, err = decodeJSON(nil, []byte(`{}`)); err == nil {
		t.Fatal("nil JSON target succeeded")
	}
	if _, err = decodeJSON(reflect.TypeFor[int](), []byte(`"bad"`)); err == nil {
		t.Fatal("invalid JSON value succeeded")
	}

	for _, tc := range []struct {
		input string
		typ   reflect.Type
		want  bool
	}{
		{input: `null`, typ: reflect.TypeFor[rrEdgeJSONItem]()},
		{input: `[]`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem]()},
		{input: `{}`, typ: reflect.TypeFor[[]rrEdgeJSONItem]()},
		{input: `"YQ=="`, typ: reflect.TypeFor[[]byte]()},
		{input: `{"a":{"Value":1}}`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), want: true},
		{input: `[{"Value":1}]`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), want: true},
		{input: `{"Value":1}`, typ: reflect.TypeFor[rrEdgeEndlessPointer]()},
	} {
		if got := jsonNeedsExactFilter([]byte(tc.input), tc.typ); got != tc.want {
			t.Fatalf("jsonNeedsExactFilter(%s, %s) = %v, want %v", tc.input, tc.typ, got, tc.want)
		}
	}
}

func TestJSONExactValidationMatchesStandardLibrary(t *testing.T) {
	itemType := reflect.TypeFor[rrEdgeJSONItem]()
	deepArray := strings.Repeat("[", maxJSONNestingDepth+1) + "0" + strings.Repeat("]", maxJSONNestingDepth+1)
	deepObject := strings.Repeat(`{"a":`, maxJSONNestingDepth+1) + "0" + strings.Repeat("}", maxJSONNestingDepth+1)
	for _, tc := range []struct {
		name      string
		input     string
		typ       reflect.Type
		wantValid bool
		wantNeeds bool
	}{
		{name: "empty", input: ``},
		{name: "whitespace", input: " \n\t"},
		{name: "exact object", input: `{"value":1}`, typ: itemType, wantValid: true},
		{name: "wrong case stops early", input: `{"Value":1}`, typ: itemType, wantNeeds: true},
		{name: "escaped exact key", input: `{"\u0076alue":1}`, typ: itemType, wantValid: true},
		{name: "escaped wrong case", input: `{"\u0056alue":1}`, typ: itemType, wantNeeds: true},
		{name: "struct shape mismatch", input: `[]`, typ: itemType, wantValid: true},
		{name: "map shape mismatch", input: `[]`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), wantValid: true},
		{name: "slice shape mismatch", input: `{}`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), wantValid: true},
		{name: "byte slice", input: `"YQ=="`, typ: reflect.TypeFor[[]byte](), wantValid: true},
		{name: "custom decoder", input: `{"Value":1}`, typ: reflect.TypeFor[rrEdgeJSONCustom](), wantValid: true},
		{name: "pointer depth fallback", input: `{"value":1}`, typ: reflect.TypeFor[rrEdgeEndlessPointer](), wantValid: true},
		{name: "typed map exact", input: `{"a":{"value":1}}`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), wantValid: true},
		{name: "typed map nested change", input: `{"a":{"Value":1}}`, typ: reflect.TypeFor[map[string]rrEdgeJSONItem](), wantNeeds: true},
		{name: "typed slice exact", input: `[{"value":1}]`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), wantValid: true},
		{name: "typed slice nested change", input: `[{"Value":1}]`, typ: reflect.TypeFor[[]rrEdgeJSONItem](), wantNeeds: true},
		{name: "raw object", input: `{"a":[true,false,null,-1.2e+3,"x"]}`, wantValid: true},
		{name: "raw empty array", input: `[]`, wantValid: true},
		{name: "raw string escapes", input: `"\"\\\/\b\f\n\r\t\u0041"`, wantValid: true},
		{name: "raw true", input: `true`, wantValid: true},
		{name: "raw false", input: `false`, wantValid: true},
		{name: "raw null", input: `null`, wantValid: true},
		{name: "raw zero", input: `0`, wantValid: true},
		{name: "raw negative", input: `-0`, wantValid: true},
		{name: "raw integer", input: `123`, wantValid: true},
		{name: "raw fraction", input: `-12.5`, wantValid: true},
		{name: "raw exponent", input: `1e2`, wantValid: true},
		{name: "raw signed exponent", input: `1E-2`, wantValid: true},
		{name: "raw positive exponent", input: `1.2e+3`, wantValid: true},
		{name: "open object", input: `{`},
		{name: "unquoted key", input: `{value:1}`, typ: itemType},
		{name: "missing colon", input: `{"value" 1}`, typ: itemType},
		{name: "missing value", input: `{"value":}`, typ: itemType},
		{name: "trailing object comma", input: `{"value":1,}`, typ: itemType},
		{name: "missing object comma", input: `{"value":1 "other":2}`, typ: itemType},
		{name: "unterminated object", input: `{"value":1`, typ: itemType},
		{name: "trailing data", input: `{}x`},
		{name: "unknown malformed value", input: `{"other":}`, typ: itemType, wantNeeds: true},
		{name: "open array", input: `[`},
		{name: "missing array value", input: `[,1]`},
		{name: "trailing array comma", input: `[1,]`},
		{name: "missing array comma", input: `[1 2]`},
		{name: "unterminated array", input: `[1`},
		{name: "mismatched array close", input: `[1}`},
		{name: "unterminated string", input: `"abc`},
		{name: "dangling escape", input: `"abc\`},
		{name: "invalid escape", input: `"\x"`},
		{name: "short unicode escape", input: `"\u12"`},
		{name: "invalid unicode escape", input: `"\u12xz"`},
		{name: "control character", input: "\"a\nb\""},
		{name: "short literal", input: `tru`},
		{name: "wrong literal", input: `trux`},
		{name: "negative only", input: `-`},
		{name: "leading zero", input: `01`},
		{name: "missing fraction digits", input: `1.`},
		{name: "missing exponent", input: `1e`},
		{name: "missing exponent digits", input: `1e+`},
		{name: "positive sign", input: `+1`},
		{name: "leading decimal point", input: `.1`},
		{name: "array nesting limit", input: deepArray},
		{name: "object nesting limit", input: deepObject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.input)
			valid, needsFilter := jsonValidAndNeedsExactFilter(data, tc.typ)
			if valid != tc.wantValid || needsFilter != tc.wantNeeds {
				t.Fatalf("scan = (%v, %v), want (%v, %v)", valid, needsFilter, tc.wantValid, tc.wantNeeds)
			}
			standardValid := json.Valid(data)
			if valid && !standardValid {
				t.Fatalf("scanner accepted invalid JSON: %q", data)
			}
			if standardValid {
				standardNeeds := jsonNeedsExactFilter(data, tc.typ)
				if needsFilter != standardNeeds {
					t.Fatalf("needs filter = %v, standard detector = %v", needsFilter, standardNeeds)
				}
				if !needsFilter && !valid {
					t.Fatalf("scanner rejected valid JSON: %q", data)
				}
			}
		})
	}

	_, err := decodeJSONExactStruct(itemType, []byte(`{"other":}`))
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("malformed filtered JSON error = %v, want *json.SyntaxError", err)
	}
}

type rrEdgeRecursiveForm struct {
	Next  *rrEdgeRecursiveForm `json:"next"`
	Value string               `json:"value"`
}

type rrEdgeCountForm struct {
	Count int `json:"count"`
}

func TestRequestResponseEdgeFormAllocationLimit(t *testing.T) {
	state := formBindState{allocations: maxFormPointerExpansion}
	_, err := bindStructFieldsState(reflect.TypeFor[rrEdgeCountForm](),
		structFieldsOf(reflect.TypeFor[rrEdgeCountForm]()), &nameSources{}, &state)
	if err == nil || !strings.Contains(err.Error(), "form pointer expansion") {
		t.Fatalf("allocation limit error = %v, want form pointer expansion rejection", err)
	}
	_, err = bindFormParameterState(reflect.TypeFor[*rrEdgeCountForm](), "count",
		&nameSources{form: url.Values{"count": {"1"}}}, &state)
	if err == nil || !strings.Contains(err.Error(), "form pointer expansion") {
		t.Fatalf("pointer allocation limit error = %v, want form pointer expansion rejection", err)
	}
}

func TestInternalPoolReleaseBounds(t *testing.T) {
	releaseJSONFields(nil)
	fields := acquireJSONFields(maxPooledJSONFieldKeys + 1)
	releaseJSONFields(fields)

	buffer := make([]byte, 0, maxPooledPathBytes+1)
	pathPool := &buffer
	releasePathBytes(pathPool, buffer)
}

func TestRequestResponseEdgeBindFormParameterIntoBranches(t *testing.T) {
	t.Run("file header", func(t *testing.T) {
		header := &multipart.FileHeader{Filename: "a.txt"}
		dst := reflect.New(reflect.TypeFor[multipart.FileHeader]()).Elem()
		err := bindFormParameterInto(dst, "file", &nameSources{
			files: filesMap{"file": {header}},
		}, 0, &formBindState{})
		if err != nil || dst.Interface().(multipart.FileHeader).Filename != "a.txt" {
			t.Fatalf("bound file header = (%#v, %v)", dst.Interface(), err)
		}
	})

	t.Run("returning text pointer depth", func(t *testing.T) {
		_, err := bindTextValueDepth(reflect.TypeFor[*int](), []string{"1"}, maxTypePointerDepth)
		if err == nil || !strings.Contains(err.Error(), "recursive pointer type") {
			t.Fatalf("text pointer depth error = %v", err)
		}
	})

	t.Run("empty pointer setter", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[*int]()).Elem()
		dst.Set(reflect.New(reflect.TypeFor[int]()))
		if err := setTextValue(dst, nil); err != nil || !dst.IsNil() {
			t.Fatalf("empty pointer setter = (%v, %v), want nil", dst, err)
		}
	})

	t.Run("pointer depth", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[*int]()).Elem()
		err := bindFormParameterInto(dst, "value", &nameSources{}, maxTypePointerDepth,
			&formBindState{})
		if err == nil || !strings.Contains(err.Error(), "recursive pointer type") {
			t.Fatalf("pointer depth error = %v", err)
		}
	})

	t.Run("recursive cycle", func(t *testing.T) {
		typ := reflect.TypeFor[rrEdgeRecursiveForm]()
		state := &formBindState{}
		if err := state.push(typ); err != nil {
			t.Fatal(err)
		}
		dst := reflect.New(reflect.TypeFor[*rrEdgeRecursiveForm]()).Elem()
		if err := bindFormParameterInto(dst, "next", &nameSources{}, 0, state); err != nil ||
			!dst.IsNil() {
			t.Fatalf("recursive cycle = (%v, %v), want nil", dst, err)
		}
	})

	t.Run("returning binder recursive cycle", func(t *testing.T) {
		typ := reflect.TypeFor[rrEdgeRecursiveForm]()
		state := &formBindState{}
		if err := state.push(typ); err != nil {
			t.Fatal(err)
		}
		value, err := bindFormParameterState(reflect.TypeFor[*rrEdgeRecursiveForm](), "next",
			&nameSources{}, state)
		if err != nil || !value.IsNil() {
			t.Fatalf("returning binder cycle = (%v, %v), want nil", value, err)
		}
	})

	t.Run("recursive leaf probe error", func(t *testing.T) {
		state := &formBindState{size: maxTypePointerDepth}
		dst := reflect.New(reflect.TypeFor[*rrEdgeRecursiveForm]()).Elem()
		err := bindFormParameterInto(dst, "next", &nameSources{}, 0, state)
		if err == nil || !strings.Contains(err.Error(), "struct nesting exceeds") {
			t.Fatalf("leaf probe error = %v", err)
		}
	})

	t.Run("recursive without leaf", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[*rrEdgeRecursiveForm]()).Elem()
		if err := bindFormParameterInto(dst, "next", &nameSources{}, 0,
			&formBindState{}); err != nil || !dst.IsNil() {
			t.Fatalf("missing recursive leaf = (%v, %v), want nil", dst, err)
		}
	})

	t.Run("missing scalar pointer", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[*int]()).Elem()
		if err := bindFormParameterInto(dst, "value", &nameSources{}, 0,
			&formBindState{}); err != nil || !dst.IsNil() {
			t.Fatalf("missing scalar pointer = (%v, %v), want nil", dst, err)
		}
	})

	t.Run("pointer allocation limit", func(t *testing.T) {
		state := &formBindState{allocations: maxFormPointerExpansion}
		dst := reflect.New(reflect.TypeFor[*rrEdgeCountForm]()).Elem()
		err := bindFormParameterInto(dst, "count", &nameSources{
			form: url.Values{"count": {"1"}},
		}, 0, state)
		if err == nil || !strings.Contains(err.Error(), "form pointer expansion") {
			t.Fatalf("pointer allocation error = %v", err)
		}
	})

	t.Run("array length", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[[2]int]()).Elem()
		err := bindFormParameterInto(dst, "pair", &nameSources{
			form: url.Values{"pair": {"1"}},
		}, 0, &formBindState{})
		if err == nil || !strings.Contains(err.Error(), "array requires 2 values") {
			t.Fatalf("array length error = %v", err)
		}
	})

	t.Run("slice element", func(t *testing.T) {
		dst := reflect.New(reflect.TypeFor[[]bool]()).Elem()
		err := bindFormParameterInto(dst, "flags", &nameSources{
			form: url.Values{"flags": {"bad"}},
		}, 0, &formBindState{})
		if err == nil || !strings.Contains(err.Error(), "slice index 0") {
			t.Fatalf("slice element error = %v", err)
		}
	})
}

func TestRequestResponseEdgeFormBindingDepthAndRecursion(t *testing.T) {
	var state formBindState
	first := reflect.TypeFor[int]()
	if state.contains(first) {
		t.Fatal("empty form state contains a type")
	}
	for range maxTypePointerDepth {
		if err := state.push(first); err != nil {
			t.Fatalf("push within limit: %v", err)
		}
	}
	if !state.contains(first) {
		t.Fatal("form state does not contain the pushed type")
	}
	if err := state.push(first); err == nil || !strings.Contains(err.Error(), "struct nesting exceeds") {
		t.Fatalf("overflow push error = %v", err)
	}
	state.pop()
	if state.size != maxTypePointerDepth-1 {
		t.Fatalf("state size after pop = %d", state.size)
	}

	deep := reflect.TypeFor[int]()
	for range maxTypePointerDepth + 1 {
		deep = reflect.PointerTo(deep)
	}
	src := &nameSources{path: testPathValues(map[string]string{"value": "1"})}
	if _, err := bindFormParameter(deep, "value", src); err == nil || !strings.Contains(err.Error(), "recursive pointer type") {
		t.Fatalf("deep pointer bind error = %v", err)
	}

	recursive := reflect.TypeFor[rrEdgeRecursiveForm]()
	missing, err := bindFormParameter(reflect.TypeFor[*rrEdgeRecursiveForm](), "next", &nameSources{})
	if err != nil || !missing.IsNil() {
		t.Fatalf("missing recursive pointer = (%v, %v), want nil", missing, err)
	}
	src = &nameSources{form: url.Values{"next": {"present"}, "value": {"bound"}}}
	bound, err := bindFormParameter(recursive, "root", src)
	if err != nil {
		t.Fatalf("bind recursive form: %v", err)
	}
	got := bound.Interface().(rrEdgeRecursiveForm)
	if got.Next != nil || got.Value != "bound" {
		t.Fatalf("recursive form = %#v, want nil Next and bound Value", got)
	}

	var active formBindState
	if err := active.push(recursive); err != nil {
		t.Fatalf("push recursive type: %v", err)
	}
	zero, err := bindStructFieldsState(recursive, structFieldsOf(recursive), &nameSources{}, &active)
	if err != nil || !zero.IsZero() || active.size != 1 {
		t.Fatalf("active recursion guard = (%v, %v, size=%d)", zero, err, active.size)
	}
	active.pop()

	var full formBindState
	full.size = len(full.active)
	if _, err := bindStructFieldsState(reflect.TypeFor[rrEdgeCountForm](), structFieldsOf(reflect.TypeFor[rrEdgeCountForm]()), &nameSources{}, &full); err == nil {
		t.Fatal("over-nested struct binding succeeded")
	}
	if _, err := bindStruct(reflect.TypeFor[rrEdgeCountForm](), &nameSources{path: testPathValues(map[string]string{"count": "bad"})}); err == nil || !strings.Contains(err.Error(), `path field "count"`) {
		t.Fatalf("path field error = %v", err)
	}
	if _, err := bindStruct(reflect.TypeFor[rrEdgeCountForm](), &nameSources{form: url.Values{"count": {"bad"}}}); err == nil || !strings.Contains(err.Error(), `field "count"`) {
		t.Fatalf("form field error = %v", err)
	}
}

func TestRequestResponseEdgeParamNamesAndSourcePresence(t *testing.T) {
	if got := paramNameAt([]string{"first"}, 0); got != "first" {
		t.Fatalf("paramNameAt present = %q", got)
	}
	if got := paramNameAt([]string{"first"}, 1); got != empty {
		t.Fatalf("paramNameAt missing = %q, want empty", got)
	}
	if got := paramNameAt(nil, 3); got != empty {
		t.Fatalf("paramNameAt nil fallback = %q, want empty", got)
	}
	for _, tc := range []struct {
		name string
		src  nameSources
		want bool
	}{
		{name: "path", src: nameSources{path: testPathValues(map[string]string{"key": ""})}, want: true},
		{name: "form", src: nameSources{form: url.Values{"key": nil}}, want: true},
		{name: "files", src: nameSources{files: filesMap{"key": nil}}, want: true},
		{name: "missing", src: nameSources{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.src.has("key"); got != tc.want {
				t.Fatalf("nameSources.has = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRequestResponseEdgeContextPendingAndSSE(t *testing.T) {
	t.Run("flush commits a staged response immediately", func(t *testing.T) {
		sink := &rrEdgeFlushWriter{rrEdgeWriter: rrEdgeNewWriter()}
		rw := &pooledResponseWriter{w: sink}
		rw.WriteHeader(http.StatusAccepted)
		rrEdgeRun(t, func(ctx context.Context) error { return rw.FlushError() })
		_, statuses, _, _ := sink.snapshot()
		flushes, _ := sink.flushSnapshot()
		if !rw.flushed() || !reflect.DeepEqual(statuses, []int{http.StatusAccepted}) || flushes != 1 {
			t.Fatalf("flushed response = (flushed=%v, statuses=%v, flushes=%d)", rw.flushed(), statuses, flushes)
		}
	})

	t.Run("HEAD SSE only commits headers", func(t *testing.T) {
		called := false
		e := requestTestEngine(t, http.MethodGet, "/events", func(SSEWriter) { called = true }, []string{"stream"})
		sink := rrEdgeNewWriter()
		r := httptest.NewRequest(http.MethodHead, "/events", nil)
		rrEdgeRun(t, func(ctx context.Context) error {
			e.ServeHTTP(sink, r.WithContext(ctx))
			return ctx.Err()
		})
		header, statuses, body, _ := sink.snapshot()
		if called || !reflect.DeepEqual(statuses, []int{http.StatusOK}) || body != "" {
			t.Fatalf("HEAD SSE response = (called=%v, statuses=%v, body=%q)", called, statuses, body)
		}
		if header.Get(contentType) != sseContentType || header.Get("Cache-Control") != sseCacheControl {
			t.Fatalf("HEAD SSE headers = %v", header)
		}
	})

	t.Run("SSE startup error after flush does not rewrite", func(t *testing.T) {
		flushErr := errors.New("injected SSE flush failure")
		logger := &rrEdgeLogger{}
		called := false
		e := requestTestEngine(t, http.MethodGet, "/events", func(SSEWriter) { called = true }, []string{"stream"})
		logTestStoreLogger(e, logger)
		sink := &rrEdgeFlushWriter{rrEdgeWriter: rrEdgeNewWriter(), flushErr: flushErr}
		r := httptest.NewRequest(http.MethodGet, "/events", nil)
		rrEdgeRun(t, func(ctx context.Context) error {
			e.ServeHTTP(sink, r.WithContext(ctx))
			return ctx.Err()
		})
		_, statuses, body, _ := sink.snapshot()
		flushes, deadlines := sink.flushSnapshot()
		if called || !reflect.DeepEqual(statuses, []int{http.StatusOK}) || body != "" || flushes != 1 || deadlines != 1 {
			t.Fatalf("failed SSE startup = (called=%v, statuses=%v, body=%q, flushes=%d, deadlines=%d)", called, statuses, body, flushes, deadlines)
		}
		entries := logger.snapshot()
		if len(entries) != 1 || entries[0].message != "SSE startup failed" || !errors.Is(entries[0].kv[1].(error), flushErr) {
			t.Fatalf("SSE startup logs = %#v", entries)
		}
	})
}

func TestRequestResponseEdgeWriteRequestError(t *testing.T) {
	client := &requestClientError{err: errors.New("bad input")}
	internal := &requestInternalError{err: errors.New("private I/O detail")}
	for _, tc := range []struct {
		name      string
		err       error
		nilLogger bool
		status    int
		body      string
		wantLogs  int
	}{
		{name: "body sentinel", err: errRequestBodyTooLarge, status: http.StatusRequestEntityTooLarge, body: "Request Entity Too Large"},
		{name: "MaxBytes", err: &http.MaxBytesError{Limit: 10}, status: http.StatusRequestEntityTooLarge, body: "Request Entity Too Large"},
		{name: "client", err: client, status: http.StatusBadRequest, body: "bad input"},
		{name: "internal logger", err: internal, status: http.StatusInternalServerError, body: "Internal Server Error", wantLogs: 1},
		{name: "nil logger", err: internal, nilLogger: true, status: http.StatusInternalServerError, body: "Internal Server Error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provided := &rrEdgeLogger{}
			var logger Logger = provided
			if tc.nilLogger {
				logger = nil
			}
			halt := rrEdgeAbort(t, func() { writeRequestError(tc.err, logger) })
			if halt.status != tc.status || halt.body != tc.body {
				t.Fatalf("writeRequestError abort = (%d, %q), want (%d, %q)", halt.status, halt.body, tc.status, tc.body)
			}
			if got := len(provided.snapshot()); got != tc.wantLogs {
				t.Fatalf("provided logger entries = %d, want %d", got, tc.wantLogs)
			}
		})
	}
}

func TestRequestResponseEdgeWriteRequestErrorLoggerFatal(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	fatalCalls := logTestCaptureFatal(t)
	var recovered any
	logTestCaptureStderr(t, func() {
		recovered = logTestPanicValue(func() {
			writeRequestError(&requestInternalError{err: errors.New("private I/O detail")}, decorateLogger(&logTestPanicLogger{}))
		})
	})
	if recovered == nil {
		t.Fatal("request error did not abort after the Logger fatal hook returned")
	}
	logTestRequireFatal(t, fatalCalls)
}

func TestRequestResponseEdgeResponseWriterCapabilities(t *testing.T) {
	t.Run("nil hijack connection is not tracked", func(t *testing.T) {
		registry := newHijackRegistry()
		conn, ok := registry.track(nil)
		if conn != nil || ok || len(registry.connections) != 0 {
			t.Fatalf("track(nil) = (%v, %v), registry size=%d", conn, ok, len(registry.connections))
		}
	})

	t.Run("flush preserves the staged status and returns the underlying error", func(t *testing.T) {
		flushErr := errors.New("flush failed")
		sink := &rrEdgeFlushWriter{rrEdgeWriter: rrEdgeNewWriter(), flushErr: flushErr}
		rw := &pooledResponseWriter{w: sink}
		rw.WriteHeader(http.StatusCreated)
		rrEdgeRun(t, func(ctx context.Context) error {
			if err := rw.FlushError(); !errors.Is(err, flushErr) {
				return fmt.Errorf("FlushError() = %v, want %v", err, flushErr)
			}
			return nil
		})
		_, statuses, _, _ := sink.snapshot()
		flushes, _ := sink.flushSnapshot()
		if !rw.flushed() || !reflect.DeepEqual(statuses, []int{http.StatusCreated}) || flushes != 1 {
			t.Fatalf("flushed state = (flushed=%v, statuses=%v, flushes=%d)", rw.flushed(), statuses, flushes)
		}
	})

	t.Run("unsupported flush and nil unwrap", func(t *testing.T) {
		sink := rrEdgeNewWriter()
		rw := &pooledResponseWriter{w: sink}
		var err error
		rrEdgeRun(t, func(ctx context.Context) error { err = rw.FlushError(); return nil })
		if !errors.Is(err, http.ErrNotSupported) || rw.flushedStatus {
			t.Fatalf("unsupported FlushError = %v, flushedStatus=%v", err, rw.flushedStatus)
		}
		if supportsFlush(nil) || supportsFlush(&rrEdgeUnwrapWriter{}) {
			t.Fatal("nil unwrap chain reported flush support")
		}
		stream := &rrEdgeFlushWriter{rrEdgeWriter: rrEdgeNewWriter()}
		if !supportsFlush(&rrEdgeUnwrapWriter{ResponseWriter: stream}) {
			t.Fatal("wrapped flush capability was not found")
		}
	})

	t.Run("hijack error success and repeat", func(t *testing.T) {
		unsupported := &pooledResponseWriter{w: rrEdgeNewWriter()}
		var conn net.Conn
		var buffered *bufio.ReadWriter
		var err error
		rrEdgeRun(t, func(ctx context.Context) error { conn, buffered, err = unsupported.Hijack(); return nil })
		if !errors.Is(err, http.ErrNotSupported) || conn != nil || buffered != nil || unsupported.hijacked() {
			t.Fatalf("unsupported Hijack = (%v, %v, %v, %v)", conn, buffered, err, unsupported.hijacked())
		}
		hijackErr := errors.New("hijack failed")
		failed := &pooledResponseWriter{w: &rrEdgeHijackWriter{rrEdgeWriter: rrEdgeNewWriter(), err: hijackErr}}
		rrEdgeRun(t, func(ctx context.Context) error { _, _, err = failed.Hijack(); return nil })
		if !errors.Is(err, hijackErr) || failed.hijacked() {
			t.Fatalf("failed Hijack = (%v, %v)", err, failed.hijacked())
		}
		succeeded := &pooledResponseWriter{w: &rrEdgeHijackWriter{rrEdgeWriter: rrEdgeNewWriter()}}
		rrEdgeRun(t, func(ctx context.Context) error { conn, buffered, err = succeeded.Hijack(); return err })
		if err != nil || conn != nil || buffered != nil || !succeeded.hijacked() {
			t.Fatalf("successful Hijack = (%v, %v, %v, %v)", conn, buffered, err, succeeded.hijacked())
		}
		rrEdgeRun(t, func(ctx context.Context) error { _, _, err = succeeded.Hijack(); return nil })
		if !errors.Is(err, http.ErrHijacked) {
			t.Fatalf("repeated Hijack error = %v", err)
		}
		rrEdgeRun(t, func(ctx context.Context) error { _, err = succeeded.Write([]byte("no")); return nil })
		if !errors.Is(err, http.ErrHijacked) {
			t.Fatalf("Write after Hijack error = %v", err)
		}
	})
}

type rrEdgePanicError struct{}

func (rrEdgePanicError) Error() string { panic("error method panic") }

func TestRequestResponseEdgeErrorWritebackPriorState(t *testing.T) {
	body, mediaType := errorWriteback(rrEdgePanicError{})
	if string(body) != string(typeRecognitionError) || mediaType != textPlainCharset {
		t.Fatalf("panicking error writeback = (%q, %q)", body, mediaType)
	}

	e := newEngine()
	defer e.cancelStreams()
	sink := rrEdgeNewWriter()
	rw := &pooledResponseWriter{w: sink}
	rw.WriteHeader(http.StatusAccepted)
	rw.Header().Set(contentType, "application/x-prior")
	rrEdgeRun(t, func(ctx context.Context) error {
		e.writeResponseAbort(rw, responseAbort{status: http.StatusForbidden, body: "must not replace"})
		return nil
	})
	header, statuses, responseBody, _ := sink.snapshot()
	if !reflect.DeepEqual(statuses, []int{http.StatusAccepted}) || responseBody != "" || header.Get(contentType) != "application/x-prior" {
		t.Fatalf("prior response changed = (statuses=%v, body=%q, header=%v)", statuses, responseBody, header)
	}

	for _, tc := range []struct {
		name    string
		prepare func(*pooledResponseWriter)
	}{
		{name: "flushed", prepare: func(rw *pooledResponseWriter) { rw.WriteHeader(http.StatusAccepted); rw.writeHeader() }},
		{name: "written", prepare: func(rw *pooledResponseWriter) { _, _ = rw.Write([]byte("committed")) }},
		{name: "hijacked", prepare: func(rw *pooledResponseWriter) { rw.hijackedStatus = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := rrEdgeNewWriter()
			rw := &pooledResponseWriter{w: sink}
			tc.prepare(rw)
			_, beforeStatuses, beforeBody, _ := sink.snapshot()
			rrEdgeRun(t, func(ctx context.Context) error {
				e.writeResponseAbort(rw, responseAbort{status: http.StatusForbidden, body: "ignored"})
				return nil
			})
			_, afterStatuses, afterBody, _ := sink.snapshot()
			if !reflect.DeepEqual(afterStatuses, beforeStatuses) || afterBody != beforeBody {
				t.Fatalf("committed response changed: before=(%v, %q), after=(%v, %q)", beforeStatuses, beforeBody, afterStatuses, afterBody)
			}
		})
	}
}

const requestTestBenchQueryPayload = "id=42&name=alice&active=true&tags=go&tags=http&pair=1&pair=2&raw=hello" +
	"&noise0=0&noise1=1&noise2=2&noise3=3&noise4=4&noise5=5&noise6=6&noise7=7&noise8=8&noise9=9" +
	"&extra0=a&extra1=b&extra2=c&extra3=d&extra4=e&extra5=f&extra6=g&extra7=h&extra8=i&extra9=j"

// requestTestBenchBody reuses one reader so fixture setup stays outside measured allocations.
type requestTestBenchBody struct {
	*bytes.Reader
}

// Close implements io.Closer without releasing the reusable reader.
func (b *requestTestBenchBody) Close() error { return nil }

// requestTestBenchResetBody restores the reusable request body between iterations.
func requestTestBenchResetBody(r *http.Request, payload []byte, body *requestTestBenchBody) {
	body.Reset(payload)
	r.Body = body
	r.Form = nil
	r.PostForm = nil
	r.MultipartForm = nil
}

// BenchmarkFrameworkFormMergeInPlace measures only the framework's query/body merge.
func BenchmarkFrameworkFormMergeInPlace(b *testing.B) {
	body := url.Values{
		"name": {"body"}, "bodyOnly": {"yes"}, "tag": {"a", "b"},
	}
	query := url.Values{"queryOnly": {"yes"}}
	var sink url.Values
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		delete(body, "queryOnly")
		sink = mergeSelectedFormInPlace(query, body)
	}
	b.StopTimer()
	if sink.Get("name") != "body" || sink.Get("queryOnly") != "yes" {
		b.Fatalf("unexpected merged form: %#v", sink)
	}
}

// BenchmarkFrameworkFormSelectiveBody measures direct selective parsing of
// caller-owned bytes, including the one copy required for retained plain values.
func BenchmarkFrameworkFormSelectiveBody(b *testing.B) {
	payload := []byte(bindTestBenchFormPayload + strings.Repeat("&noise=ignored", 64))
	keys := newRequestKeySet([]string{"id", "name", "active", "tags", "pair", "raw"})
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		form, err := formValuesForSet(payload, keys)
		if err != nil || form.urlValues().Get("id") != "42" || len(form.values) != len(keys) {
			releasePooledForm(form)
			b.Fatalf("unexpected selected form: (%#v, %v)", form, err)
		}
		releasePooledForm(form)
	}
}

// BenchmarkFrameworkQuerySelection measures only the framework's selective query parser.
func BenchmarkFrameworkQuerySelection(b *testing.B) {
	r := &http.Request{URL: &url.URL{RawQuery: requestTestBenchQueryPayload}}
	keys := newRequestKeySet([]string{"id", "name"})
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		form := acquirePooledForm(len(keys))
		if err := form.parseQuery(r, keys); err != nil {
			releasePooledForm(form)
			b.Fatalf("select query: %v", err)
		}
		if form.values.Get("id") != "42" || len(form.values) != len(keys) {
			releasePooledForm(form)
			b.Fatalf("unexpected selected query: %#v", form.values)
		}
		releasePooledForm(form)
	}
}

// BenchmarkFrameworkQueryEscapedNoise measures selective query parsing when
// unrelated values require percent decoding.
func BenchmarkFrameworkQueryEscapedNoise(b *testing.B) {
	raw := "id=42&name=alice&" + strings.Repeat("noise=%2Ftmp%2Fcache%2Fobject&", 64)
	r := &http.Request{URL: &url.URL{RawQuery: raw}}
	keys := newRequestKeySet([]string{"id", "name"})
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for range b.N {
		form := acquirePooledForm(len(keys))
		if err := form.parseQuery(r, keys); err != nil {
			releasePooledForm(form)
			b.Fatalf("select query: %v", err)
		}
		if form.values.Get("id") != "42" || len(form.values) != len(keys) {
			releasePooledForm(form)
			b.Fatalf("unexpected selected query: %#v", form.values)
		}
		releasePooledForm(form)
	}
}

// BenchmarkFrameworkURLEncodedRequest measures complete native form views plus
// the independent pooled binding selection, with body-buffer ownership unchanged.
func BenchmarkFrameworkURLEncodedRequest(b *testing.B) {
	payload := []byte(bindTestBenchFormPayload + "&noise=ignored")
	keys := []string{"id", "name", "active", "tags", "pair", "raw"}
	body := &requestTestBenchBody{Reader: bytes.NewReader(payload)}
	r := httptest.NewRequest(http.MethodPost, "/bench?queryOnly=yes", body)
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		requestTestBenchResetBody(r, payload, body)
		form, files, bodyBuf, jsonMedia, err := parseRequestParameters(recorder, r, methodPost, newRequestKeySet(keys))
		if err != nil {
			b.Fatalf("parse urlencoded request: %v", err)
		}
		if form.urlValues().Get("id") != "42" || len(form.values) != len(keys) ||
			r.PostForm.Get("noise") != "ignored" || r.Form.Get("queryOnly") != "yes" ||
			files != nil || bodyBuf != nil || jsonMedia {
			releasePooledForm(form)
			b.Fatalf("unexpected urlencoded result: selected=%#v post=%#v form=%#v", form.values, r.PostForm, r.Form)
		}
		releasePooledForm(form)
	}
}

// BenchmarkFrameworkURLEncodedLargeQuery measures native Form construction when
// the URL carries many unrelated fields but the handler binds only a small set.
func BenchmarkFrameworkURLEncodedLargeQuery(b *testing.B) {
	payload := []byte(bindTestBenchFormPayload + "&noise=ignored")
	keys := []string{"id", "name"}
	body := &requestTestBenchBody{Reader: bytes.NewReader(payload)}
	r := httptest.NewRequest(http.MethodPost, "/bench?"+requestTestBenchQueryPayload, body)
	r.Header.Set(contentType, xWwwFormUrlencoded)
	recorder := httptest.NewRecorder()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		requestTestBenchResetBody(r, payload, body)
		form, _, _, _, err := parseRequestParameters(recorder, r, methodPost, newRequestKeySet(keys))
		if err != nil {
			b.Fatalf("parse urlencoded request: %v", err)
		}
		if form.urlValues().Get("id") != "42" || len(form.values) != len(keys) ||
			r.PostForm.Get("noise") != "ignored" || r.Form.Get("noise9") != "9" {
			releasePooledForm(form)
			b.Fatalf("unexpected large-query result: selected=%#v post=%#v form=%#v", form.values, r.PostForm, r.Form)
		}
		releasePooledForm(form)
	}
}

// BenchmarkFrameworkJSONBodyBuffer measures only framework body buffering, not JSON decoding.
func BenchmarkFrameworkJSONBodyBuffer(b *testing.B) {
	payload := []byte(bindTestBenchJSONPayload)
	body := &requestTestBenchBody{Reader: bytes.NewReader(payload)}
	r := httptest.NewRequest(http.MethodPost, "/bench", body)
	r.Header.Set(contentType, applicationJson)
	recorder := httptest.NewRecorder()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		requestTestBenchResetBody(r, payload, body)
		form, files, bodyBuf, jsonMedia, err := parseRequestParameters(recorder, r, methodPost, nil)
		if err != nil {
			b.Fatalf("buffer JSON body: %v", err)
		}
		if bodyBuf == nil || !jsonMedia || form != nil || files != nil {
			b.Fatalf("unexpected JSON buffer result: form=%#v files=%#v body=%v json=%v",
				form, files, bodyBuf, jsonMedia)
		}
		releaseBodyBuffer(bodyBuf)
	}
}
