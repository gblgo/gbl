// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
)

// This file holds per-request parameter injection orchestration. Binding
// plans, JSON decoding, and form/text conversion live in sibling files.

// Media-type fragments and error formats used by request-time injection.
const (
	// media-type family carrying JSON payloads for body binding
	applicationPrefix = "application/"
	// structured-suffix marker identifying JSON subtypes
	plusSignJson = "+json"
	// error wrapper naming the parameter being injected
	injectParameterErrFormat = "inject parameter %q: %w"
	// error wrapper naming the key decoded from the JSON body
	jsonParameterErrFormat = "JSON parameter %q: %w"
)

// paramsPool recycles the reflection argument slice built per request. A pointer
// to the slice is stored so Get/Put do not box the slice header.
var paramsPool = sync.Pool{
	New: func() any { s := make([]reflect.Value, 0, 8); return &s },
}

// maxPooledParamsCapacity bounds retained reflection argument storage.
const maxPooledParamsCapacity = 256

// acquireParams returns a zeroed reflection argument slice of length n, reusing a
// pooled backing array when it is large enough.
func acquireParams(n int) (*[]reflect.Value, []reflect.Value) {
	bufPool := paramsPool.Get().(*[]reflect.Value)
	params := *bufPool
	if cap(params) < n {
		params = make([]reflect.Value, n)
	}
	// New storage is zeroed; releaseParams clears every populated slot before pooling.
	return bufPool, params[:n]
}

// releaseParams zeroes the argument slice (so it pins no request value), pooling
// it only within maxPooledParamsCapacity and otherwise dropping the cleared storage.
func releaseParams(bufPool *[]reflect.Value, params []reflect.Value) {
	clear(params)
	if cap(params) > maxPooledParamsCapacity {
		return
	}
	*bufPool = params
	paramsPool.Put(bufPool)
}

// injectedParameters fills the reflection argument list for a handler call, driven
// by the handler precomputed bind plan. Each parameter is injected directly
// (Context, writer/SSE views, upload headers) or bound by name from path parameters
// first, then JSON or form values, with no JSON-to-query/form fallback. Type classification already
// happened in generateRoute, so nothing here re-inspects the signature with
// reflection. params is the scratch slice owned by the caller, already sized to
// parameter count; the caller recycles it. The jsonMedia flag already carries
// the empty-body check, so the body is never re-scanned here.
func injectedParameters(
	c *Context,
	form url.Values,
	files filesMap,
	body []byte,
	jsonMedia bool,
	params []reflect.Value,
) error {
	rh := c.rh
	plan := &rh.plan
	names := rh.paramNames

	c.src = nameSources{path: c.pathValues, form: form, files: files}
	src := &c.src
	var formState formBindState

	var jsonFields *pooledJSONFields
	if jsonMedia && len(plan.businessIndexes) > 1 {
		defer func() {
			if jsonFields != nil {
				releaseJSONFields(jsonFields)
			}
		}()
	}

	for i := range plan.types {
		t := plan.types[i]
		name := paramNameAt(names, i)

		switch plan.classes[i] {
		case classBind:
			// The common case: a business parameter resolved from path/query/
			// body/form by the code below this switch, so nothing to inject
			// here. Breaking out (no continue) reaches that resolution path.
		case classContext:
			params[i] = reflect.ValueOf(c)
			continue
		case classWriter:
			view := c.writer.(*pooledResponseWriter).acquirePublicResponseWriter(plan.writerNeeds[i])
			c.writerViews = append(c.writerViews, view)
			params[i] = reflect.ValueOf(view)
			continue
		case classSSE:
			params[i] = reflect.ValueOf(c.sse)
			continue
		case classFiles:
			headers, _ := src.filesGet(name)
			v, err := bindFileHeaders(t, headers)
			if err != nil {
				return fmt.Errorf(injectParameterErrFormat, name, err)
			}
			params[i] = v
			continue
		}

		// classBind: a business parameter, resolved from request data. Path
		// parameters take priority over query/body for scalar arguments too.
		// Self-describing structs bind their fields and ignore an outer path value
		// that happens to share the handler parameter name.
		if plan.pathBindable[i] {
			if pathValue, ok := src.pathGet(name); ok {
				v, err := bindTextValue(t, []string{pathValue})
				if err != nil {
					return fmt.Errorf("path parameter %q: %w", name, err)
				}
				params[i] = v
				continue
			}
		}

		if jsonMedia {
			// A lone business parameter decodes the whole body; several split
			// the JSON object by parameter name. Decode only after path precedence
			// has failed for the first parameter that actually needs JSON.
			var duplicateValues []json.RawMessage
			if len(plan.businessIndexes) > 1 {
				if jsonFields == nil {
					jsonFields = acquireJSONFields(len(plan.jsonKeySet))
					var err error
					jsonFields.duplicates, err = decodeJSONFieldsIntoState(
						body, plan.jsonKeys, plan.jsonKeyTable, jsonFields.values)
					if err != nil {
						return err
					}
				}
				duplicateValues = jsonFields.duplicates[name]
			}
			raw := body
			found := true
			if len(plan.businessIndexes) > 1 && len(duplicateValues) == 0 {
				raw, found = jsonFields.values[name]
			}
			var v reflect.Value
			if len(duplicateValues) > 0 {
				var err error
				v, err = decodeJSONSequence(t, duplicateValues, plan.jsonExact[i])
				if err != nil {
					return fmt.Errorf(jsonParameterErrFormat, name, err)
				}
			} else if found {
				var decoded reflect.Value
				var err error
				if plan.jsonExact[i] {
					decoded, err = decodeJSONExactStruct(t, raw)
				} else {
					decoded, err = decodeJSON(t, raw)
				}
				if err != nil {
					return fmt.Errorf(jsonParameterErrFormat, name, err)
				}
				v = decoded
			} else {
				v = reflect.New(t).Elem()
			}
			if fields := plan.structFields[i]; len(fields) > 0 {
				if err := applyJSONPathOverrides(t, v, fields, src, &formState); err != nil {
					return fmt.Errorf(jsonParameterErrFormat, name, err)
				}
			}
			params[i] = v
			continue
		}

		var (
			v   reflect.Value
			err error
		)
		if fields := plan.structFields[i]; fields != nil && t.Kind() != reflect.Pointer {
			v, err = bindStructFieldsState(t, fields, src, &formState)
		} else {
			v, err = bindFormParameterState(t, name, src, &formState)
		}
		if err != nil {
			return fmt.Errorf("parameter %q: %w", name, err)
		}
		params[i] = v
	}

	return nil
}

