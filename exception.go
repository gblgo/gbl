// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"encoding/json"
	"net/http"
	"reflect"
	"runtime/debug"
	"strconv"
)

// HTTPStatus is the status code a PanicProcessor returns alongside its payload.
// A distinct named type, it documents intent at the hook boundary.
type HTTPStatus int

// PanicProcessor renders panics reaching the outer request boundary only while
// the response is uncommitted and unhijacked, excluding HTTP aborts and local SSE
// serialization recovery.
// The body is any supported payload (string, error, struct, map, ...).
// Within this scope it owns rendering even genuine crashes and must avoid
// leaking internal error details to the client.
type PanicProcessor func(err any) (any, HTTPStatus)

// RegisterPanicProcessor installs PanicProcessor on the default engine, with the
// same outer-boundary, uncommitted/unhijacked scope and disclosure responsibility.
// It is an assembling decision and panics once Run is claimed.
func RegisterPanicProcessor(p PanicProcessor) {
	defaultEngine.setPanicProcessor(p)
}

// setPanicProcessor installs the panic renderer on this engine.
func (e *engine) setPanicProcessor(p PanicProcessor) {
	defer e.assertAssembling("RegisterPanicProcessor")()
	e.panicProcessor = p
}

// responseAbort carries framework-controlled status and client-safe text for
// an early-exit panic. Unmatched routes write fixed responses directly.
// Without a custom PanicProcessor, other recovered values are unexpected crashes
// answered with a generic 500 only while the response remains replaceable.
type responseAbort struct {
	// status is the client-safe HTTP status code
	status int
	// body is the client-safe response text
	body string
}

// abort raises an internal responseAbort panic. Every framework-generated halt
// uses this form so the value is recognized as displayable rather than a crash.
func abort(status int, body string) {
	panic(responseAbort{status: status, body: body})
}

// typeRecognitionError is the fixed fallback body written when errorWriteback
// cannot safely render a value, including a panicking Error method.
var typeRecognitionError = []byte("Reflection Type Identification Exception")

// errorWriteback renders a panic payload as response bytes, choosing the form by
// its reflected kind.
func errorWriteback(err any) ([]byte, string) {
	return errorWritebackDepth(err, 0)
}

// errorWritebackDepth bounds recursive pointer/interface rendering.
func errorWritebackDepth(err any, depth int) ([]byte, string) {
	// A nil payload renders as an empty body: a PanicProcessor may deliberately
	// answer with no content, and reflection on nil would otherwise fall into
	// the unrecognized-kind default and emit the fixed error text.
	if err == nil {
		return []byte(empty), textPlainCharset
	}

	// A value implementing error is written back as its message. Reflection
	// instead walks the concrete type, and the usual errors.New and fmt.Errorf
	// values consist entirely of unexported fields, so the client would receive
	// an empty object with no information at all. Keeping the message plain also
	// matches the 404, 405 and 501 replies the framework generates itself.
	if e, ok := err.(error); ok {
		value := reflect.ValueOf(e)
		switch value.Kind() {
		case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
			reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
			if value.IsNil() {
				return []byte(empty), textPlainCharset
			}
		default:
			// Other kinds cannot be nil.
		}
		return []byte(safeErrorMessage(e)), textPlainCharset
	}

	val := reflect.ValueOf(err)
	if isByteSliceValue(val) {
		// A byte slice is already a rendered body, exactly as the normal return
		// path treats it, so it must not be re-encoded as a JSON base64 string.
		return val.Bytes(), textPlainCharset
	}
	switch val.Kind() {
	case reflect.Struct, reflect.Map, reflect.Array, reflect.Slice:
		data, marshalErr := json.Marshal(val.Interface())
		if marshalErr != nil {
			return typeRecognitionError, textPlainCharset
		}
		return data, applicationJsonCharset
	case reflect.String:
		return []byte(val.String()), textPlainCharset
	case reflect.Pointer:
		if depth >= maxResponseDerefDepth {
			return typeRecognitionError, textPlainCharset
		}
		// A nil pointer has no element to unwrap.
		if val.IsNil() {
			return []byte(empty), textPlainCharset
		}
		elem := val.Elem()
		if isByteSliceValue(elem) {
			return elem.Bytes(), textPlainCharset
		}
		switch elem.Kind() {
		case reflect.Struct, reflect.Map, reflect.Array, reflect.Slice:
			data, marshalErr := json.Marshal(err)
			if marshalErr != nil {
				return typeRecognitionError, textPlainCharset
			}
			return data, applicationJsonCharset
		default:
			// Other kinds continue through pointer unwrapping.
		}
		return errorWritebackDepth(elem.Interface(), depth+1)
	case reflect.Bool:
		return strconv.AppendBool(nil, val.Bool()), textPlainCharset
	case reflect.Float32, reflect.Float64:
		return strconv.AppendFloat(nil, val.Float(), 'f', -1, val.Type().Bits()), textPlainCharset
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.AppendInt(nil, val.Int(), 10), textPlainCharset
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.AppendUint(nil, val.Uint(), 10), textPlainCharset
	case reflect.Complex64, reflect.Complex128:
		return []byte(strconv.FormatComplex(val.Complex(), 'f', -1, val.Type().Bits())), textPlainCharset
	default:
		return typeRecognitionError, textPlainCharset
	}
}

