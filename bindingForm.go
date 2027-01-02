// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"time"
)

// This file holds form/query sources, reflection form binding, uploaded
// file headers, and scalar text conversion.

// errRecursivePointerType marks exceeded pointer depth in every binder path.
// The wrapped error text is "recursive pointer type: %s", and callers can match
// the cause with errors.Is.
var errRecursivePointerType = errors.New("recursive pointer type")

// nameSources bundles the three by-name request sources a binder reads. It
// lives inside the pooled Context, so priming it costs no allocation. Lookups
// are exact: the request key must equal the bind name byte-for-byte. Struct
// fields without tags lowercase only their first rune; explicit tag names are
// retained, and the request data itself is never transformed.
type nameSources struct {
	// path holds matched path parameters in compiled order.
	path *pathValueSource
	// form holds query and body form values
	form url.Values
	// files holds multipart file headers by field name
	files filesMap
}

// pathGet looks up an exact path-parameter name.
func (s *nameSources) pathGet(name string) (string, bool) {
	if s.path == nil {
		return empty, false
	}
	for i, param := range s.path.params {
		if param == name {
			return s.path.values[i], true
		}
	}
	return empty, false
}

// formGet looks up an exact query or form key.
func (s *nameSources) formGet(name string) ([]string, bool) {
	v, ok := s.form[name]
	return v, ok
}

// has reports whether any request source carries name directly. Recursive
// pointer allocation probes individual leaf fields rather than inferring data
// from the outer struct parameter name.
func (s *nameSources) has(name string) bool {
	if _, ok := s.pathGet(name); ok {
		return true
	}
	if _, ok := s.form[name]; ok {
		return true
	}
	_, ok := s.files[name]
	return ok
}

// filesGet looks up an exact multipart field name.
func (s *nameSources) filesGet(name string) ([]*multipart.FileHeader, bool) {
	v, ok := s.files[name]
	return v, ok
}

// lookupString finds a map value by exact key. It serves one-off lookups outside
// the binding path (Context.PathParam); request keys are matched verbatim.
func lookupString(values map[string]string, name string) (string, bool) {
	value, ok := values[name]
	return value, ok
}

// bindFormParameterState binds a fresh value of type t using the supplied state.
func bindFormParameterState(
	t reflect.Type,
	name string,
	src *nameSources,
	state *formBindState,
) (reflect.Value, error) {
	result := reflect.New(t).Elem()
	if err := bindFormParameterInto(result, name, src, 0, state); err != nil {
		return reflect.Value{}, err
	}
	return result, nil
}

// formBindState tracks the struct types on the current form-binding branch.
// The inline stack avoids a per-request map while still distinguishing repeated
// sibling fields (which are popped) from an actual recursive type cycle.
type formBindState struct {
	// active holds the struct types on the current binding branch.
	active [maxTypePointerDepth]reflect.Type
	// size is the number of active entries.
	size int
	// allocations bounds eager struct and pointer construction per request.
	allocations int
}

// contains reports whether t is already active on the current branch.
func (s *formBindState) contains(t reflect.Type) bool {
	return slices.Contains(s.active[:s.size], t)
}

// push adds t to the active branch and rejects excessive nesting.
func (s *formBindState) push(t reflect.Type) error {
	if s.size >= len(s.active) {
		return fmt.Errorf("struct nesting exceeds %d levels", len(s.active))
	}
	s.active[s.size] = t
	s.size++
	return nil
}

// allocate records one eager form value and rejects explosive request-time trees.
func (s *formBindState) allocate() error {
	s.allocations++
	if s.allocations > maxFormPointerExpansion {
		return fmt.Errorf("form pointer expansion exceeds %d nodes", maxFormPointerExpansion)
	}
	return nil
}

// pop removes the most recently active struct type.
func (s *formBindState) pop() {
	s.size--
	s.active[s.size] = nil
}

// hasStructLeafSource reports whether any non-struct or file field reachable
// from t has request data. Recursive back-edges are ignored on the active branch;
// the actual binder still uses state.contains to stop the resulting object walk.
func hasStructLeafSource(t reflect.Type, src *nameSources,
	state *formBindState) (bool, error) {
	t, ok := derefType(t)
	if !ok || t.Kind() != reflect.Struct || state.contains(t) {
		return false, nil
	}
	if state.size >= len(state.active) {
		return false, fmt.Errorf("struct nesting exceeds %d levels", len(state.active))
	}
	// An empty source cannot match any leaf, so avoid walking recursive models.
	if (src.path == nil || len(src.path.values) == 0) && len(src.form) == 0 && len(src.files) == 0 {
		return false, nil
	}
	return hasStructLeafSourceFields(t, src, state)
}