// applyJSONPathOverrides lets matched path leaves replace JSON values after the
// standard decoder has populated the struct. Form values remain ignored for JSON.
// The cached field list supplies promoted index paths, while setTextValue keeps
// scalar and scalar-pointer conversion identical to path/form binding.
// The caller supplies the request-wide formBindState so allocations consumed
// here share the single budget the form and path binders already use, matching
// the combined startup validation buildBindPlan performs per handler.
// Recursive type back-edges stop traversal even through non-nil pointers; deeper nodes retain decoded values.
func applyJSONPathOverrides(t reflect.Type, value reflect.Value,
	fields []structField, src *nameSources, state *formBindState) error {
	if src.path == nil || len(src.path.params) == 0 || len(fields) == 0 {
		return nil
	}
	terminal, ok := derefType(t)
	if !ok || terminal.Kind() != reflect.Struct || hasCustomJSONDecoder(terminal) {
		return nil
	}
	memo := make(map[reflect.Type]bool)
	needed, err := jsonPathTargetsStruct(terminal, fields, src, state, memo)
	if err != nil || !needed {
		return err
	}
	root, err := jsonPathStructValue(value)
	if err != nil {
		return err
	}
	return applyJSONPathFields(root, fields, src, state, memo)
}

// jsonPathTargetsStruct checks the type before allocating any nil pointer, so an
// unrelated path parameter cannot change the shape of a decoded JSON value.
func jsonPathTargetsStruct(t reflect.Type, fields []structField,
	src *nameSources, state *formBindState, memo map[reflect.Type]bool) (bool, error) {
	matched, _, err := jsonPathTargetsStructWalk(t, fields, src, state, memo)
	return matched, err
}

