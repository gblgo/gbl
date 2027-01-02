// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

// This file holds request parsing orchestration across body, form,
// multipart, and JSON inputs.

// multipartBoundaryPrefix is the media type and parameter prefix recognized by
// the fast multipart boundary parser.
const multipartBoundaryPrefix = multipartFormData + "; boundary="

// multipartBoundaryFast extracts a valid boundary from a canonical multipart
// Content-Type header without general media type parsing.
func multipartBoundaryFast(header string) (string, bool) {
	if !strings.HasPrefix(header, multipartBoundaryPrefix) {
		return empty, false
	}
	boundary := header[len(multipartBoundaryPrefix):]
	if !validMultipartBoundaryToken(boundary) {
		return empty, false
	}
	return boundary, true
}

// validMultipartBoundaryToken reports whether boundary has a valid length and
// contains only characters accepted by the fast path.
func validMultipartBoundaryToken(boundary string) bool {
	if len(boundary) == 0 || len(boundary) > 70 {
		return false
	}
	for i := range len(boundary) {
		c := boundary[i]
		// MIME special characters require quoting even when valid in a boundary.
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '\'', c == '+', c == '_', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// parseRequestParameters collects handler-bindable inputs for the request:
// selected form values, uploaded files, the JSON body buffer and whether a JSON
// body with actual content is present. Small URL-encoded bodies without a query
// use a single request-scoped view for binding and Context accessors. Other
// forms retain native views separately from the selected binding keys.
// The caller releases the pooled JSON buffer after binding. Whitespace-only
// bodies fail here; the binder checks the syntax of nonempty JSON.
func parseRequestParameters(
	w http.ResponseWriter,
	r *http.Request,
	method httpMethod,
	queryKeys requestKeySet,
) (*pooledForm, filesMap, *bytes.Buffer, bool, error) {
	keyCount := len(queryKeys)
	keySet := queryKeys
	selective := queryKeys != nil

	// The automatic parameter parser applies a strict source policy by HTTP method.
	// GET, HEAD, DELETE and OPTIONS may read only URL path parameters (matched by
	// the router) and URL query parameters. This parser never prepares, parses or
	// reads their bodies, regardless of Content-Type; manual Context.Body is separate.
	//
	// Only POST, PUT and PATCH may carry a body this parser reads; every other method
	// exposes query parameters and leaves the body untouched.
	if !method.isBodyMethod() {
		if keyCount == 0 {
			return nil, nil, nil, false, nil
		}
		form := acquirePooledForm(keyCount)
		if err := form.parseQuery(r, keySet); err != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, &requestClientError{err: err}
		}
		if len(form.values) == 0 {
			releasePooledForm(form)
			return nil, nil, nil, false, nil
		}
		return form, nil, nil, false, nil
	}

	if err := prepareRequestBody(w, r); err != nil {
		return nil, nil, nil, false, err
	}
	replayRecordedRequestBody(r)

	var (
		form    *pooledForm
		files   filesMap
		bodyBuf *bytes.Buffer
	)
	mediaType, boundary, err := requestMedia(r.Header.Get(contentType))
	if err != nil {
		return nil, nil, nil, false, err
	}

	jsonMedia := isJSONMediaType(mediaType)
	switch {
	case jsonMedia:
		var err error
		if r.Body != nil {
			bodyBuf, err = readJSONBuffer(r.Body, r.ContentLength, math.MaxInt64)
			if err != nil {
				return nil, nil, nil, false, err
			}
		}

	case mediaType == multipartFormData:
		maxUpload := maxUploadFileSize.Load()
		if maxUpload <= 0 {
			maxUpload = defaultMaxUploadFileSize
		}
		memory := maxFileMemory.Load()
		if memory <= 0 {
			memory = defaultMaxFileMemory
		}
		// The per-file cap also bounds the effective aggregate file-memory budget.
		memory = min(memory, maxUpload)

		if r.MultipartForm != nil {
			// A pre-populated form may own temporary files and bypass the bounded
			// GBL parser. Middleware must leave multipart parsing to GBL.
			cleanupMultipart(r)
			r.MultipartForm = nil
			return nil, nil, nil, false, &requestClientError{
				err: errors.New("multipart parsing rejected pre-populated Request.MultipartForm"),
			}
		}
		if err := parseMultipartBody(r, boundary, maxUpload, memory); err != nil {
			return nil, nil, nil, false, err
		}
		// GBL keeps multipart values body-first in both Request.Form and the binding
		// selection. PostForm retains every body field; mergeQueryViews appends query
		// values after the body values.
		r.Form = make(url.Values, queryMapCapacity(r.URL.RawQuery, len(r.PostForm)))
		form = acquirePooledForm(keyCount)
		form.appendSelectedValues(r.PostForm, keySet)
		appendFormValues(r.Form, r.PostForm)
		if err := mergeQueryViews(r, r.Form, form, keySet); err != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, &requestClientError{err: err}
		}
		files = r.MultipartForm.File

	case mediaType == xWwwFormUrlencoded || mediaType == empty:
		form = acquirePooledForm(keyCount)
		if err := form.readURLEncodedBody(r); err != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, classifyBodyReadError(err)
		}
		if r.URL.RawQuery == empty && form.bodyBuffer.Len() <= maxNativeStackBody {
			if err := form.parseBodyOnly(); err != nil {
				releasePooledForm(form)
				return nil, nil, nil, false, &requestClientError{err: err}
			}
			return form, nil, nil, false, nil
		}
		postForm, nativeCount, parseErr := form.parseNativeAndSelected(keySet, selective)
		if parseErr != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, &requestClientError{err: parseErr}
		}
		r.PostForm = postForm
		// URL-encoded parsing keeps body values before query values in Request.Form.
		r.Form = make(url.Values, queryMapCapacity(r.URL.RawQuery, len(postForm)))
		appendFormValuesSize(r.Form, postForm, nativeCount)
		if err := mergeQueryViews(r, r.Form, form, keySet); err != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, &requestClientError{err: err}
		}

	default:
		// Unsupported body media types are not interpreted as parameters.
		// Query parameters are still valid for POST, PUT and PATCH. Only an
		// unknown-length body is buffered for early size validation and replay;
		// known-length bodies remain on the size-limiting reader without pre-reading.
		if err := replayUnsupportedRequestBody(r); err != nil {
			return nil, nil, nil, false, err
		}
		if keyCount > 0 {
			form = acquirePooledForm(keyCount)
			if err := form.parseQuery(r, keySet); err != nil {
				releasePooledForm(form)
				return nil, nil, nil, false, &requestClientError{err: err}
			}
			if len(form.values) == 0 {
				releasePooledForm(form)
				form = nil
			}
		}
	}

	return form, files, bodyBuf, jsonMedia && bodyBuf != nil, nil
}

