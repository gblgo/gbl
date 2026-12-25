// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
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

// injectedParameters combines framework arguments and bound values in signature order.
// Path values override matching inputs. JSON syntax is checked even for path-only calls.
func injectedParameters(c *Context, form url.Values, files filesMap,
	body []byte, jsonMedia bool, params []reflect.Value) error {
	rh := c.rh
	plan := &rh.plan
	names := rh.paramNames
	c.src = nameSources{path: c.pathValues, form: form, files: files}
	src := &c.src
	var formState formBindState

	var fields *pooledJSONFields
	if jsonMedia && len(plan.businessIndexes) > 1 {
		defer func() { releaseJSONFields(fields) }()
	}
	consumed := false
	for i, t := range plan.types {
		name := paramNameAt(names, i)
		switch plan.classes[i] {
		case classContext:
			params[i] = reflect.ValueOf(c)
			continue
		case classRequestHeaders:
			params[i] = reflect.ValueOf(c.request.Header.Clone())
			continue
		case classWriter:
			params[i] = reflect.ValueOf(c.publicWriter(plan.writerNeeds[i]))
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
		case classBind:
			// Name-bound parameters continue to path and body binding below.
		}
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
			if len(plan.businessIndexes) > 1 && fields == nil {
				fields = acquireJSONFields(len(plan.jsonKeys))
				var err error
				fields.duplicates, err = decodeJSONFieldsIntoState(body, plan.jsonKeys, plan.jsonKeyTable, fields.values)
				if err != nil {
					return err
				}
			}
			v, err := bindJSONValue(t, name, body, fields, plan.jsonPlans[i])
			if err == nil && len(rh.jsonPaths) > 0 {
				err = applyJSONPathPlan(rh.jsonPaths[i], v, c.pathValues, &formState)
			}
			if err != nil {
				return fmt.Errorf(jsonParameterErrFormat, name, err)
			}
			consumed = true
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
	// Path values can supply every business parameter. The automatic parser
	// still owns the JSON syntax check even when no decoder was invoked.
	if jsonMedia && !consumed && !json.Valid(body) {
		return invalidJSONBodyError(body)
	}
	return nil
}

// bindJSONValue decodes the full body for a single argument. With multiple
// arguments, only exact top-level members participate, in occurrence order.
func bindJSONValue(t reflect.Type, name string, body []byte, fields *pooledJSONFields, plan jsonArgumentPlan) (reflect.Value, error) {
	if fields != nil {
		if duplicates := fields.duplicates[name]; len(duplicates) > 0 {
			return decodeJSONSequence(t, duplicates, plan.exact)
		}
		raw, found := fields.values[name]
		if !found {
			return reflect.New(t).Elem(), nil
		}
		body = raw
	}
	if plan.exact {
		return plan.decodeExact(t, body)
	}
	return decodeJSON(t, body)
}

// applyJSONPathPlan overlays struct fields after successful JSON decoding and type checks.
func applyJSONPathPlan(plan *jsonPathPlan, value reflect.Value,
	path *pathValueSource, state *formBindState) error {
	if plan == nil {
		return nil
	}
	if plan.err != nil {
		return plan.err
	}
	root, err := jsonPathStructValue(value)
	if err != nil {
		return err
	}
	return applyJSONPathOperations(root, plan.ops, 0, len(plan.ops), path.values, state)
}

// applyJSONPathOperations applies one subtree and charges nested allocations to the
// request's shared form budget. Each end index skips the subtree just visited.
func applyJSONPathOperations(value reflect.Value, ops []jsonPathOperation, start, end int,
	values []string, state *formBindState) error {
	if err := state.allocate(); err != nil {
		return err
	}
	for i := start; i < end; {
		op := &ops[i]
		dst, err := fieldByIndex(value, op.field.index, state)
		if err != nil {
			return err
		}
		if op.slot >= 0 {
			if err := setTextValue(dst, values[op.slot:op.slot+1]); err != nil {
				return fmt.Errorf("path field %q: %w", op.field.name, err)
			}
		} else {
			child, err := jsonPathStructValue(dst)
			if err != nil {
				return err
			}
			if err := applyJSONPathOperations(child, ops, i+1, op.end, values, state); err != nil {
				return err
			}
		}
		i = op.end
	}
	return nil
}

// jsonPathStructValue dereferences value to a struct; pointer allocation is valid
// only after a matching descendant path has been confirmed.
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

// paramNameAt returns the generated name for a parameter, or an empty string
// when no name is available. Route generation rejects missing names for every
// parameter class that requires request-data lookup.
func paramNameAt(names []string, index int) string {
	if index < 0 || index >= len(names) {
		return empty
	}
	return names[index]
}

// isJSONMediaType reports whether a parsed media type is JSON — the exact
// application/json or a structured suffix such as application/vnd.api+json.
func isJSONMediaType(mediaType string) bool {
	return mediaType == applicationJson ||
		(strings.HasPrefix(mediaType, applicationPrefix) && strings.HasSuffix(mediaType, plusSignJson))
}