// jsonPathTargetsStructWalk caches only context-independent results. A scan cut
// short by a recursive back-edge is incomplete and must not cache a false result.
func jsonPathTargetsStructWalk(t reflect.Type, fields []structField,
	src *nameSources, state *formBindState, memo map[reflect.Type]bool) (matched bool, complete bool, err error) {
	if state.contains(t) {
		return false, false, nil
	}
	if result, ok := memo[t]; ok {
		return result, true, nil
	}
	if err := state.push(t); err != nil {
		return false, false, err
	}
	defer state.pop()
	defer func() {
		if err == nil && (matched || complete) {
			memo[t] = matched
		}
	}()

	complete = true
	for _, field := range fields {
		fieldType, ok := derefType(field.typ)
		if !ok {
			continue
		}
		if fieldType.Kind() == reflect.Struct {
			if hasCustomJSONDecoder(fieldType) {
				continue
			}
			childMatched, childComplete, err := jsonPathTargetsStructWalk(
				fieldType, structFieldsOf(fieldType), src, state, memo)
			if err != nil {
				return false, false, err
			}
			if childMatched {
				return true, complete, nil
			}
			complete = complete && childComplete
			continue
		}
		if _, ok := src.pathGet(field.name); ok {
			return true, complete, nil
		}
	}
	return false, complete, nil
}

// jsonPathStructValue dereferences a struct value, allocating pointer levels only
// after a matching descendant path has been confirmed.
func jsonPathStructValue(value reflect.Value) (reflect.Value, error) {
	for depth := 0; value.Kind() == reflect.Pointer; depth++ {
		if depth >= maxTypePointerDepth {
			return reflect.Value{}, fmt.Errorf("%w: %s", errRecursivePointerType, value.Type())
		}
		if value.IsNil() {
			value.Set(reflect.New(value.Type().Elem()))
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("unsupported parameter type: %s", value.Type())
	}
	return value, nil
}

// applyJSONPathFields writes matching leaves into an already decoded struct.
func applyJSONPathFields(value reflect.Value, fields []structField,
	src *nameSources, state *formBindState, memo map[reflect.Type]bool) error {
	t := value.Type()
	if state.contains(t) {
		return nil
	}
	if err := state.push(t); err != nil {
		return err
	}
	defer state.pop()
	if err := state.allocate(); err != nil {
		return err
	}

	for _, field := range fields {
		pathValue, matched := src.pathGet(field.name)
		fieldType, ok := derefType(field.typ)
		if !ok {
			continue
		}
		if fieldType.Kind() == reflect.Struct {
			if hasCustomJSONDecoder(fieldType) {
				continue
			}
			needed, err := jsonPathTargetsStruct(fieldType, structFieldsOf(fieldType), src, state, memo)
			if err != nil {
				return err
			}
			if !needed {
				continue
			}
			dst, err := fieldByIndex(value, field.index, state)
			if err != nil {
				return err
			}
			child, err := jsonPathStructValue(dst)
			if err != nil {
				return err
			}
			if err := applyJSONPathFields(child, structFieldsOf(fieldType), src, state, memo); err != nil {
				return err
			}
			continue
		}
		if !matched {
			continue
		}
		dst, err := fieldByIndex(value, field.index, state)
		if err != nil {
			return err
		}
		if err := setTextValue(dst, []string{pathValue}); err != nil {
			return fmt.Errorf("path field %q: %w", field.name, err)
		}
	}
	return nil
}

// paramNameAt returns the recovered name for a parameter, or an empty string
// when no name is available. Route generation rejects missing names for every
// parameter class that requires request-data lookup.
func paramNameAt(names []string, index int) string {
	if index < 0 || index >= len(names) {
		return empty
	}
	return names[index]
}

// hasNonWhitespace reports whether data holds at least one byte beyond JSON
// whitespace (space, tab, carriage return or newline). Like TrimSpace, the scan
// is allocation-free and does not copy data; the difference is that TrimSpace
// also treats Unicode whitespace as blank, while JSON does not.
func hasNonWhitespace(data []byte) bool {
	return bytes.ContainsFunc(data, func(r rune) bool {
		return r != ' ' && r != '\t' && r != '\n' && r != '\r'
	})
}

// isJSONMediaType reports whether a parsed media type is JSON — the exact
// application/json or a structured suffix such as application/vnd.api+json.
func isJSONMediaType(mediaType string) bool {
	return mediaType == applicationJson ||
		(strings.HasPrefix(mediaType, applicationPrefix) && strings.HasSuffix(mediaType, plusSignJson))
}