// readBoundedJSON is exclusive to routes whose parser owns the whole stream.
// Probe one byte past the limit even if Content-Length is absent or understated.
// Raw access and middleware replay keep the normal MaxBytesReader semantics.
func (c *Context) readBoundedJSON() (*bytes.Buffer, error) {
	r := c.request
	limit := requestBodyLimit()
	if r.ContentLength > limit {
		return nil, errRequestBodyTooLarge
	}
	if r.Body == nil {
		return nil, nil
	}
	c.jsonReader = io.LimitedReader{R: r.Body, N: min(limit, int64(math.MaxInt64-1)) + 1}
	return readJSONBuffer(&c.jsonReader, r.ContentLength, limit)
}

// readJSONBuffer consumes a bounded reader and returns a pooled nonblank body.
// Reserve at most the pool ceiling, regardless of the client-provided length.
// A MaxBytesReader reports overflow itself. A limited reader includes a probe
// byte, so its count takes precedence even on a simultaneous read error.
func readJSONBuffer(reader io.Reader, length, limit int64) (*bytes.Buffer, error) {
	buf := bodyBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	reserveBodyBuffer(buf, length)
	n, err := buf.ReadFrom(reader)
	switch {
	case n > limit:
		err = errRequestBodyTooLarge
	case err != nil:
		err = classifyBodyReadError(err)
	case skipJSONSpace(buf.Bytes(), 0) == buf.Len():
		err = &requestClientError{err: errors.New("JSON body is empty")}
	default:
		return buf, nil
	}
	releaseBodyBuffer(buf)
	return nil, err
}