// hasStructLeafSourceFields walks a non-empty source without repeating the
// top-level emptiness check at every recursive edge.
func hasStructLeafSourceFields(t reflect.Type, src *nameSources,
	state *formBindState) (bool, error) {
	if state.contains(t) {
		return false, nil
	}
	if err := state.push(t); err != nil {
		return false, err
	}
	defer state.pop()

	for _, field := range structFieldsOf(t) {
		if isFileHeaderType(field.typ) {
			if _, exists := src.filesGet(field.name); exists {
				return true, nil
			}
			continue
		}
		fieldType, ok := derefType(field.typ)
		if !ok {
			continue
		}
		if textObject(fieldType) {
			present, err := hasStructLeafSourceFields(fieldType, src, state)
			if err != nil || present {
				return present, err
			}
			continue
		}
		if src.has(field.name) {
			return true, nil
		}
	}
	return false, nil
}

// bindFormParameterInto writes a bound value directly into an existing destination.
// Pointer chains are depth-bounded, and recursive struct pointers are allocated
// only when a reachable leaf field has request data. Missing non-recursive struct
// pointers retain their zero-value allocation semantics.
func bindFormParameterInto(dst reflect.Value, name string, src *nameSources, depth int,
	state *formBindState) error {
	t := dst.Type()
	if isFileHeaderType(t) {
		headers, _ := src.filesGet(name)
		value, _ := bindFileHeaders(t, headers)
		dst.Set(value)
		return nil
	}

	if t.Kind() == reflect.Pointer {
		if depth >= maxTypePointerDepth {
			return fmt.Errorf("%w: %s", errRecursivePointerType, t)
		}
		if terminal, ok := derefType(t); ok && terminal.Kind() == reflect.Struct &&
			isRecursiveStruct(terminal) {
			if state.contains(terminal) {
				dst.SetZero()
				return nil
			}
			hasLeaf, err := hasStructLeafSource(terminal, src, state)
			if err != nil {
				return err
			}
			if !hasLeaf {
				dst.SetZero()
				return nil
			}
		}
		if _, ok := src.pathGet(name); !ok {
			if _, ok = src.formGet(name); !ok && !selfDescribing(t) {
				dst.SetZero()
				return nil
			}
		}
		if terminal, ok := derefType(t); ok && terminal.Kind() == reflect.Struct {
			if err := state.allocate(); err != nil {
				return err
			}
		}
		if dst.IsNil() {
			dst.Set(reflect.New(t.Elem()))
		}
		return bindFormParameterInto(dst.Elem(), name, src, depth+1, state)
	}

	if textObject(t) {
		return bindStructFieldsInto(dst, structFieldsOf(t), src, state)
	}

	values, _ := src.formGet(name)
	if t.Kind() == reflect.Array || t.Kind() == reflect.Slice {
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			if len(values) == 0 {
				dst.SetZero()
				return nil
			}
			data := values[0]
			dst.SetBytes([]byte(data))
			return nil
		}
		if len(values) == 0 {
			dst.SetZero()
			return nil
		}
		// A single copy owns the string headers beyond the form's pool lifetime.
		// Named element types still need field-by-field conversion.
		if t.Kind() == reflect.Slice && t.Elem() == reflect.TypeFor[string]() {
			dst.Set(reflect.ValueOf(slices.Clone(values)))
			return nil
		}
		if t.Kind() == reflect.Array {
			if len(values) != t.Len() {
				return fmt.Errorf("array requires %d values, got %d", t.Len(), len(values))
			}
		} else {
			dst.Set(reflect.MakeSlice(t, len(values), len(values)))
		}
		for i, text := range values {
			if err := setTextValue(dst.Index(i), []string{text}); err != nil {
				return fmt.Errorf("%s index %d: %w", t.Kind(), i, err)
			}
		}
		return nil
	}
	return setTextValue(dst, values)
}

// fieldByIndex resolves a promoted field path and allocates nil embedded pointers.
func fieldByIndex(root reflect.Value, index []int, state *formBindState) (reflect.Value, error) {
	current := root
	for _, position := range index[:len(index)-1] {
		next := current.Field(position)
		if next.Kind() == reflect.Pointer {
			if next.IsNil() {
				if err := state.allocate(); err != nil {
					return reflect.Value{}, err
				}
				next.Set(reflect.New(next.Type().Elem()))
			}
			next = next.Elem()
		}
		current = next
	}
	return current.Field(index[len(index)-1]), nil
}

// bindStructFieldsState allocates one root value and binds fields directly into it.
func bindStructFieldsState(t reflect.Type, fields []structField, src *nameSources,
	state *formBindState) (reflect.Value, error) {
	result := reflect.New(t).Elem()
	if err := bindStructFieldsInto(result, fields, src, state); err != nil {
		return reflect.Value{}, err
	}
	return result, nil
}

// bindStructFieldsInto binds nested fields without allocating temporary field values.
// Path values override text leaves; file fields keep their upload binding.
func bindStructFieldsInto(result reflect.Value, fields []structField, src *nameSources,
	state *formBindState) error {
	t := result.Type()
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
		dst, err := fieldByIndex(result, field.index, state)
		if err != nil {
			return err
		}
		terminal, ok := derefType(field.typ)
		pathLeaf := !ok || !textObject(terminal)
		if pathValue, ok := src.pathGet(field.name); ok && pathLeaf && !isFileHeaderType(dst.Type()) {
			if err := setTextValue(dst, []string{pathValue}); err != nil {
				return fmt.Errorf("path field %q: %w", field.name, err)
			}
			continue
		}
		if err := bindFormParameterInto(dst, field.name, src, 0, state); err != nil {
			return fmt.Errorf("field %q: %w", field.name, err)
		}
	}
	return nil
}

