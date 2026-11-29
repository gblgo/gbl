// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unsafe"
)

// This file holds pooled query/form parsing and exact key selection.

// mergeSelectedFormInPlace adds query-only fields to a selected body map.
// Request.Form and Request.PostForm are separate full views owned by net/http
// conventions; this helper only serves the binding selection.
func mergeSelectedFormInPlace(query, body url.Values) url.Values {
	for key, values := range query {
		if _, exists := body[key]; !exists {
			body[key] = values
		}
	}
	return body
}

// cloneFormValues copies a native form map and every value slice.
func cloneFormValues(values url.Values) url.Values {
	cloned := make(url.Values, len(values))
	for key, entries := range values {
		cloned[key] = slices.Clone(entries)
	}
	return cloned
}

// maxQueryParameters matches the default request query limit in net/url.
const maxQueryParameters = 10000

func queryWithinParameterLimit(raw string) bool {
	if len(raw) < maxQueryParameters {
		return true
	}
	return strings.Count(raw, "&")+1 <= maxQueryParameters
}

func queryMapCapacity(raw string, base int) int {
	if raw == empty || !queryWithinParameterLimit(raw) {
		return base
	}
	return base + strings.Count(raw, "&") + 1
}

func parseQueryValues(raw string) url.Values {
	if raw == empty || !queryWithinParameterLimit(raw) {
		return nil
	}
	values := make(url.Values)
	appendQueryValues(values, raw)
	return values
}

func appendQueryValues(dst url.Values, raw string) {
	if !queryWithinParameterLimit(raw) {
		return
	}
	iterator := queryIterator{raw: raw}
	for {
		key, value, ok := iterator.nextDecoded()
		if !ok {
			return
		}
		dst[key] = append(dst[key], value)
	}
}

func appendFormValues(dst, src url.Values) {
	for key, values := range src {
		dst[key] = append(dst[key], values...)
	}
}

// mergeQueryViews appends the complete query to the native Form view and only
// query-only planned keys to the independent binding selection.
func mergeQueryViews(r *http.Request, native url.Values, selected *pooledForm, keys requestKeySet) {
	if !queryWithinParameterLimit(r.URL.RawQuery) {
		return
	}
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok := iterator.nextDecoded()
		if !ok {
			return
		}
		native[key] = append(native[key], value)
		if _, wanted := keys[key]; !wanted {
			continue
		}
		if _, exists := selected.objects[key]; exists {
			continue
		}
		selected.appendValue(key, value)
	}
}

// queryValuesFor parses only the exact keys a handler can bind. It preserves
// percent decoding, repeated values and the standard treatment of malformed
// pairs while avoiding a map entry for every unrelated query key.
func queryValuesFor(r *http.Request, keys []string) url.Values {
	return queryValuesForSet(r, newRequestKeySet(keys))
}

// queryIterator shares ampersand splitting and selected-pair decoding between
// direct query selection, pooled query parsing and query merging.
type queryIterator struct {
	raw    string
	offset int
}

func (it *queryIterator) next() (string, bool) {
	if it.offset >= len(it.raw) {
		return empty, false
	}
	start := it.offset
	if relative := strings.IndexByte(it.raw[start:], '&'); relative >= 0 {
		it.offset = start + relative + 1
		return it.raw[start : start+relative], true
	}
	it.offset = len(it.raw)
	return it.raw[start:], true
}

// nextDecoded skips empty, malformed and semicolon-containing pairs, matching
// the tolerant behavior of net/http URL query parsing.
func (it *queryIterator) nextDecoded() (string, string, bool) {
	for {
		part, ok := it.next()
		if !ok {
			return empty, empty, false
		}
		if part == empty {
			continue
		}
		rawKey, rawValue, _ := strings.Cut(part, "=")
		if strings.Contains(part, ";") {
			continue
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			continue
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			continue
		}
		return key, value, true
	}
}

// nextSelected returns only decoded pairs present in keys.
func (it *queryIterator) nextSelected(keys requestKeySet) (string, string, bool) {
	for {
		key, value, ok := it.nextDecoded()
		if !ok {
			return empty, empty, false
		}
		if _, ok := keys[key]; ok {
			return key, value, true
		}
	}
}

