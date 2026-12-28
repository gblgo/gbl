// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"io"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Logger is the minimal, zero-dependency logging contract of gbl. The framework
// routes normal framework events — a recovered panic, a validation failure —
// through the engine Logger; emergency custom-Logger-panic diagnostics bypass it.
// It never binds hard to a specific package. So the destination, the format and
// (where the implementation supports them) the structured fields are all the
// application choice.
//
// Each method takes trailing key/value pairs: msg describes the event, then
// alternating keys and their values. A structured backend such as zap or slog
// can consume them directly, while the default keeps a plain-text shape.
// Implement the interface and install it with SetLogger; a one-line adapter is
// enough. File logging is one such integration: the default logger writes to
// stderr, and an application that wants files installs a Logger that writes there.
// Emergency diagnostics may create files. Logger methods must return promptly and
// must not call back into gbl.Info, gbl.Warn, gbl.Error or gbl.Print. Print writes
// preformatted text without a timestamp or level. Run probes the Warn and Error
// methods of a custom Logger after the banner and before startup Info logging.
// A panic from a custom Logger triggers a best-effort diagnostic with its stage,
// safe panic type/scalar value and stack, then exits with status 1 without running
// pending defers. Concurrent failures wait for the first diagnostic attempt.
type Logger interface {
	// Info reports a routine event with optional key-value pairs.
	Info(msg string, keysAndValues ...any)
	// Warn reports a noteworthy recoverable event with optional key-value pairs.
	Warn(msg string, keysAndValues ...any)
	// Error reports a failure with optional key-value pairs.
	Error(msg string, keysAndValues ...any)
	// Print writes preformatted text without adding a timestamp or level.
	Print(msg string, keysAndValues ...any)
}

// loggerDecorator contains panics from each custom Logger method.
type loggerDecorator struct {
	// logger is the wrapped application logger.
	logger Logger
}

// decorateLogger installs panic containment around a custom logger.
func decorateLogger(logger Logger) Logger {
	return &loggerDecorator{logger: logger}
}

// recoverPanic uses the completion marker to distinguish panic(nil) under
// GODEBUG=panicnil=1; recover must stay directly inside this deferred method.
func (l *loggerDecorator) recoverPanic(stage string, panicked *bool) {
	if !*panicked {
		return
	}
	recovered := recover()
	loggerFailureStateMu.Lock()
	if loggerFailureReporting {
		done := loggerFailureDone
		loggerFailureStateMu.Unlock()
		<-done
		os.Exit(1)
	}
	done := make(chan struct{})
	loggerFailureDone = done
	loggerFailureReporting = true
	loggerFailureStateMu.Unlock()

	// Concurrent failures wait for the first diagnostic before any of them exits.
	defer func() {
		loggerFailureStateMu.Lock()
		loggerFailureReporting = false
		loggerFailureDone = nil
		loggerFailureStateMu.Unlock()
	}()
	func() {
		defer close(done)
		reportLoggerFailure(newLoggerFailure(stage, recovered))
	}()
	os.Exit(1)
}

// Info forwards one info event through the panic-containment boundary.
func (l *loggerDecorator) Info(msg string, keysAndValues ...any) {
	panicked := true
	defer l.recoverPanic("info", &panicked)
	l.logger.Info(msg, keysAndValues...)
	panicked = false
}

// Warn forwards one warning through the panic-containment boundary.
func (l *loggerDecorator) Warn(msg string, keysAndValues ...any) {
	panicked := true
	defer l.recoverPanic("warn", &panicked)
	l.logger.Warn(msg, keysAndValues...)
	panicked = false
}

// Error forwards one error event through the panic-containment boundary.
func (l *loggerDecorator) Error(msg string, keysAndValues ...any) {
	panicked := true
	defer l.recoverPanic("error", &panicked)
	l.logger.Error(msg, keysAndValues...)
	panicked = false
}

// Print forwards preformatted text through the panic-containment boundary.
func (l *loggerDecorator) Print(msg string, keysAndValues ...any) {
	panicked := true
	defer l.recoverPanic("print", &panicked)
	l.logger.Print(msg, keysAndValues...)
	panicked = false
}

// probeLogger verifies the warn and error paths of an installed custom logger.
// It emits two self-test records — one WARN and one ERROR — into the third-party
// Logger installed by SetLogger, and each record states in its own text that it
// only exercises that Logger and reports no real warning or failure. An alerting
// Logger must therefore tolerate them at every startup. The default stdLogger is
// never probed.
func (e *engine) probeLogger() {
	if !e.loggerCustom.Load() {
		return
	}
	logger := e.logger
	logger.Warn("gbl logger self-test: this WARN record only verifies the third-party " +
		"Logger installed by SetLogger; it is a test statement, not a warning")
	if e.shutdownStarted.Load() {
		return
	}
	logger.Error("gbl logger self-test: this ERROR record only verifies the third-party " +
		"Logger installed by SetLogger; it is a test statement, not a failure")
}