// requestMedia avoids MIME parameter parsing for common exact values.
func requestMedia(header string) (string, string, error) {
	switch header {
	case empty, applicationJson, xWwwFormUrlencoded:
		return header, "", nil
	}
	if boundary, ok := multipartBoundaryFast(header); ok {
		return multipartFormData, boundary, nil
	}
	media, params, err := mime.ParseMediaType(header)
	if err != nil {
		return "", "", &requestClientError{err: fmt.Errorf("invalid Content-Type: %w", err)}
	}
	return media, params["boundary"], nil
}

// minMultipartStreamSize keeps small uploads on the pooled bulk-read path.
const minMultipartStreamSize = 64 << 10

// Stream bounded uploads directly to ReadForm. Larger aggregate bodies
// still require preflight because ReadForm silently discards unnamed parts.
func parseMultipartBody(r *http.Request, boundary string, maxUpload, memory int64) error {
	body := r.Body
	if body == nil {
		body = http.NoBody
	}
	if (r.ContentLength >= minMultipartStreamSize || r.ContentLength < 0) && requestBodyLimit() <= maxUpload {
		return parseMultipartStream(r, body, boundary, memory)
	}
	// A known length below the file cap makes a second full body buffer
	// unnecessary. Keep an independent limit for nonstandard request readers.
	if r.ContentLength >= minMultipartStreamSize && r.ContentLength <= maxUpload && maxUpload < math.MaxInt64 {
		limited := io.LimitedReader{R: body, N: maxUpload + 1}
		err := parseMultipartStream(r, &limited, boundary, memory)
		if limited.N == 0 {
			cleanupMultipart(r)
			return errRequestBodyTooLarge
		}
		return err
	}
	buf := bodyBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer releaseBodyBuffer(buf)
	reserveBodyBuffer(buf, r.ContentLength)
	n, err := buf.ReadFrom(body)
	if err != nil {
		return classifyBodyReadError(err)
	}
	if n > maxUpload && boundary != empty {
		if err := validateMultipartFileSizes(buf.Bytes(), boundary, maxUpload); err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				return err
			}
			return classifyMultipartParseError(err)
		}
	}
	parsed, err := multipart.NewReader(bytes.NewReader(buf.Bytes()), boundary).ReadForm(memory)
	if err != nil {
		cleanupMultipart(r)
		return classifyMultipartParseError(err)
	}
	installParsedMultipart(r, parsed)
	return nil
}

// parseMultipartStream parses multipart data and verifies the capped stream reaches EOF.
func parseMultipartStream(r *http.Request, body io.Reader, boundary string, memory int64) error {
	parsed, parseErr := multipart.NewReader(body, boundary).ReadForm(memory)
	// ReadForm may stop at the closing boundary before the capped stream reaches EOF.
	_, readErr := io.Copy(io.Discard, body)
	if readErr != nil {
		if parsed != nil {
			_ = parsed.RemoveAll()
		}
		return classifyBodyReadError(readErr)
	}
	if parseErr != nil {
		return classifyMultipartParseError(parseErr)
	}
	installParsedMultipart(r, parsed)
	return nil
}

// installParsedMultipart assigns the parsed form and clones its values into PostForm.
func installParsedMultipart(r *http.Request, parsed *multipart.Form) {
	r.MultipartForm = parsed
	r.PostForm = cloneFormValues(parsed.Value)
}

// validateMultipartFileSizes scans the already bounded body before the standard
// parser writes any file to disk, stopping at the first oversized file part.
func validateMultipartFileSizes(body []byte, boundary string, maxUpload int64) error {
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if part.FileName() == empty {
			_, err = io.Copy(io.Discard, part)
		} else {
			_, err = io.CopyN(io.Discard, part, maxUpload)
			if err == nil {
				_, err = io.CopyN(io.Discard, part, 1)
				if err == nil {
					return errRequestBodyTooLarge
				}
			}
			if err == io.EOF {
				err = nil
			}
		}
		if err != nil {
			return err
		}
		_ = part.Close()
	}
}
