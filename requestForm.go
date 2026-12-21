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
)

// This file holds pooled query/form parsing and exact key selection.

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

// errQueryParameterLimit reports a query that exceeds the shared parameter limit.
var errQueryParameterLimit = errors.New("number of URL query parameters exceeded limit")

// errQuerySemicolon reports a semicolon used as a separator. Semicolons are no
// longer valid query delimiters in Go's net/url, and the framework rejects them
// consistently for URL queries and urlencoded bodies.
var errQuerySemicolon = errors.New("invalid semicolon separator in query")

// isHexDigit reports whether b is an ASCII hexadecimal digit.
func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// splitStrictQueryPair splits one non-empty raw pair and rejects the malformed
// syntax that urlencoded bodies have historically refused: semicolons and
// invalid percent escapes. It validates values for every pair, including ones
// the selective binding does not want, so query and body parsing agree on what
// counts as a malformed request. One scan of the whole part replaces validating
// each side separately and also reports whether a percent escape or plus sign is
// present: plain pairs need no url.QueryUnescape call at all, so strictness
// costs a single pass instead of a re-scan of both sides.
func splitStrictQueryPair(part string) (rawKey, rawValue string, plain bool, err error) {
	if strings.Contains(part, ";") {
		return empty, empty, false, errQuerySemicolon
	}
	rawKey, rawValue, _ = strings.Cut(part, "=")
	// A valid percent escape consumes two hexadecimal digits, and an equals sign is
	// neither, so no percent-escape window that spans the cut can change either
	// side's verdict: the whole-part scan is equivalent to the two per-side scans.
	plain = true
	for i := 0; i < len(part); i++ {
		switch part[i] {
		case '%':
			if i+2 >= len(part) || !isHexDigit(part[i+1]) || !isHexDigit(part[i+2]) {
				// Reuse the exact error text from net/url on the cold invalid path.
				if _, err = url.QueryUnescape(rawKey); err == nil {
					_, err = url.QueryUnescape(rawValue)
				}
				return empty, empty, false, err
			}
			plain = false
			i += 2
		case '+':
			plain = false
		}
	}
	return rawKey, rawValue, plain, nil
}

// queryWithinParameterLimit applies the shared query limit with a short-input fast path.
func queryWithinParameterLimit(raw string) bool {
	if len(raw) < maxQueryParameters {
		return true
	}
	return strings.Count(raw, "&")+1 <= maxQueryParameters
}

// queryMapCapacity estimates map capacity from query separators without decoding values.
func queryMapCapacity(raw string, base int) int {
	if raw == empty || !queryWithinParameterLimit(raw) {
		return base
	}
	return base + strings.Count(raw, "&") + 1
}

// parseAllQuery adds every valid query pair to pooled request-scoped storage.
// This is the Context.Query accessor path, which has no error channel, so it
// keeps net/http's tolerant pair skipping. Request binding never uses this path:
// parseQuery/mergeQueryViews reject malformed syntax instead.
func (form *pooledForm) parseAllQuery(raw string) {
	iterator := queryIterator{raw: raw}
	for {
		key, value, ok := iterator.nextDecodedTolerant()
		if !ok {
			return
		}
		form.appendValue(key, value)
	}
}

// appendFormValues appends every source value, preserving value order within each field.
func appendFormValues(dst, src url.Values) {
	if len(dst) != 0 {
		for key, values := range src {
			dst[key] = append(dst[key], values...)
		}
		return
	}
	total := 0
	for _, values := range src {
		total += len(values)
	}
	appendFormValuesSize(dst, src, total)
}

// appendFormValuesSize copies a source with a known value count into an empty
// destination. Disjoint slices share one allocation, so later appends cannot
// overwrite a neighboring field.
func appendFormValuesSize(dst, src url.Values, total int) {
	if total == 0 {
		for key := range src {
			dst[key] = nil
		}
		return
	}
	arena := make([]string, total)
	for key, values := range src {
		if len(values) == 0 {
			dst[key] = nil
			continue
		}
		end := len(arena) - len(values)
		dst[key] = arena[end:len(arena):len(arena)]
		copy(dst[key], values)
		arena = arena[:end]
	}
}

// mergeQueryViews appends the complete query to the native Form view and only
// query-only planned keys to the independent binding selection. Malformed query
// syntax returns an error so the request is rejected consistently with
// urlencoded body parsing.
func mergeQueryViews(r *http.Request, native url.Values, selected *pooledForm, keys requestKeySet) error {
	if !queryWithinParameterLimit(r.URL.RawQuery) {
		return nil
	}
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok, err := iterator.nextDecodedStrict()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		native[key] = append(native[key], value)
		if _, wanted := keys[key]; !wanted {
			continue
		}
		// Only body-owned keys suppress query values, not earlier query entries.
		if _, exists := r.PostForm[key]; exists {
			continue
		}
		selected.appendValue(key, value)
	}
}