// stdLogger is the default Logger and a deliberate development aid: it prints
// only to the console (with level tinting on a real terminal) and offers no
// files, rotation or routing — an application that integrates a real logging
// component replaces it through SetLogger.
//
// It writes through a private *log.Logger rather than the standard library
// package-level logger, which keeps framework and application output isolated.
// Application calls to log.SetOutput and log.SetFlags never move or restyle
// framework lines, and the framework never captures application log.Println
// output. The private logger sits on a level-tinting writer over os.Stderr, so
// framework lines keep the familiar date/time prefix without polluting the
// global logger. Sending framework logs somewhere else has exactly one path:
// install a Logger with SetLogger.
type stdLogger struct {
	// l is the private standard-library logger
	l *log.Logger
	// raw is the unfiltered console sink used by Print.
	raw io.Writer
	// mu serializes level records and preformatted Print frames at the sink.
	mu sync.Mutex
}

// newStdLogger decides tinting once from terminal detection, VT support, TERM=dumb and nonempty NO_COLOR.
// It runs while the package-level engine is initialized, so both environment
// variables are read before main starts: setting NO_COLOR or TERM from main has
// no effect on the default logger. An explicit SetLogger takes precedence
// over automatic logger selection during Boot preparation.
func newStdLogger() *stdLogger {
	raw := os.Stderr
	return &stdLogger{l: log.New(consoleWriter(raw), "", log.LstdFlags), raw: raw}
}

// Info logs a routine event at INFO level with optional key-value pairs.
func (s *stdLogger) Info(msg string, kv ...any) { s.emit("INFO", msg, kv) }

// Warn logs a noteworthy but recoverable event at WARN level.
func (s *stdLogger) Warn(msg string, kv ...any) { s.emit("WARN", msg, kv) }

// Error logs a failure at ERROR level.
func (s *stdLogger) Error(msg string, kv ...any) { s.emit("ERROR", msg, kv) }

// Print writes preformatted text without adding a timestamp or level. It uses
// the raw sink so user text that resembles a level label is never tinted.
func (s *stdLogger) Print(msg string, kv ...any) {
	line := logPlainLine(msg, kv)
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasSuffix(line, "\n") {
		_, _ = fmt.Fprint(s.raw, line)
	} else {
		_, _ = fmt.Fprintln(s.raw, line)
	}
}

// emit renders level, message, and key-value fields, then writes through the private
// logger. The logger flags are pinned to date/time, so no file/line is printed.
// All levels share the one logger because log itself is level-free; the label
// preserves the distinction for readers.
func (s *stdLogger) emit(level, msg string, kv []any) {
	line := logLine(level, msg, kv)
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.l.Output(3, line)
}

// logLine assembles the plain-text form. Pairs print as key=value; a dangling
// trailing value (odd count) is appended bare so no information is dropped.
func logLine(level, msg string, kv []any) string {
	var b strings.Builder
	b.Grow(len(level) + len(msg) + len(kv)*8)
	appendLogString(&b, level)
	b.WriteByte(' ')
	appendLogString(&b, msg)
	appendLogPairs(&b, kv)
	return b.String()
}

// logPlainLine assembles preformatted text and optional pairs without a level prefix.
func logPlainLine(msg string, kv []any) string {
	var b strings.Builder
	b.Grow(len(msg) + len(kv)*8)
	b.WriteString(msg)
	appendLogPairs(&b, kv)
	return b.String()
}

// appendLogPairs appends alternating keys and values, retaining a dangling final value.
func appendLogPairs(b *strings.Builder, kv []any) {
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteByte(' ')
		appendLogValue(b, kv[i])
		b.WriteByte('=')
		appendLogValue(b, kv[i+1])
	}
	if len(kv)%2 == 1 {
		b.WriteByte(' ')
		appendLogValue(b, kv[len(kv)-1])
	}
}

// appendLogValue avoids interface formatting allocations for common scalar
// values and delegates other types to fmt.Sprint, including its typed-nil and
// panic-recovery behavior.
func appendLogValue(b *strings.Builder, value any) {
	var number [64]byte
	switch v := value.(type) {
	case nil:
		b.WriteString("<nil>")
	case string:
		appendLogFieldString(b, v)
	case time.Duration:
		appendLogString(b, v.String())
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case int:
		b.Write(strconv.AppendInt(number[:0], int64(v), 10))
	case int8:
		b.Write(strconv.AppendInt(number[:0], int64(v), 10))
	case int16:
		b.Write(strconv.AppendInt(number[:0], int64(v), 10))
	case int32:
		b.Write(strconv.AppendInt(number[:0], int64(v), 10))
	case int64:
		b.Write(strconv.AppendInt(number[:0], v, 10))
	case uint:
		b.Write(strconv.AppendUint(number[:0], uint64(v), 10))
	case uint8:
		b.Write(strconv.AppendUint(number[:0], uint64(v), 10))
	case uint16:
		b.Write(strconv.AppendUint(number[:0], uint64(v), 10))
	case uint32:
		b.Write(strconv.AppendUint(number[:0], uint64(v), 10))
	case uint64:
		b.Write(strconv.AppendUint(number[:0], v, 10))
	case uintptr:
		b.Write(strconv.AppendUint(number[:0], uint64(v), 10))
	case float32:
		b.Write(strconv.AppendFloat(number[:0], float64(v), 'g', -1, 32))
	case float64:
		b.Write(strconv.AppendFloat(number[:0], v, 'g', -1, 64))
	default:
		// fmt handles typed-nil values and recovers panics from Error, String and
		// Format methods while preserving their normal formatting precedence.
		appendLogFieldString(b, fmt.Sprint(value))
	}
}