// queryValuesForSet is the request-path variant. Route handlers pass the lookup
// built by bindPlan.prepareKeys, avoiding both a key slice and a linear scan of
// that slice for every query pair.
func queryValuesForSet(r *http.Request, keys requestKeySet) url.Values {
	if len(keys) == 0 || r.URL.RawQuery == empty || !queryWithinParameterLimit(r.URL.RawQuery) {
		return nil
	}
	var values url.Values
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok := iterator.nextSelected(keys)
		if !ok {
			break
		}
		if values == nil {
			values = make(url.Values)
		}
		values[key] = append(values[key], value)
	}
	return values
}

// maxPooledFormKeys bounds retained map capacity for request-scoped form values.
const maxPooledFormKeys = 64

// maxPooledFormValues bounds each pooled field slice.
const maxPooledFormValues = 256

// maxPooledFormBytes bounds body buffers eligible for pooling and marks larger forms unpooled.
const maxPooledFormBytes = 64 << 10

// pooledFormValues owns one pooled field slice.
type pooledFormValues struct {
	values []string
}

// formValueSlicePool reuses field slices without pooling the exposed url.Values map.
var formValueSlicePool = sync.Pool{
	New: func() any { return &pooledFormValues{} },
}

// pooledForm owns the independent request-scoped binding selection and its body
// storage. It remains valid until Context.recycle releases it after middleware and
// handlers return. Request.Form/PostForm never alias this pooled map.
type pooledForm struct {
	values         url.Values
	objects        map[string]*pooledFormValues
	sets           []*pooledFormValues
	body           []byte
	bodyBuffer     bytes.Buffer
	bodyRetained   bool // selected or native strings alias body, so release drops instead of clearing it.
	valuesExternal bool // direct-call full views belong to Request, not the form pool.
	large          bool
}

// formPool reuses ordinary form maps and field-slice bookkeeping.
var formPool = sync.Pool{
	New: func() any {
		return &pooledForm{
			values:  make(url.Values),
			objects: make(map[string]*pooledFormValues),
		}
	},
}

// acquirePooledForm clears a pooled form and records whether its capacity is bounded.
func acquirePooledForm(keyCount int) *pooledForm {
	form := formPool.Get().(*pooledForm)
	clear(form.values)
	clear(form.objects)
	clear(form.sets)
	form.sets = form.sets[:0]
	form.bodyBuffer.Reset()
	form.body = form.body[:0]
	form.bodyRetained = false
	form.valuesExternal = false
	form.large = keyCount > maxPooledFormKeys
	return form
}

// urlValues returns the request-scoped binding view.
func (form *pooledForm) urlValues() url.Values {
	if form == nil {
		return nil
	}
	return form.values
}

// appendValue stores one value in a pooled field slice.
func (form *pooledForm) appendValue(key, value string) {
	set := form.objects[key]
	if set == nil {
		set = formValueSlicePool.Get().(*pooledFormValues)
		set.values = set.values[:0]
		form.objects[key] = set
		form.sets = append(form.sets, set)
	}
	set.values = append(set.values, value)
	form.values[key] = set.values
}

// parseQuery selects request query values into the same pool used for form bodies.
func (form *pooledForm) parseQuery(r *http.Request, keys requestKeySet) {
	if len(keys) == 0 || r.URL.RawQuery == empty || !queryWithinParameterLimit(r.URL.RawQuery) {
		return
	}
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok := iterator.nextSelected(keys)
		if !ok {
			return
		}
		form.appendValue(key, value)
	}
}

// releasePooledForm clears request references and pools only bounded storage.
func releasePooledForm(form *pooledForm) {
	if form == nil {
		return
	}
	for _, set := range form.sets {
		clear(set.values)
		if !form.large && cap(set.values) <= maxPooledFormValues {
			set.values = set.values[:0]
			formValueSlicePool.Put(set)
		}
	}
	if form.valuesExternal {
		form.values = nil
	} else {
		clear(form.values)
	}
	clear(form.objects)
	clear(form.sets)
	if form.bodyRetained {
		form.body = nil
		form.bodyBuffer = bytes.Buffer{}
		form.bodyRetained = false
	} else {
		clear(form.body)
		form.bodyBuffer.Reset()
		form.body = form.body[:0]
	}
	if form.valuesExternal || form.large || cap(form.sets) > maxPooledFormKeys || form.bodyBuffer.Cap() > maxPooledFormBytes {
		return
	}
	form.sets = form.sets[:0]
	form.body = form.body[:0]
	formPool.Put(form)
}