// queryIterator shares ampersand splitting and selected-pair decoding between
// direct query selection, pooled query parsing and query merging.
type queryIterator struct {
	// raw is the undecoded query string.
	raw string
	// offset is the start of the next undecoded query pair.
	offset int
}

// next returns the next raw ampersand-delimited query pair.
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

// nextDecodedTolerant skips empty, malformed and semicolon-containing pairs. It
// is used only by Context.Query, which has no error channel; the request
// parameter pipeline uses nextDecodedStrict instead so URL queries and
// urlencoded bodies reject the same malformed input.
func (it *queryIterator) nextDecodedTolerant() (string, string, bool) {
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

// nextDecodedStrict decodes the next query pair and rejects malformed syntax.
// It shares splitStrictQueryPair with the urlencoded body parsers, so a
// semicolon or invalid percent escape yields the same error on both sides.
func (it *queryIterator) nextDecodedStrict() (string, string, bool, error) {
	for {
		part, ok := it.next()
		if !ok {
			return empty, empty, false, nil
		}
		if part == empty {
			continue
		}
		rawKey, rawValue, plain, err := splitStrictQueryPair(part)
		if err != nil {
			return empty, empty, false, err
		}
		key, value := rawKey, rawValue
		if !plain {
			if key, err = url.QueryUnescape(rawKey); err != nil {
				return empty, empty, false, err
			}
			if value, err = url.QueryUnescape(rawValue); err != nil {
				return empty, empty, false, err
			}
		}
		return key, value, true, nil
	}
}

// nextSelected returns only decoded pairs present in keys and rejects malformed
// syntax anywhere in the query. A key must be decoded before it can be matched
// against keys, so an escaped unselected key still costs one unescape; only the
// unselected value is skipped without being decoded.
func (it *queryIterator) nextSelected(keys requestKeySet) (string, string, bool, error) {
	for {
		part, ok := it.next()
		if !ok {
			return empty, empty, false, nil
		}
		if part == empty {
			continue
		}
		rawKey, rawValue, plain, err := splitStrictQueryPair(part)
		if err != nil {
			return empty, empty, false, err
		}
		key := rawKey
		if !plain {
			if key, err = url.QueryUnescape(rawKey); err != nil {
				return empty, empty, false, err
			}
		}
		if _, wanted := keys[key]; !wanted {
			continue
		}
		value := rawValue
		if !plain {
			if value, err = url.QueryUnescape(rawValue); err != nil {
				return empty, empty, false, err
			}
		}
		return key, value, true, nil
	}
}

// maxPooledFormKeys bounds retained map capacity for request-scoped form values.
const maxPooledFormKeys = 64

// maxPooledFormValues bounds each pooled field slice.
const maxPooledFormValues = 256

// maxPooledFormBytes bounds body buffers eligible for pooling and marks larger forms unpooled.
const maxPooledFormBytes = 64 << 10

// pooledFormValues owns one pooled field slice.
type pooledFormValues struct {
	// values is the reusable-ordered value slice for one field.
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
	// values is the request-scoped binding map.
	values url.Values
	// objects locates pooled value slices by field name.
	objects map[string]*pooledFormValues
	// sets records every pooled value slice for deterministic cleanup.
	sets []*pooledFormValues
	// bodyBuffer owns the mutable URL-encoded request data.
	bodyBuffer bytes.Buffer
	// bodyOnly means values also serves both Context form accessors.
	bodyOnly bool
	// large marks key counts or body storage that must not be retained by pools.
	large bool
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

// acquirePooledForm relies on releasePooledForm to clear all request references.
func acquirePooledForm(keyCount int) *pooledForm {
	form := formPool.Get().(*pooledForm)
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

// parseBodyOnly decodes all fields once when no query needs merging. Keep
// strings independent of the pooled buffer because handlers may retain them.
func (form *pooledForm) parseBodyOnly() error {
	form.bodyOnly = true
	it := queryIterator{raw: form.bodyBuffer.String()}
	for {
		key, value, ok, err := it.nextDecodedStrict()
		if !ok || err != nil {
			return err
		}
		form.appendValue(key, value)
	}
}

// parseQuery selects request query values into the same pool used for form
// bodies. It uses the strict parser: semicolons and invalid percent escapes are
// rejected just like the urlencoded body parser.
func (form *pooledForm) parseQuery(r *http.Request, keys requestKeySet) error {
	if len(keys) == 0 || r.URL.RawQuery == empty || !queryWithinParameterLimit(r.URL.RawQuery) {
		return nil
	}
	iterator := queryIterator{raw: r.URL.RawQuery}
	for {
		key, value, ok, err := iterator.nextSelected(keys)
		if err != nil {
			return err
		}
		if !ok {
			return nil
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
	clear(form.values)
	clear(form.objects)
	clear(form.sets)
	// ReadFrom can fill the owned buffer before failing.
	clear(form.bodyBuffer.Bytes())
	form.bodyBuffer.Reset()
	form.bodyOnly = false
	if form.large ||
		cap(form.sets) > maxPooledFormKeys ||
		form.bodyBuffer.Cap() > maxPooledFormBytes {
		return
	}
	form.sets = form.sets[:0]
	formPool.Put(form)
}

// readURLEncodedBody allocates a bounded amount of memory even for unpooled forms.
// Native parsing copies to immutable storage before the buffer is cleared.
func (form *pooledForm) readURLEncodedBody(r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	reserveBodyBuffer(&form.bodyBuffer, r.ContentLength)
	if _, err := form.bodyBuffer.ReadFrom(r.Body); err != nil {
		return err
	}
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

// nativeStackKeys bounds keys stored in the stack-backed native form path.
const nativeStackKeys = 16

// maxNativeStackBody bounds body bytes handled by the stack-backed native path.
const maxNativeStackBody = 4 << 10

// nativeStackSlotCap bounds repeated values stored per stack-backed native key.
const nativeStackSlotCap = 2

// nativeArenaChunk bounds each shared value block in the general native path.
const nativeArenaChunk = 128

// parseNativeAndSelected decodes the complete urlencoded body for the native
// Request.PostForm view and, when requested, the independent binding selection.
// Small forms use stack-backed scratch slices and one native value arena; larger
// forms spill additional keys to a map. Plain strings alias one immutable body
// string, so the mutable read buffer remains poolable after release.
func (form *pooledForm) parseNativeAndSelected(
	keys requestKeySet, selective bool,
) (url.Values, int, error) {
	raw := form.bodyBuffer.String()
	if !queryWithinParameterLimit(raw) {
		return nil, 0, errQueryParameterLimit
	}
	if len(raw) > maxNativeStackBody {
		return form.parseNativeAndSelectedGeneral(raw, keys, selective)
	}
	var keySlots [nativeStackKeys]string
	var valueSlots [nativeStackKeys][]string
	var stackArena [nativeStackKeys * nativeStackSlotCap]string
	stackUsed := 0
	unique := 0
	var overflow url.Values
	count := 0
	iterator := queryIterator{raw: raw}
	for {
		part, ok := iterator.next()
		if !ok {
			break
		}
		if part == empty {
			continue
		}
		rawKey, rawValue, plain, err := splitStrictQueryPair(part)
		if err != nil {
			return nil, 0, err
		}
		key, value := rawKey, rawValue
		if !plain {
			// splitStrictQueryPair already validated every percent escape.
			key, _ = url.QueryUnescape(rawKey)
			value, _ = url.QueryUnescape(rawValue)
		}
		slot := -1
		for index := 0; index < unique; index++ {
			if keySlots[index] == key {
				slot = index
				break
			}
		}
		if slot >= 0 {
			valueSlots[slot] = append(valueSlots[slot], value)
		} else if unique < len(keySlots) {
			keySlots[unique] = key
			end := stackUsed + nativeStackSlotCap
			valueSlots[unique] = stackArena[stackUsed:stackUsed:end]
			valueSlots[unique] = append(valueSlots[unique], value)
			stackUsed = end
			unique++
		} else {
			if overflow == nil {
				overflow = make(url.Values)
			}
			overflow[key] = append(overflow[key], value)
		}
		count++
		if selective {
			if _, ok := keys[key]; ok {
				form.appendValue(key, value)
			}
		}
	}
	values := make(url.Values, unique+len(overflow))
	arena := make([]string, count)
	offset := 0
	for index := 0; index < unique; index++ {
		entries := valueSlots[index]
		copy(arena[offset:], entries)
		end := offset + len(entries)
		values[keySlots[index]] = arena[offset:end:end]
		offset = end
	}
	for key, entries := range overflow {
		copy(arena[offset:], entries)
		end := offset + len(entries)
		values[key] = arena[offset:end:end]
		offset = end
	}
	return values, count, nil
}

// nativeRepeatedMinValues bounds preallocation to genuinely repeated fields.
const nativeRepeatedMinValues = 16

// nativeRepeatedScanPairs bounds the preliminary search for a repeated raw key.
const nativeRepeatedScanPairs = 32

// repeatedQueryKey finds a repeated raw key without scanning sparse forms in full.
func repeatedQueryKey(raw string) (string, int) {
	iterator := queryIterator{raw: raw}
	var first, second string
	firstCount, secondCount := 0, 0
	for range nativeRepeatedScanPairs {
		part, ok := iterator.next()
		if !ok {
			break
		}
		if part == empty {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		switch {
		case firstCount == 0:
			first, firstCount = key, 1
		case key == first:
			firstCount++
		case secondCount == 0:
			second, secondCount = key, 1
		case key == second:
			secondCount++
		}
	}
	key, count := first, firstCount
	if secondCount > count {
		key, count = second, secondCount
	}
	if count < nativeRepeatedMinValues {
		return empty, 0
	}
	return key, count
}

// parseNativeAndSelectedGeneral decodes bodies too large for the stack-backed
// path, reserving space only for a field repeated within the initial sample.
func (form *pooledForm) parseNativeAndSelectedGeneral(
	raw string, keys requestKeySet, selective bool,
) (url.Values, int, error) {
	repeatedRaw, repeatedCount := repeatedQueryKey(raw)
	pairs := strings.Count(raw, "&") + 1
	var repeatedKey string
	var repeatedErr error
	var repeatedValues []string
	var lastPair, lastValue string
	if repeatedCount != 0 {
		// Report a malformed sampled key only when its pair is reached,
		// preserving the first error in wire order.
		repeatedKey, repeatedErr = url.QueryUnescape(repeatedRaw)
		// Extrapolate the bounded sample only for dense repeats. The caller
		// already enforced maxQueryParameters, including empty pairs.
		estimate := min(pairs, maxQueryParameters) * repeatedCount / nativeRepeatedScanPairs
		repeatedValues = make([]string, 0, max(estimate, repeatedCount))
	}
	values := make(url.Values)
	count := 0
	arena := make([]string, 0, min(pairs, nativeArenaChunk))
	iterator := queryIterator{raw: raw}
	for {
		part, ok := iterator.next()
		if !ok {
			break
		}
		if part == empty {
			continue
		}
		count++
		// Only a byte-for-byte match can reuse the previous validation
		// and decoding. Both strings are immutable and request-local.
		if part == lastPair {
			repeatedValues = append(repeatedValues, lastValue)
			continue
		}
		// PostForm needs every value. QueryUnescape already checks each
		// percent escape, so only raw semicolons need a separate check.
		if strings.Contains(part, ";") {
			return nil, 0, errQuerySemicolon
		}
		rawKey, rawValue, _ := strings.Cut(part, "=")
		key, err := repeatedKey, repeatedErr
		if repeatedCount == 0 || rawKey != repeatedRaw {
			key, err = url.QueryUnescape(rawKey)
		}
		if err != nil {
			return nil, 0, err
		}
		// Plain values already point into the immutable body. Two byte
		// searches avoid the decoder's per-byte loop on this common path.
		value := rawValue
		if strings.Contains(rawValue, "+") || strings.Contains(rawValue, "%") {
			value, err = url.QueryUnescape(rawValue)
			if err != nil {
				return nil, 0, err
			}
		}
		if repeatedCount != 0 && key == repeatedKey {
			lastPair, lastValue = part, value
			repeatedValues = append(repeatedValues, value)
		} else if existing, seen := values[key]; seen {
			values[key] = append(existing, value)
		} else {
			// A single-value key takes one slot from the shared block with its
			// capacity clamped to one, so later appends to the block cannot
			// overwrite it and a repeat of this key reallocates instead.
			if len(arena) == cap(arena) {
				arena = make([]string, 0, nativeArenaChunk)
			}
			start := len(arena)
			arena = append(arena, value)
			values[key] = arena[start : start+1 : start+1]
		}
	}
	if repeatedCount != 0 {
		values[repeatedKey] = repeatedValues[:len(repeatedValues):len(repeatedValues)]
	}
	if selective {
		copyRepeated := repeatedCount != 0 && len(repeatedValues) > maxPooledFormValues
		if copyRepeated {
			if _, wanted := keys[repeatedKey]; wanted {
				// PostForm owns this key so mergeQueryViews will never append
				// to it. Keep the selected slice independent and out of the pool.
				form.values[repeatedKey] = slices.Clone(repeatedValues)
			}
		}
		for key := range keys {
			if copyRepeated && key == repeatedKey {
				continue
			}
			for _, value := range values[key] {
				form.appendValue(key, value)
			}
		}
	}
	return values, count, nil
}