// appendLogString keeps the default text logger on one physical line and prevents
// terminal control sequences from untrusted messages or values.
func appendLogString(b *strings.Builder, value string) {
	const hex = "0123456789abcdef"
	start := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x20 && c != 0x7f && c != '\\' {
			continue
		}
		b.WriteString(value[start:i])
		switch c {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteString(`\x`)
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
		start = i + 1
	}
	b.WriteString(value[start:])
}

// appendLogFieldString quotes values that could otherwise forge another
// key=value field in the default text format.
func appendLogFieldString(b *strings.Builder, value string) {
	if value != empty && !strings.ContainsAny(value, " \t\r\n=\"") {
		appendLogString(b, value)
		return
	}
	b.WriteByte('"')
	start := 0
	for i := 0; i < len(value); i++ {
		if value[i] == '"' {
			appendLogString(b, value[start:i])
			b.WriteString(`\"`)
			start = i + 1
		}
	}
	appendLogString(b, value[start:])
	b.WriteByte('"')
}

// SetLogger installs a Logger on the default engine. It may be called only once;
// a second call panics. Passing a nil or typed-nil pointer also panics. The
// single-use slot is claimed before validation, so either failure prevents later
// replacement. Until it is called the default engine logs through the console
// helper described above: that console logger is a development aid, and
// integrating a real logging component simply means plugging its adapter in here.
// SetLogger must complete during serial initialization before concurrent logging
// starts. Logger methods may be called concurrently by request goroutines, SSE
// heartbeat and callback goroutines, and package-level logging calls. The
// implementation must be safe for concurrent use; SetLogger does not serialize
// calls to the underlying logger.
func SetLogger(l Logger) { defaultEngine.setLogger(l) }

// Info logs at info level through the Logger installed on the default engine.
// The package-level log functions are the ergonomic entry for business
// code: once a logger is injected with SetLogger it is the framework sink,
// and calling it through the framework API is the intended use — no need
// to keep or fetch a reference. msg describes the event, followed by
// alternating key/value pairs (see Logger).
func Info(msg string, keysAndValues ...any) {
	defaultEngine.logger.Info(msg, keysAndValues...)
}

// Warn logs at warn level through the Logger installed on the default engine.
func Warn(msg string, keysAndValues ...any) {
	defaultEngine.logger.Warn(msg, keysAndValues...)
}

// Error logs at error level through the Logger installed on the default engine.
func Error(msg string, keysAndValues ...any) {
	defaultEngine.logger.Error(msg, keysAndValues...)
}

// Print writes preformatted text through the Logger installed on the default
// engine without adding a timestamp or level.
func Print(msg string, keysAndValues ...any) {
	defaultEngine.logger.Print(msg, keysAndValues...)
}

// setLogger installs a Logger on this engine. It is safe to call at any point
// during assembling, before or after routes and middleware are registered, but
// it may be called only once. Nil and typed-nil pointers are rejected. Once Run
// is claimed the logger is frozen like every other assembling input, and calling
// this again panics.
func (e *engine) setLogger(l Logger) {
	unlock := e.assertAssembling("SetLogger")
	if !e.loggerCustom.CompareAndSwap(false, true) {
		unlock()
		e.failStartup("gbl: SetLogger may only be called once")
		return
	}
	if l == nil {
		unlock()
		e.failStartup("gbl: SetLogger requires a non-nil Logger")
		return
	}
	value := reflect.ValueOf(l)
	if value.Kind() == reflect.Pointer && value.IsNil() {
		unlock()
		e.failStartup(fmt.Errorf("gbl: SetLogger received a typed-nil %T", l))
		return
	}
	if b, ok := e.logger.(*startupLogger); ok {
		unlock()
		b.publish(decorateLogger(l), nil)
		return
	}
	e.logger = decorateLogger(l)
	unlock()
}

// failStartup records a startup, configuration or registration failure through
// the engine Logger and then panics with the same value. A custom Logger panic is
// reported independently and terminates the process instead of returning to the
// startup path. Reentrant failure logging panics with the current reason instead
// of recursing. This helper is deliberately not used for the request-time
// responseAbort control flow, which is a normal answer rather than a failure.
func (e *engine) failStartup(reason any) {
	if !e.startupFailure.CompareAndSwap(false, true) {
		panic(reason)
	}
	defer e.startupFailure.Store(false)
	e.logger.Error("startup aborted", "reason", reason)
	panic(reason)
}