// readURLEncodedBody reads directly into storage owned by the pooled form. The
// buffer is never copied into a second body slice: selected strings may alias it,
// and release either clears or drops that same backing array. ContentLength only
// reserves space for small known bodies; larger or unknown bodies grow as bytes
// arrive.
func (form *pooledForm) readURLEncodedBody(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	if r.ContentLength > 0 && r.ContentLength <= maxPooledFormBytes {
		form.bodyBuffer.Grow(int(r.ContentLength))
	}
	if _, err := form.bodyBuffer.ReadFrom(r.Body); err != nil {
		return err
	}
	form.body = form.bodyBuffer.Bytes()
	return nil
}

// appendSelectedValues copies only planned key references from a complete native
// form map. MultipartForm.Value and Request.PostForm remain untouched.
func (form *pooledForm) appendSelectedValues(values url.Values, keys requestKeySet) {
	for key := range keys {
		for _, value := range values[key] {
			form.appendValue(key, value)
		}
	}
}

// parse decodes selected urlencoded fields from caller-owned data. It copies the
// body once because the caller may reuse data after this function returns.
func (form *pooledForm) parse(data []byte, keys requestKeySet) error {
	if len(keys) == 0 || len(data) == 0 {
		return nil
	}
	if len(data) > maxPooledFormBytes {
		form.large = true
	}
	form.bodyBuffer.Reset()
	form.bodyBuffer.Grow(len(data))
	_, _ = form.bodyBuffer.Write(data)
	form.body = form.bodyBuffer.Bytes()
	return form.parseOwned(keys)
}

// parseOwned decodes selected fields from the form's own body buffer. Plain keys
// and values alias that buffer, so bodyRetained records the ownership handoff.
func (form *pooledForm) parseOwned(keys requestKeySet) error {
	if len(form.body) > maxPooledFormBytes {
		form.large = true
	}
	text := unsafe.String(unsafe.SliceData(form.body), len(form.body))
	for part := range strings.SplitSeq(text, "&") {
		if part == empty {
			continue
		}
		rawKey, rawValue, _ := strings.Cut(part, "=")
		if strings.Contains(part, ";") {
			return errors.New("invalid semicolon separator in query")
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return err
		}
		if _, ok := keys[key]; !ok {
			continue
		}
		if !strings.ContainsAny(rawKey, "%+") {
			form.bodyRetained = true
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			return err
		}
		if !strings.ContainsAny(rawValue, "%+") {
			form.bodyRetained = true
		}
		form.appendValue(key, value)
	}
	return nil
}

// parseNativeAndSelected decodes the complete urlencoded body once for the
// native Request.PostForm view and, when requested, the independent binding
// selection. Strings may alias the form-owned buffer, so release drops it.
func (form *pooledForm) parseNativeAndSelected(keys requestKeySet, selective bool) (url.Values, error) {
	form.bodyRetained = true
	raw := unsafe.String(unsafe.SliceData(form.body), len(form.body))
	if !queryWithinParameterLimit(raw) {
		return nil, errors.New("number of URL query parameters exceeded limit")
	}
	values := make(url.Values)
	iterator := queryIterator{raw: raw}
	for {
		part, ok := iterator.next()
		if !ok {
			return values, nil
		}
		if part == empty {
			continue
		}
		rawKey, rawValue, _ := strings.Cut(part, "=")
		if strings.Contains(part, ";") {
			return nil, errors.New("invalid semicolon separator in query")
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return nil, err
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			return nil, err
		}
		values[key] = append(values[key], value)
		if selective {
			if _, ok := keys[key]; ok {
				form.appendValue(key, value)
			}
		}
	}
}

// formValuesForSet is the direct-call variant; callers must release the returned form.
func formValuesForSet(data []byte, keys requestKeySet) (*pooledForm, error) {
	form := acquirePooledForm(len(keys))
	if err := form.parse(data, keys); err != nil {
		releasePooledForm(form)
		return nil, err
	}
	return form, nil
}

// requestKeySource accepts the startup-prepared set used by route handlers and
// a plain slice used by direct parser callers.
func requestKeySource(source any) (int, requestKeySet, bool) {
	switch keys := source.(type) {
	case requestKeySet:
		return len(keys), keys, true
	case []string:
		if keys == nil {
			return 0, nil, false
		}
		return len(keys), newRequestKeySet(keys), true
	default:
		return 0, nil, false
	}
}