// errorMediaType infers the intended representation without serializing a
// body-forbidden payload; it cannot predict encoding-error plain-text fallback.
func errorMediaType(err any) string {
	return errorMediaTypeDepth(err, 0)
}

// isByteSliceValue reports whether val already holds rendered bytes, which the
// normal return path writes verbatim as plain text.
func isByteSliceValue(val reflect.Value) bool {
	return val.Kind() == reflect.Slice && val.Type().Elem().Kind() == reflect.Uint8
}

// errorMediaTypeDepth chooses an error representation through bounded pointer
// traversal.
func errorMediaTypeDepth(err any, depth int) string {
	if err == nil {
		return textPlainCharset
	}
	if _, ok := err.(error); ok {
		return textPlainCharset
	}
	value := reflect.ValueOf(err)
	if isByteSliceValue(value) {
		return textPlainCharset
	}
	switch value.Kind() {
	case reflect.Struct, reflect.Map, reflect.Array, reflect.Slice:
		return applicationJsonCharset
	case reflect.Pointer:
		if value.IsNil() || depth >= maxResponseDerefDepth {
			return textPlainCharset
		}
		return errorMediaTypeDepth(value.Elem().Interface(), depth+1)
	default:
		return textPlainCharset
	}
}

// safeErrorMessage contains ordinary Error panics but propagates HTTP aborts.
func safeErrorMessage(err error) (message string) {
	panicked := true
	defer func() {
		if panicked {
			recovered := recover()
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			message = string(typeRecognitionError)
		}
	}()
	message = err.Error()
	panicked = false
	return message
}

// writeResponseAbort renders a framework-controlled halt during request-level
// panic recovery. Middleware that recovers the halt itself owns the response.
func (e *engine) writeResponseAbort(rw responseWriter, halt responseAbort) {
	e.writeAbortBytes(rw, halt.status, []byte(halt.body))
}

// writeAbortBytes preserves committed responses and removes stale metadata
// before rendering either a controlled abort or a fixed routing error.
func (e *engine) writeAbortBytes(rw responseWriter, status int, body []byte) {
	if rw.hijacked() || rw.flushed() || rw.written() {
		return
	}
	// A recorded status is still replaceable until the response is committed.
	header := rw.Header()
	resetRepresentationHeadersForStatus(header, status)
	header[contentType] = []string{textPlainCharset}
	rw.replaceStatus(status)
	rw.writeHeader()
	if bodyAllowedForStatus(status) {
		writeResponseBody(e.logger, rw, body)
	}
}

