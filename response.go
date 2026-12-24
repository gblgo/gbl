// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"sync"
)

// Response serialization renders a handler return value into the bytes the
// pipeline writes.

// responseBufferPool recycles the buffer used to serialize handler return values,
// so a request reuses one backing array instead of allocating fresh bytes every time.
var responseBufferPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// maxPooledResponseCapacity is the largest serialized response buffer retained by the pool.
const maxPooledResponseCapacity = 1 << 20

// maxResponseDerefDepth bounds cyclic or pathological pointer/interface chains.
const maxResponseDerefDepth = 64

// releaseResponseBuffer resets and pools a buffer unless its capacity is too
// large to retain safely. Reset hides prior response bytes from later users of
// the buffer but does not erase the backing array; this avoids a full-buffer
// clearing pass on every response.
func releaseResponseBuffer(buf *bytes.Buffer) {
	if buf.Cap() > maxPooledResponseCapacity {
		return
	}
	buf.Reset()
	responseBufferPool.Put(buf)
}

// responseErrorType identifies values rendered through their Error message.
var responseErrorType = reflect.TypeFor[error]()

// convertToBuffer renders a handler return value into buf and returns the media
// type that matches the rendered bytes. Byte slices pass through, strings and
// scalars are plain text, errors use their message, composites are JSON, and nil
// pointers or interfaces become an empty plain-text body.
func convertToBuffer(buf *bytes.Buffer, val reflect.Value) (string, error) {
	// The built-in string cannot implement error. Named strings still need
	// the full type checks below for a possible Error method.
	if val.IsValid() && val.Type() == reflect.TypeFor[string]() {
		buf.WriteString(val.String())
		return textPlainCharset, nil
	}
	return convertToBufferDepth(buf, val, 0)
}

// encodeJSONBuffer writes compact JSON directly into the pooled response buffer.
// Encoder appends one newline on success, which is removed to preserve Marshal output.
func encodeJSONBuffer(buf *bytes.Buffer, value any) error {
	if err := json.NewEncoder(buf).Encode(value); err != nil {
		return err
	}
	buf.Truncate(buf.Len() - 1)
	return nil
}

// convertToBufferDepth renders one value while bounding pointer/interface walks.
func convertToBufferDepth(buf *bytes.Buffer, val reflect.Value, depth int) (string, error) {
	if !val.IsValid() {
		return textPlainCharset, nil
	}

	jsonValue := val
	for val.Kind() == reflect.Interface || val.Kind() == reflect.Pointer {
		if depth >= maxResponseDerefDepth {
			return empty, fmt.Errorf("response value exceeds maximum pointer depth")
		}
		depth++
		if val.IsNil() {
			return textPlainCharset, nil
		}
		if val.Kind() == reflect.Interface {
			elem := val.Elem()
			if elem.Kind() == reflect.Pointer && elem.IsNil() {
				return textPlainCharset, nil
			}
		}
		if val.Type().Implements(responseErrorType) {
			buf.WriteString(val.Interface().(error).Error())
			return textPlainCharset, nil
		}
		val = val.Elem()
	}

	if val.Type().Implements(responseErrorType) {
		buf.WriteString(val.Interface().(error).Error())
		return textPlainCharset, nil
	}

	// Reuse stack storage for scalar formatting; buf.Write copies it immediately.
	var number [64]byte
	if writeScalarBuffer(buf, val, number[:0]) {
		return textPlainCharset, nil
	}
	switch val.Kind() {
	case reflect.Slice:
		if val.Type().Elem().Kind() == reflect.Uint8 {
			buf.Write(val.Bytes())
			return textPlainCharset, nil
		}
		if err := encodeJSONBuffer(buf, jsonValue.Interface()); err != nil {
			return empty, err
		}
		return applicationJsonCharset, nil
	case reflect.Array, reflect.Map, reflect.Struct:
		if err := encodeJSONBuffer(buf, jsonValue.Interface()); err != nil {
			return empty, err
		}
		return applicationJsonCharset, nil
	default:
		return empty, fmt.Errorf("unsupported response type: %s", val.Type())
	}
}

// writeScalarBuffer formats scalar values to buf using stack storage. Returns true
// if the value was a supported scalar, false otherwise (caller handles other kinds).
func writeScalarBuffer(buf *bytes.Buffer, val reflect.Value, number []byte) bool {
	switch val.Kind() {
	case reflect.String:
		buf.WriteString(val.String())
	case reflect.Bool:
		buf.Write(strconv.AppendBool(number[:0], val.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		buf.Write(strconv.AppendInt(number[:0], val.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		buf.Write(strconv.AppendUint(number[:0], val.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		buf.Write(strconv.AppendFloat(number[:0], val.Float(), 'f', -1, val.Type().Bits()))
	case reflect.Complex64, reflect.Complex128:
		buf.WriteString(strconv.FormatComplex(val.Complex(), 'f', -1, val.Type().Bits()))
	default:
		return false
	}
	return true
}