// isFileHeaderType reports whether t is one of the four accepted file
// parameter shapes: multipart.FileHeader, *multipart.FileHeader,
// []*multipart.FileHeader or []multipart.FileHeader.
func isFileHeaderType(t reflect.Type) bool {
	return t == fileHeaderType || t == fileHeaderPtr || t == fileHeaderPs || t == fileHeaderSlice
}

// bindFileHeaders converts the looked-up file headers into the exact shape the
// handler parameter asks for, taking the first upload for single-value types.
func bindFileHeaders(t reflect.Type, headers []*multipart.FileHeader) (reflect.Value, error) {
	switch t {
	case fileHeaderPtr:
		if len(headers) == 0 {
			return reflect.Zero(t), nil
		}
		return reflect.ValueOf(headers[0]), nil
	case fileHeaderType:
		if len(headers) == 0 {
			return reflect.Zero(t), nil
		}
		return reflect.ValueOf(*headers[0]), nil
	case fileHeaderPs:
		return reflect.ValueOf(slices.Clone(headers)), nil
	case fileHeaderSlice:
		if len(headers) == 0 {
			return reflect.Zero(t), nil
		}
		result := make([]multipart.FileHeader, len(headers))
		for i, header := range headers {
			if header != nil {
				result[i] = *header
			}
		}
		return reflect.ValueOf(result), nil
	default:
		return reflect.Value{}, fmt.Errorf("unsupported file parameter type: %s", t)
	}
}

// bindTextValue converts one path segment into a scalar, byte slice (or pointer
// to either) of type t. A path segment is a single string, so a slice or array
// parameter is rejected at startup rather than bound here.
func bindTextValue(t reflect.Type, values []string) (reflect.Value, error) {
	return bindTextValueDepth(t, values, 0)
}

// bindTextValueDepth bounds pointer recursion for path and scalar binding.
func bindTextValueDepth(t reflect.Type, values []string, depth int) (reflect.Value, error) {
	if len(values) == 0 {
		return reflect.New(t).Elem(), nil
	}
	if t.Kind() == reflect.Pointer && depth >= maxTypePointerDepth {
		return reflect.Value{}, fmt.Errorf("%w: %s", errRecursivePointerType, t)
	}
	result := reflect.New(t).Elem()
	if err := setTextValueDepth(result, values, depth); err != nil {
		return reflect.Value{}, err
	}
	return result, nil
}

// setTextValue writes a scalar, byte slice or pointer to either directly into an
// existing field.
func setTextValue(dst reflect.Value, values []string) error {
	return setTextValueDepth(dst, values, 0)
}

// setTextValueDepth uses the supplied destination directly, avoiding a temporary
// reflection value for every struct field.
func setTextValueDepth(dst reflect.Value, values []string, depth int) error {
	if dst.Kind() == reflect.Pointer {
		if depth >= maxTypePointerDepth {
			return fmt.Errorf("%w: %s", errRecursivePointerType, dst.Type())
		}
		if len(values) == 0 {
			dst.SetZero()
			return nil
		}
		if dst.IsNil() {
			dst.Set(reflect.New(dst.Type().Elem()))
		}
		return setTextValueDepth(dst.Elem(), values, depth+1)
	}
	if len(values) == 0 {
		dst.SetZero()
		return nil
	}

	value := values[0]
	if dst.Type() == textTimeType {
		return dst.Addr().Interface().(*time.Time).UnmarshalText([]byte(value))
	}
	switch dst.Kind() {
	case reflect.String:
		dst.SetString(value)
	case reflect.Bool:
		v, err := strconv.ParseBool(value)
		if err != nil {
			return err
		}
		dst.SetBool(v)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v, err := strconv.ParseInt(value, 10, dst.Type().Bits())
		if err != nil {
			return err
		}
		dst.SetInt(v)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v, err := strconv.ParseUint(value, 10, dst.Type().Bits())
		if err != nil {
			return err
		}
		dst.SetUint(v)
	case reflect.Float32, reflect.Float64:
		v, err := strconv.ParseFloat(value, dst.Type().Bits())
		if err != nil {
			return err
		}
		dst.SetFloat(v)
	case reflect.Complex64, reflect.Complex128:
		v, err := strconv.ParseComplex(value, dst.Type().Bits())
		if err != nil {
			return err
		}
		dst.SetComplex(v)
	case reflect.Slice:
		if dst.Type().Elem().Kind() != reflect.Uint8 {
			return fmt.Errorf("unsupported parameter type: %s", dst.Type())
		}
		dst.SetBytes([]byte(value))
	default:
		return fmt.Errorf("unsupported parameter type: %s", dst.Type())
	}
	return nil
}
