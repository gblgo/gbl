// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
// body with actual content is present. Route handlers parse only planned form
// keys into an independent pooledForm, while Request.Form/PostForm
// retain the complete native view for application code. The JSON body buffer is
// pooled; the caller must release it once binding is done.
// The returned flag already folds
// in the non-empty check, so a whitespace-only JSON body fails here and a body
// that passes is never scanned again downstream.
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
		form      *pooledForm
		files     filesMap
		bodyBuf   *bytes.Buffer
		mediaType string
		boundary  string
	)

	contentTypeHeader := r.Header.Get(contentType)
	if contentTypeHeader != empty {
		// Fast path: a bare application/json or application/x-www-form-urlencoded
		// has no parameters, so it skips mime parsing. Anything else (charset,
		// boundary, +json suffix) still goes through ParseMediaType.
		switch contentTypeHeader {
		case applicationJson:
			mediaType = applicationJson
		case xWwwFormUrlencoded:
			mediaType = xWwwFormUrlencoded
		default:
			if fastBoundary, ok := multipartBoundaryFast(contentTypeHeader); ok {
				mediaType = multipartFormData
				boundary = fastBoundary
				break
			}
			var err error
			var params map[string]string
			mediaType, params, err = mime.ParseMediaType(contentTypeHeader)
			if err != nil {
				return nil, nil, nil, false, &requestClientError{
					err: fmt.Errorf("invalid Content-Type: %w", err),
				}
			}
			if mediaType == multipartFormData {
				boundary = params["boundary"]
			}
		}
	}

	jsonMedia := isJSONMediaType(mediaType)
	switch {
	case jsonMedia:
		var err error
		if r.Body != nil {
			buf := bodyBufferPool.Get().(*bytes.Buffer)
			buf.Reset()
			if n := r.ContentLength; n > 0 {
				// Reserving the declared length removes the repeated regrowth of
				// ReadFrom, but never beyond the largest capacity the pool retains:
				// a larger reservation is dropped after the request, so a declared
				// length alone would force a fresh multi-megabyte allocation for a
				// body that never arrives. A real body of that size still grows.
				buf.Grow(int(min(n, int64(maxPooledBodyCapacity))))
			}
			if _, err = buf.ReadFrom(r.Body); err != nil {
				releaseBodyBuffer(buf)
			} else {
				bodyBuf = buf
			}
		}
		if err != nil {
			return nil, nil, nil, false, classifyBodyReadError(err)
		}
		if bodyBuf != nil && !hasNonWhitespace(bodyBuf.Bytes()) {
			releaseBodyBuffer(bodyBuf)
			return nil, nil, nil, false, &requestClientError{err: errors.New("JSON body is empty")}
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
		// Clamp the aggregate file-content memory threshold to the per-file cap;
		// the pre-scan in parseMultipartBody rejects oversized file parts.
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
		// The complete body is decoded for the native Request views, while the
		// pooled binding form selects only planned keys from the same immutable
		// body string. This avoids a second query parse and keeps the mutable read
		// buffer available for pooling.
		form = acquirePooledForm(keyCount)
		if err := form.readURLEncodedBody(r); err != nil {
			releasePooledForm(form)
			return nil, nil, nil, false, classifyBodyReadError(err)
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

// multipartReplayBody replays buffered multipart data without copying it.
type multipartReplayBody struct {
	// data contains the complete buffered request body.
	data []byte
	// offset is the index of the next unread byte in data.
	offset int
}

// Read copies unread buffered data into p and returns io.EOF at the end.
func (b *multipartReplayBody) Read(p []byte) (int, error) {
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

// Close releases no resources because the replay body owns only a byte slice.
func (*multipartReplayBody) Close() error { return nil }

// parseMultipartBody reads the bounded body into a temporary buffer, parses a
// replay of that buffer, then restores r.Body to the original reader. The
// original reader is left at EOF after a successful parse; callers should use
// MultipartForm and PostForm for parsed values rather than expect Body to replay
// the request. Bodies no larger than the per-file cap skip the size pre-scan;
// larger bodies are checked before ReadForm can spill file content to disk.
func parseMultipartBody(r *http.Request, boundary string, maxUpload, memory int64) error {
	restoreBody := r.Body
	body := restoreBody
	if body == nil {
		body = http.NoBody
	}
	defer func() { r.Body = restoreBody }()

	buf := bodyBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	if n := r.ContentLength; n > 0 {
		// Reserving the declared length removes the repeated regrowth of the two
		// reads below, but never beyond the largest capacity the pool retains: a
		// larger reservation is dropped after the request, so a declared length
		// alone would force a fresh multi-megabyte allocation for a body that never
		// arrives. A real body of that size still grows.
		buf.Grow(int(min(n, int64(maxPooledBodyCapacity))))
	}
	defer releaseBodyBuffer(buf)

	probeLimit := maxUpload
	if probeLimit < 1<<63-1 {
		probeLimit++
	}
	_, readErr := io.CopyN(buf, body, probeLimit)
	if readErr == nil {
		if _, readErr = buf.ReadFrom(body); readErr != nil {
			return classifyBodyReadError(readErr)
		}
		if boundary != empty {
			if err := validateMultipartFileSizes(buf.Bytes(), boundary, maxUpload); err != nil {
				if errors.Is(err, errRequestBodyTooLarge) {
					return err
				}
				return classifyMultipartParseError(err)
			}
		}
	} else if readErr != io.EOF {
		return classifyBodyReadError(readErr)
	}
	data := buf.Bytes()
	r.Body = &multipartReplayBody{data: data}
	parsed, err := multipart.NewReader(r.Body, boundary).ReadForm(memory)
	if err != nil {
		cleanupMultipart(r)
		return classifyMultipartParseError(err)
	}
	r.MultipartForm = parsed
	r.PostForm = cloneFormValues(parsed.Value)
	return nil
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