// writeGeneric500 emits the fixed fallback response unless rendering already
// committed the response or transferred connection ownership.
func (e *engine) writeGeneric500(rw responseWriter) {
	if rw.hijacked() || rw.flushed() || rw.written() {
		return
	}
	resetRepresentationHeaders(rw.Header())
	rw.Header().Set(contentType, textPlainCharset)
	rw.replaceStatus(http.StatusInternalServerError)
	rw.writeHeader()
	writeResponseBody(e.logger, rw, []byte(http.StatusText(http.StatusInternalServerError)))
}

// renderPanic owns all user-visible panic rendering. Its caller provides one
// recovery boundary so a failing hook or payload cannot escape request handling.
func (e *engine) renderPanic(rw responseWriter, err any) {
	// Once a panic processor is registered it owns rendering entirely, for
	// displayable aborts and genuine crashes alike.
	if e.panicProcessor != nil {
		payload, httpStatus := e.panicProcessor(err)
		// The hook is user code, so its status is not trusted: only final response
		// statuses are meaningful here. Protocol switches belong to an explicit
		// Upgrade/Hijack flow, not panic rendering.
		code := int(httpStatus)
		if code < http.StatusOK || code > 999 {
			code = http.StatusInternalServerError
		}
		resetRepresentationHeadersForStatus(rw.Header(), code)
		if !bodyAllowedForStatus(code) {
			rw.Header().Set(contentType, errorMediaType(payload))
			rw.replaceStatus(code)
			rw.writeHeader()
			return
		}
		body, mediaType := errorWriteback(payload)
		rw.Header().Set(contentType, mediaType)
		rw.replaceStatus(code)
		rw.writeHeader()
		writeResponseBody(e.logger, rw, body)
		return
	}

	// An explicit halt carries its own client-safe status and message.
	if halt, ok := err.(responseAbort); ok {
		e.writeResponseAbort(rw, halt)
		return
	}

	// Everything else is unexpected: log the full detail, hide it from the
	// client behind a generic 500.
	e.logRecoveredPanic(err)
	e.writeGeneric500(rw)
}

// catchRuntimePanic handles panics recovered at the outer request boundary.
// HTTP aborts propagate to net/http without framework logging or response rendering.
// A nil value is still a panic when GODEBUG=panicnil=1 is enabled.
// Committed or hijacked responses are preserved. For uncommitted, unhijacked
// responses, only framework aborts or registered PanicProcessor payloads are
// rendered; other values are logged server-side and answered with a generic 500
// so internal details never leak.
func (e *engine) catchRuntimePanic(rw responseWriter, err any) {
	if err == http.ErrAbortHandler {
		panic(err)
	}
	if rw.hijacked() || (rw.flushed() && !rw.written()) {
		if _, ok := err.(responseAbort); !ok {
			e.logRecoveredPanic(err)
		}
		return
	}

	// A write attempt has already committed the status; log unexpected panics
	// without rewriting the response. writeHeader is idempotent here.
	if rw.written() {
		if _, ok := err.(responseAbort); !ok {
			e.logRecoveredPanic(err)
		}
		rw.writeHeader()
		return
	}

	panicked := true
	defer func() {
		if panicked {
			recovered := recover()
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			e.logger.Error("panic rendering panicked", "original", err,
				"render_error", recovered, "stack", string(debug.Stack()))
			e.writeGeneric500(rw)
		}
	}()
	e.renderPanic(rw, err)
	panicked = false
}

// logRecoveredPanic records an unexpected panic without exposing it.
//
// It routes through the engine Logger so the sink honors SetLogger; the
// recovered value and the goroutine stack are recorded as structured fields so a
// leak-free 500 stays debuggable in any backend.
func (e *engine) logRecoveredPanic(err any) {
	e.logger.Error("recovered panic", "error", err, "stack", string(debug.Stack()))
}
