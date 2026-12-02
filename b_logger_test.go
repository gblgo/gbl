// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"

	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"

	"strings"
	"sync"
	"testing"
	"time"
)

type logTestRecord struct {
	level string
	msg   string
	kv    []any
}

type logTestCaptureLogger struct {
	records []logTestRecord
}

func (l *logTestCaptureLogger) Info(msg string, kv ...any) {
	l.records = append(l.records, logTestRecord{level: "INFO", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *logTestCaptureLogger) Warn(msg string, kv ...any) {
	l.records = append(l.records, logTestRecord{level: "WARN", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *logTestCaptureLogger) Error(msg string, kv ...any) {
	l.records = append(l.records, logTestRecord{level: "ERROR", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *logTestCaptureLogger) Print(msg string, kv ...any) {
	l.records = append(l.records, logTestRecord{level: "PRINT", msg: msg, kv: append([]any(nil), kv...)})
}

type logTestStringer struct{ text string }

func (s logTestStringer) String() string { return s.text }

type logTestError struct{ text string }

func (e logTestError) Error() string { return e.text }

type logTestErrorStringer struct{}

func (logTestErrorStringer) Error() string  { return "error-value" }
func (logTestErrorStringer) String() string { return "stringer-value" }

type logTestFormatter struct{ text string }

func (f logTestFormatter) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "formatted<"+f.text+">")
}

type logTestFormatterErrorStringer struct{}

func (logTestFormatterErrorStringer) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "formatter-value")
}

func (logTestFormatterErrorStringer) Error() string  { return "error-value" }
func (logTestFormatterErrorStringer) String() string { return "stringer-value" }

type logTestPanicStringer struct{}

func (*logTestPanicStringer) String() string { panic("stringer boom") }

type logTestPanicError struct{}

func (*logTestPanicError) Error() string { panic("error boom") }

type logTestPanicFormatter struct{}

func (*logTestPanicFormatter) Format(fmt.State, rune) { panic("formatter boom") }

type logTestReentrantStringer struct{}

func (logTestReentrantStringer) String() string {
	Error("nested logger failure")
	return "reentrant"
}

type logTestPanicLogger struct{}

func (*logTestPanicLogger) Info(string, ...any)  { panic("info boom") }
func (*logTestPanicLogger) Warn(string, ...any)  { panic("warn boom") }
func (*logTestPanicLogger) Error(string, ...any) { panic("error boom") }
func (*logTestPanicLogger) Print(string, ...any) { panic("print boom") }

type logTestValuePanicLogger struct{ value any }

func (l *logTestValuePanicLogger) Info(string, ...any)  { panic(l.value) }
func (l *logTestValuePanicLogger) Warn(string, ...any)  { panic(l.value) }
func (l *logTestValuePanicLogger) Error(string, ...any) { panic(l.value) }
func (l *logTestValuePanicLogger) Print(string, ...any) { panic(l.value) }

type logTestFatalSignal struct{}

type logTestProbeLogger struct {
	calls      []string
	panicStage string
}

func (l *logTestProbeLogger) Info(string, ...any) {
	l.calls = append(l.calls, "info")
	if l.panicStage == "info" {
		panic("info probe boom")
	}
}

func (l *logTestProbeLogger) Warn(string, ...any) {
	l.calls = append(l.calls, "warn")
	if l.panicStage == "warn" {
		panic("warn probe boom")
	}
}

func (l *logTestProbeLogger) Error(string, ...any) {
	l.calls = append(l.calls, "error")
	if l.panicStage == "error" {
		panic("error probe boom")
	}
}

func (l *logTestProbeLogger) Print(string, ...any) {
	l.calls = append(l.calls, "print")
	if l.panicStage == "print" {
		panic("print probe boom")
	}
}

type logTestDiagnosticWriter struct {
	writeErr error
	closeErr error
}

func (w *logTestDiagnosticWriter) Write([]byte) (int, error) { return 0, w.writeErr }
func (w *logTestDiagnosticWriter) Close() error              { return w.closeErr }

func logTestPanicValue(fn func()) (recovered any) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

func logTestCaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "gbl-stderr-*")
	if err != nil {
		t.Fatalf("create stderr capture file: %v", err)
	}
	previous := os.Stderr
	os.Stderr = file
	defer func() {
		os.Stderr = previous
		_ = file.Close()
	}()
	fn()
	os.Stderr = previous
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek stderr capture file: %v", err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read stderr capture file: %v", err)
	}
	return string(data)
}

func logTestCaptureFatal(t *testing.T) <-chan int {
	t.Helper()
	calls := make(chan int, 16)
	coverageSeamReplace(t, &loggerFatal, func(code int) {
		select {
		case calls <- code:
		default:
			t.Errorf("unexpected extra logger fatal call with status %d", code)
		}
	})
	return calls
}

func logTestAbortOnFatal(t *testing.T) {
	t.Helper()
	coverageSeamReplace(t, &loggerFatal, func(int) { panic(logTestFatalSignal{}) })
}

func logTestRequireFatal(t *testing.T, calls <-chan int) {
	t.Helper()
	select {
	case code := <-calls:
		if code != 1 {
			t.Fatalf("logger fatal status = %d, want 1", code)
		}
	default:
		t.Fatal("logger fatal hook was not called")
	}
}

func logTestAppend(value any) (line string, recovered any) {
	defer func() { recovered = recover() }()
	var b strings.Builder
	b.WriteString("prefix:")
	appendLogValue(&b, value)
	return b.String(), nil
}

// logTestStoreLogger installs a decorated logger without taking the assembly
// lock. A nil logger is stored explicitly to exercise fallback behavior.
func logTestStoreLogger(e *engine, logger Logger) {
	e.loggerCustom.Store(logger != nil)
	if logger == nil {
		e.logger = nil
		return
	}
	e.logger = decorateLogger(logger)
}

// logTestReplaceLogger installs a test logger and restores the exact previous
// logger and custom-install marker afterwards.
func logTestReplaceLogger(t *testing.T, e *engine, logger Logger) {
	t.Helper()
	previous := e.logger
	previousCustom := e.loggerCustom.Load()
	logTestStoreLogger(e, logger)
	t.Cleanup(func() {
		e.logger = previous
		e.loggerCustom.Store(previousCustom)
	})
}

func logTestDisableDiagnosticFile(t *testing.T) {
	t.Helper()
	coverageSeamReplace(t, &loggerFailureOpenFile, func(string) (io.WriteCloser, error) {
		return nil, errors.New("diagnostic file disabled")
	})
	coverageSeamReplace(t, &loggerFailureCreateTemp, func(string, string) (*os.File, error) {
		return nil, errors.New("diagnostic file disabled")
	})
}

func TestEngineLoggerInstallation(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	first := &logTestCaptureLogger{}
	second := &logTestCaptureLogger{}
	logTestStoreLogger(e, first)
	e.logger.Info("first")
	if len(first.records) != 1 || first.records[0].msg != "first" {
		t.Fatalf("first logger records = %#v", first.records)
	}
	logTestStoreLogger(e, second)
	e.logger.Info("second")
	if len(second.records) != 1 || second.records[0].msg != "second" {
		t.Fatalf("second logger records = %#v", second.records)
	}
	logTestStoreLogger(e, nil)
	if got := e.logger; got != nil {
		t.Fatalf("engine logger = %v, want nil", got)
	}
}

func TestSetLoggerRejectsNilValues(t *testing.T) {
	var typedNil *logTestCaptureLogger
	for _, tc := range []struct {
		name   string
		logger Logger
		want   string
	}{
		{name: "nil", logger: nil, want: "requires a non-nil Logger"},
		{name: "typed-nil pointer", logger: typedNil, want: "typed-nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			recovered := logTestPanicValue(func() { e.setLogger(tc.logger) })
			if recovered == nil || !strings.Contains(fmt.Sprint(recovered), tc.want) {
				t.Fatalf("SetLogger(%s) panic = %v, want %q", tc.name, recovered, tc.want)
			}
			if e.logger == nil {
				t.Fatal("rejected SetLogger cleared the default logger")
			}
			var probeOutput bytes.Buffer
			e.logger = &stdLogger{l: log.New(&probeOutput, "", 0), raw: &probeOutput}
			e.probeLogger()
			if probeOutput.Len() != 0 {
				t.Fatalf("invalid SetLogger caused default Logger probes: %q", probeOutput.String())
			}
			recovered = logTestPanicValue(func() { e.setLogger(&logTestCaptureLogger{}) })
			if recovered != "gbl: SetLogger may only be called once" {
				t.Fatalf("second SetLogger panic = %#v", recovered)
			}
		})
	}
}

func TestLoggerDecoratorReportsAndTerminates(t *testing.T) {
	logTestDisableDiagnosticFile(t)

	probe := &logTestProbeLogger{}
	wrapped := decorateLogger(probe)
	wrapped.Info("info")
	wrapped.Warn("warn")
	wrapped.Error("error")
	wrapped.Print("print")
	if got := strings.Join(probe.calls, ","); got != "info,warn,error,print" {
		t.Fatalf("decorated logger calls = %q", got)
	}

	tests := []struct {
		stage string
		call  func(Logger)
	}{
		{stage: "info", call: func(l Logger) { l.Info("boom") }},
		{stage: "warn", call: func(l Logger) { l.Warn("boom") }},
		{stage: "error", call: func(l Logger) { l.Error("boom") }},
		{stage: "print", call: func(l Logger) { l.Print("boom") }},
	}
	for _, tt := range tests {
		t.Run(tt.stage, func(t *testing.T) {
			fatalCalls := logTestCaptureFatal(t)
			wrapped := decorateLogger(&logTestPanicLogger{})
			var recovered any
			output := logTestCaptureStderr(t, func() {
				recovered = logTestPanicValue(func() { tt.call(wrapped) })
			})
			if recovered != nil {
				t.Fatalf("decorated logger panic = %T %v, want fatal hook without loggerFailure panic", recovered, recovered)
			}
			logTestRequireFatal(t, fatalCalls)
			if !strings.Contains(output, "gbl logger failure: stage="+tt.stage) ||
				!strings.Contains(output, "panic=string") ||
				!strings.Contains(output, `value="`+tt.stage+` boom"`) {
				t.Fatalf("logger failure diagnostic = %q", output)
			}
		})
	}
}

func TestLoggerFailureContainsOnlySafeSummary(t *testing.T) {
	cause := errors.New("original logger error")
	failure := newLoggerFailure("warn", cause)
	if failure.stage != "warn" || failure.value != cause {
		t.Fatalf("loggerFailure fields = (%q, %#v)", failure.stage, failure.value)
	}
	got := failure.Error()
	if !strings.Contains(got, "stage=warn") || !strings.Contains(got, "panic=*errors.errorString") {
		t.Fatalf("loggerFailure.Error() = %q", got)
	}
	if strings.Contains(got, "original logger error") {
		t.Fatalf("loggerFailure.Error() formatted a user error: %q", got)
	}

	nonError := newLoggerFailure("print", 42)
	if got, want := nonError.Error(), "gbl logger stage=print panic=int value=42"; got != want {
		t.Fatalf("non-error loggerFailure.Error() = %q, want %q", got, want)
	}
}

func TestSafePanicValue(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
		ok    bool
	}{
		{name: "nil", value: nil},
		{name: "string", value: "text", want: `"text"`, ok: true},
		{name: "bool", value: true, want: "true", ok: true},
		{name: "duration", value: 1500 * time.Millisecond, want: "1.5s", ok: true},
		{name: "int", value: int(-42), want: "-42", ok: true},
		{name: "int8", value: int8(-8), want: "-8", ok: true},
		{name: "int16", value: int16(-1600), want: "-1600", ok: true},
		{name: "int32", value: int32(-32000), want: "-32000", ok: true},
		{name: "int64", value: int64(math.MinInt64), want: "-9223372036854775808", ok: true},
		{name: "uint", value: uint(42), want: "42", ok: true},
		{name: "uint8", value: uint8(8), want: "8", ok: true},
		{name: "uint16", value: uint16(1600), want: "1600", ok: true},
		{name: "uint32", value: uint32(math.MaxUint32), want: "4294967295", ok: true},
		{name: "uint64", value: uint64(math.MaxUint64), want: "18446744073709551615", ok: true},
		{name: "uintptr", value: uintptr(1234), want: "1234", ok: true},
		{name: "float32", value: float32(0.1), want: "0.1", ok: true},
		{name: "float64", value: float64(0.1), want: "0.1", ok: true},
		{name: "error", value: errors.New("hidden")},
		{name: "struct", value: struct{ A string }{"hidden"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := safePanicValue(tt.value)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("safePanicValue(%T) = (%q, %t), want (%q, %t)",
					tt.value, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestLoggerFailureDoesNotFormatUserValues(t *testing.T) {
	dir := t.TempDir()
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return filepath.Join(dir, "gbl.test"), nil
	})
	values := []any{
		&logTestPanicStringer{},
		&logTestPanicError{},
		&logTestPanicFormatter{},
		logTestFormatter{text: "hidden"},
	}
	for _, value := range values {
		failure := newLoggerFailure("error", value)
		_ = failure.Error()
		reportLoggerFailure(failure)
	}
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read logger failure diagnostic: %v", err)
	}
	text := string(data)
	for _, value := range values {
		if want := fmt.Sprintf("%T", value); !strings.Contains(text, "panic="+want) {
			t.Errorf("diagnostic = %q, want panic type %q", text, want)
		}
	}
	for _, unwanted := range []string{"boom", "PANIC", "formatted<", "hidden"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("diagnostic executed or exposed user formatting: %q", text)
		}
	}
}

func TestLoggerFailureDoesNotCallBlockingStringer(t *testing.T) {
	dir := t.TempDir()
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return filepath.Join(dir, "gbl.test"), nil
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	value := logTestBlockingStringer{entered: entered, release: release}
	done := make(chan struct{})
	go func() {
		reportLoggerFailure(newLoggerFailure("error", value))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		unblock()
		t.Fatal("logger diagnostic called a blocking String method")
	}
	select {
	case <-entered:
		t.Fatal("logger diagnostic invoked String on a recovered value")
	default:
	}
}

func TestLoggerFailureReentryGuardSkipsDiagnostic(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	fatalCalls := logTestCaptureFatal(t)
	done := make(chan struct{})
	close(done)
	loggerFailureStateMu.Lock()
	loggerFailureReporting = true
	loggerFailureDone = done
	loggerFailureStateMu.Unlock()
	t.Cleanup(func() {
		loggerFailureStateMu.Lock()
		loggerFailureReporting = false
		loggerFailureDone = nil
		loggerFailureStateMu.Unlock()
	})
	wrapped := decorateLogger(&logTestPanicLogger{})
	output := logTestCaptureStderr(t, func() {
		if recovered := logTestPanicValue(func() { wrapped.Info("boom") }); recovered != nil {
			t.Fatalf("reentrant logger panic = %T %v, want fatal hook", recovered, recovered)
		}
	})
	logTestRequireFatal(t, fatalCalls)
	if output != empty {
		t.Fatalf("reentrant logger diagnostic = %q, want no nested report", output)
	}
}

func TestLoggerFailureConcurrentPanicsWriteDiagnostic(t *testing.T) {
	const (
		childEnv = "GBL_TEST_LOGGER_CONCURRENT_CHILD"
		dirEnv   = "GBL_TEST_LOGGER_CONCURRENT_DIR"
	)
	if os.Getenv(childEnv) == "1" {
		dir := os.Getenv(dirEnv)
		osExecutable = func() (string, error) { return filepath.Join(dir, "gbl.test"), nil }
		SetLogger(&logTestPanicLogger{})
		var wg sync.WaitGroup
		var ready sync.WaitGroup
		start := make(chan struct{})
		ready.Add(64)
		for range 64 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ready.Done()
				<-start
				Info("concurrent boom")
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()
		os.Exit(2)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoggerFailureConcurrentPanicsWriteDiagnostic$")
	cmd.Env = append(os.Environ(), childEnv+"=1", dirEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("concurrent logger child returned instead of terminating")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("concurrent logger child error = %v, want exit status 1; output: %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read concurrent logger diagnostic: %v; output: %s", err, output)
	}
	text := string(data)
	if !strings.Contains(text, "stage=info") || !strings.Contains(text, "stack:") {
		t.Fatalf("concurrent logger diagnostic = %q", text)
	}
}

func TestLoggerFailureDoesNotReenterThroughFormatting(t *testing.T) {
	const childEnv = "GBL_TEST_LOGGER_REENTRY_CHILD"
	const dirEnv = "GBL_TEST_LOGGER_REENTRY_DIR"
	if os.Getenv(childEnv) == "1" {
		dir := os.Getenv(dirEnv)
		osExecutable = func() (string, error) { return filepath.Join(dir, "gbl.test"), nil }
		SetLogger(&logTestValuePanicLogger{value: logTestReentrantStringer{}})
		Error("outer logger failure")
		os.Exit(2)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoggerFailureDoesNotReenterThroughFormatting$")
	cmd.Env = append(os.Environ(), childEnv+"=1", dirEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("reentrant logger child returned instead of terminating")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("child process error = %v, want exit status 1; output: %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read child logger diagnostic: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "stage=error") || !strings.Contains(text, "logTestReentrantStringer") ||
		!strings.Contains(text, "stack:") {
		t.Fatalf("child logger diagnostic = %q", text)
	}
	if strings.Contains(text, "nested logger failure") || strings.Contains(text, "event=") {
		t.Fatalf("child logger diagnostic executed user formatting: %q", text)
	}
}

func TestEngineProbeLoggerChecksWarnAndError(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	if e.loggerCustom.Load() {
		t.Fatal("new engine marked the default logger as custom")
	}
	if _, ok := e.logger.(*loggerDecorator); ok {
		t.Fatal("default logger was wrapped")
	}
	defaultProbe := &logTestProbeLogger{}
	e.logger = defaultProbe
	e.probeLogger()
	if len(defaultProbe.calls) != 0 {
		t.Fatalf("default logger probe calls = %#v, want none", defaultProbe.calls)
	}

	logger := &logTestProbeLogger{}
	logTestStoreLogger(e, logger)
	e.probeLogger()
	if got := strings.Join(logger.calls, ","); got != "warn,error" {
		t.Fatalf("custom logger probe calls = %q", got)
	}
	e.logger = nil
	e.probeLogger()
	(&engine{}).probeLogger()
}

func TestEngineProbeLoggerReportsStageFailure(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	for _, stage := range []string{"warn", "error"} {
		t.Run(stage, func(t *testing.T) {
			fatalCalls := logTestCaptureFatal(t)
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			logTestStoreLogger(e, &logTestProbeLogger{panicStage: stage})
			var recovered any
			output := logTestCaptureStderr(t, func() {
				recovered = logTestPanicValue(e.probeLogger)
			})
			if recovered != nil {
				t.Fatalf("probe panic = %T %v, want fatal hook without loggerFailure panic", recovered, recovered)
			}
			logTestRequireFatal(t, fatalCalls)
			if !strings.Contains(output, "gbl logger failure: stage="+stage) {
				t.Fatalf("probe diagnostic = %q", output)
			}
		})
	}
}

func TestRunLogsBannerProbeThenStartupSuccess(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logger := &logTestProbeLogger{}
	logTestStoreLogger(e, logger)
	listener := routeTestHoldListener(t)
	server := routeTestStartServer(t, e, listener)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.shutdown(ctx); err != nil {
		t.Fatalf("Shutdown after logger probes: %v", err)
	}
	routeTestWaitDone(t, server.done, "Run after logger probes")
	if server.panicValue != nil {
		t.Fatalf("Run panicked after logger probes: %v", server.panicValue)
	}
	if got := strings.Join(logger.calls, ","); got != "print,warn,error,info" {
		t.Fatalf("startup logger calls = %q, want print,warn,error,info", got)
	}
}

func TestRunProbeFailureSkipsStartupSuccess(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	logTestAbortOnFatal(t)
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logger := &logTestProbeLogger{panicStage: "warn"}
	logTestStoreLogger(e, logger)
	listener := routeTestHoldListener(t)
	e.cfg.Port = routeTestPort(listener.Addr().String())
	routeTestInjectListener(t, e, listener)

	done := make(chan any, 1)
	go func() { done <- testCapturePanic(e.run) }()
	var recovered any
	select {
	case recovered = <-done:
	case <-time.After(routeTestLifecycleTimeout):
		t.Fatal("Run did not stop after logger probe failure")
	}
	if _, ok := recovered.(logTestFatalSignal); !ok {
		t.Fatalf("Run panic = %T %v, want test fatal signal", recovered, recovered)
	}
	if got := strings.Join(logger.calls, ","); got != "print,warn" {
		t.Fatalf("startup logger calls = %q, want no success log after failed probe", got)
	}
}

func TestLoggerDecoratorDefaultFatalHook(t *testing.T) {
	const childEnv = "GBL_TEST_LOGGER_FATAL_CHILD"
	const dirEnv = "GBL_TEST_LOGGER_FATAL_DIR"
	if os.Getenv(childEnv) == "1" {
		dir := os.Getenv(dirEnv)
		osExecutable = func() (string, error) { return filepath.Join(dir, "gbl.test"), nil }
		decorateLogger(&logTestPanicLogger{}).Info("boom", "key", 1)
		os.Exit(2)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoggerDecoratorDefaultFatalHook$")
	cmd.Env = append(os.Environ(), childEnv+"=1", dirEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("default logger fatal hook returned instead of terminating the child process")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("child process error = %v, want exit status 1; output: %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read child logger diagnostic: %v", err)
	}
	text := string(data)
	for _, want := range []string{"stage=info", "panic=string", `value="info boom"`, "stack:"} {
		if !strings.Contains(text, want) {
			t.Errorf("child logger diagnostic = %q, want %q", text, want)
		}
	}
}

func TestLoggerDecoratorNilPanicDefaultFatalHook(t *testing.T) {
	const childEnv = "GBL_TEST_LOGGER_NIL_PANIC_CHILD"
	const dirEnv = "GBL_TEST_LOGGER_NIL_PANIC_DIR"
	if os.Getenv(childEnv) == "1" {
		dir := os.Getenv(dirEnv)
		osExecutable = func() (string, error) { return filepath.Join(dir, "gbl.test"), nil }
		decorateLogger(&logTestValuePanicLogger{}).Info("nil panic")
		os.Exit(2)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoggerDecoratorNilPanicDefaultFatalHook$")
	cmd.Env = append(os.Environ(), childEnv+"=1", dirEnv+"="+dir, "GODEBUG=panicnil=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("nil-panicking logger returned instead of terminating the child process")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("child process error = %v, want exit status 1; output: %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read child logger diagnostic: %v", err)
	}
	text := string(data)
	for _, want := range []string{"stage=info", "panic=<nil>", "stack:"} {
		if !strings.Contains(text, want) {
			t.Errorf("child logger diagnostic = %q, want %q", text, want)
		}
	}
}

func TestLoggerDecoratorWritesDiagnosticBeforeFatal(t *testing.T) {
	dir := t.TempDir()
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return filepath.Join(dir, "gbl.test"), nil
	})
	path := filepath.Join(dir, loggerFailureFileName)
	var (
		hookCalled bool
		hookCode   int
		hookBody   []byte
		hookErr    error
	)
	coverageSeamReplace(t, &loggerFatal, func(code int) {
		hookCalled = true
		hookCode = code
		hookBody, hookErr = os.ReadFile(path)
	})
	cause := errors.New("sink write failed")
	wrapped := decorateLogger(&logTestValuePanicLogger{value: cause})
	if recovered := logTestPanicValue(func() { wrapped.Error("request parsing failed", "route", "/x") }); recovered != nil {
		t.Fatalf("decorated logger panic = %T %v, want no panic after fatal hook", recovered, recovered)
	}
	if !hookCalled || hookCode != 1 {
		t.Fatalf("fatal hook called=%t status=%d, want true and 1", hookCalled, hookCode)
	}
	if hookErr != nil {
		t.Fatalf("read diagnostic from fatal hook: %v", hookErr)
	}
	text := string(hookBody)
	for _, want := range []string{"stage=error", "panic=*errors.errorString", "stack:"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic visible to fatal hook = %q, want %q", text, want)
		}
	}
}

func TestLoggerFailureDiagnosticFile(t *testing.T) {
	dir := t.TempDir()
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return filepath.Join(dir, "gbl.test"), nil
	})
	path := filepath.Join(dir, loggerFailureFileName)
	first := errors.New("first logger failure")

	reportLoggerFailure(newLoggerFailure("info", first))
	reportLoggerFailure(newLoggerFailure("warn", 42))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read logger failure diagnostic: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"stage=info", "panic=*errors.errorString",
		"stage=warn", "panic=int", "value=42", "stack:", "TestLoggerFailureDiagnosticFile",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("logger failure file = %q, want %q", text, want)
		}
	}
	if strings.Count(text, "gbl logger failure") != 2 {
		t.Fatalf("logger failure file = %q, want two appended records", data)
	}
	if strings.Index(text, "stage=info") > strings.Index(text, "value=42") {
		t.Fatalf("logger failure records are out of order: %q", data)
	}
}

func TestLoggerFailureDiagnosticEscapesPanicValue(t *testing.T) {
	dir := t.TempDir()
	coverageSeamReplace(t, &osExecutable, func() (string, error) {
		return filepath.Join(dir, "gbl.test"), nil
	})
	reportLoggerFailure(newLoggerFailure("error",
		"line one\ngbl logger failure forged"))
	data, err := os.ReadFile(filepath.Join(dir, loggerFailureFileName))
	if err != nil {
		t.Fatalf("read logger failure diagnostic: %v", err)
	}
	text := string(data)
	if strings.Count(text, "gbl logger failure: stage=") != 1 {
		t.Fatalf("panic value forged diagnostic records: %q", text)
	}
	if !strings.Contains(text, `panic=string value="line one\ngbl logger failure forged"`) {
		t.Fatalf("panic value was not single-line escaped: %q", text)
	}
}

func TestLoggerFailureDiagnosticTempFallback(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T)
	}{
		{name: "executable error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &osExecutable, func() (string, error) {
				return "", errors.New("executable unavailable")
			})
		}},
		{name: "open error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &osExecutable, func() (string, error) {
				return filepath.Join(t.TempDir(), "missing", "app"), nil
			})
		}},
		{name: "write error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &loggerFailureOpenFile, func(string) (io.WriteCloser, error) {
				return &logTestDiagnosticWriter{writeErr: errors.New("disk full")}, nil
			})
		}},
		{name: "close error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &loggerFailureOpenFile, func(string) (io.WriteCloser, error) {
				return &logTestDiagnosticWriter{closeErr: errors.New("close failed")}, nil
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			coverageSeamReplace(t, &loggerFailureCreateTemp, func(string, string) (*os.File, error) {
				return os.CreateTemp(tempDir, loggerFailureFileName+".*")
			})
			tt.setup(t)
			output := logTestCaptureStderr(t, func() {
				reportLoggerFailure(newLoggerFailure("error", errors.New("permission denied")))
			})
			matches, globErr := filepath.Glob(filepath.Join(tempDir, loggerFailureFileName+".*"))
			if globErr != nil {
				t.Fatalf("glob fallback diagnostics: %v", globErr)
			}
			if len(matches) != 1 {
				t.Fatalf("fallback diagnostics = %v, want exactly one file", matches)
			}
			if !strings.Contains(output, "gbl logger diagnostic written to "+matches[0]) {
				t.Fatalf("fallback notice = %q, want the written path %q", output, matches[0])
			}
			data, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatalf("read fallback diagnostic: %v", err)
			}
			if !strings.Contains(string(data), "panic=*errors.errorString") {
				t.Fatalf("fallback diagnostic = %q", data)
			}
		})
	}
}

func TestLoggerFailureDiagnosticStderrFallback(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T)
	}{
		{name: "temp create error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &loggerFailureCreateTemp, func(string, string) (*os.File, error) {
				return nil, errors.New("temp directory unavailable")
			})
		}},
		{name: "temp write error", setup: func(t *testing.T) {
			coverageSeamReplace(t, &loggerFailureCreateTemp, func(string, string) (*os.File, error) {
				file, err := os.CreateTemp(t.TempDir(), "closed-*")
				if err != nil {
					t.Fatalf("create closed temp file: %v", err)
				}
				_ = file.Close()
				return file, nil
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coverageSeamReplace(t, &osExecutable, func() (string, error) {
				return "", errors.New("executable unavailable")
			})
			tt.setup(t)
			output := logTestCaptureStderr(t, func() {
				reportLoggerFailure(newLoggerFailure("error", errors.New("permission denied")))
			})
			if !strings.Contains(output, "panic=*errors.errorString") ||
				!strings.Contains(output, "diagnostic file failed") {
				t.Fatalf("fallback diagnostic = %q", output)
			}
		})
	}
}

func TestPackageLogFunctionsInvokeFatalHook(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	logTestReplaceLogger(t, defaultEngine, &logTestPanicLogger{})
	fatalCalls := logTestCaptureFatal(t)
	for _, call := range []func(){
		func() { Info("info") },
		func() { Warn("warn") },
		func() { Error("error") },
		func() { Print("print") },
	} {
		var recovered any
		logTestCaptureStderr(t, func() { recovered = logTestPanicValue(call) })
		if recovered != nil {
			t.Fatalf("package log panic = %T %v, want fatal hook without loggerFailure panic", recovered, recovered)
		}
		logTestRequireFatal(t, fatalCalls)
	}
}

func TestFailStartupInvokesLoggerFatalHook(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	logTestAbortOnFatal(t)
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logTestStoreLogger(e, &logTestPanicLogger{})
	reason := errors.New("original startup failure")
	var recovered any
	output := logTestCaptureStderr(t, func() {
		recovered = logTestPanicValue(func() { e.failStartup(reason) })
	})
	if _, ok := recovered.(logTestFatalSignal); !ok {
		t.Fatalf("failStartup panic = %T %v, want test fatal signal", recovered, recovered)
	}
	if !strings.Contains(output, "gbl logger failure: stage=error") {
		t.Fatalf("failStartup diagnostic = %q", output)
	}
}

func TestLogLineFormatAndOddPairs(t *testing.T) {
	tests := []struct {
		name  string
		level string
		msg   string
		kv    []any
		want  string
	}{
		{name: "no fields", level: "INFO", msg: "ready", want: "INFO ready"},
		{name: "even pairs", level: "WARN", msg: "slow", kv: []any{"route", "/users", "attempt", 3}, want: "WARN slow route=/users attempt=3"},
		{name: "odd trailing value", level: "ERROR", msg: "failed", kv: []any{"reason", "boom", 7}, want: "ERROR failed reason=boom 7"},
		{name: "single dangling value", level: "INFO", msg: "event", kv: []any{"tail"}, want: "INFO event tail"},
		{name: "scalar keys and nil", level: "INFO", msg: "values", kv: []any{1, true, "missing", nil}, want: "INFO values 1=true missing=<nil>"},
		{name: "message is verbatim", level: "INFO", msg: "two words", kv: []any{"key", "two words"}, want: "INFO two words key=\"two words\""},
		{name: "quoted keys and values", level: "WARN", msg: "fields", kv: []any{"key with space", `a="b"`, "empty", ""}, want: `WARN fields "key with space"="a=\"b\"" empty=""`},
		{name: "equals cannot forge a field", level: "ERROR", msg: "failed", kv: []any{"key", "a=b"}, want: `ERROR failed key="a=b"`},
		{name: "controls before quote stay escaped", level: "WARN", msg: "safe", kv: []any{"key", "pre\n\"post\x1b"}, want: `WARN safe key="pre\n\"post\x1b"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := logLine(tt.level, tt.msg, tt.kv); got != tt.want {
				t.Fatalf("logLine() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAppendLogValueScalars(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{name: "nil", value: nil, want: "<nil>"},
		{name: "string", value: "hello", want: "hello"},
		{name: "empty string", value: "", want: `""`},
		{name: "bool true", value: true, want: "true"},
		{name: "bool false", value: false, want: "false"},
		{name: "int", value: int(-42), want: "-42"},
		{name: "int8", value: int8(-8), want: "-8"},
		{name: "int16", value: int16(-1600), want: "-1600"},
		{name: "int32", value: int32(-32000), want: "-32000"},
		{name: "int64", value: int64(math.MinInt64), want: "-9223372036854775808"},
		{name: "uint", value: uint(42), want: "42"},
		{name: "uint8", value: uint8(8), want: "8"},
		{name: "uint16", value: uint16(1600), want: "1600"},
		{name: "uint32", value: uint32(math.MaxUint32), want: "4294967295"},
		{name: "uint64", value: uint64(math.MaxUint64), want: "18446744073709551615"},
		{name: "uintptr", value: uintptr(1234), want: "1234"},
		{name: "float32", value: float32(0.1), want: "0.1"},
		{name: "float64", value: float64(0.1), want: "0.1"},
		{name: "positive infinity", value: math.Inf(1), want: "+Inf"},
		{name: "negative infinity", value: math.Inf(-1), want: "-Inf"},
		{name: "NaN", value: math.NaN(), want: "NaN"},
		{name: "slice fallback", value: []int{1, 2}, want: `"[1 2]"`},
		{name: "struct fallback", value: struct{ A string }{"x"}, want: "{x}"},
		{name: "duration fallback", value: 1500 * time.Millisecond, want: "1.5s"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString("before:")
			appendLogValue(&b, tt.value)
			if got, want := b.String(), "before:"+tt.want; got != want {
				t.Fatalf("appendLogValue() appended %q, want %q", got, want)
			}
		})
	}
}

func TestAppendLogValueInterfacesAndPrecedence(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{name: "error", value: errors.New("read failed"), want: `"read failed"`},
		{name: "custom error", value: logTestError{text: "custom failure"}, want: `"custom failure"`},
		{name: "stringer", value: logTestStringer{text: "string value"}, want: `"string value"`},
		{name: "error precedes stringer", value: logTestErrorStringer{}, want: "error-value"},
		{name: "formatter", value: logTestFormatter{text: "value"}, want: "formatted<value>"},
		{name: "formatter precedes error and Stringer", value: logTestFormatterErrorStringer{}, want: "formatter-value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			appendLogValue(&b, tt.value)
			if got := b.String(); got != tt.want {
				t.Fatalf("appendLogValue() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAppendLogValueTypedNilAndPanickingMethods(t *testing.T) {
	var nilStringer *logTestPanicStringer
	var nilError *logTestPanicError
	var nilFormatter *logTestPanicFormatter

	tests := []struct {
		name  string
		value any
		want  string
	}{
		{name: "typed nil Stringer", value: nilStringer, want: "prefix:<nil>"},
		{name: "typed nil error", value: nilError, want: "prefix:<nil>"},
		{name: "typed nil Formatter", value: nilFormatter, want: "prefix:<nil>"},
		{name: "panicking Stringer", value: &logTestPanicStringer{}, want: `prefix:"%!v(PANIC=String method: stringer boom)"`},
		{name: "panicking error", value: &logTestPanicError{}, want: `prefix:"%!v(PANIC=Error method: error boom)"`},
		{name: "panicking Formatter", value: &logTestPanicFormatter{}, want: `prefix:"%!v(PANIC=Format method: formatter boom)"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, recovered := logTestAppend(tt.value)
			if recovered != nil {
				t.Errorf("appendLogValue panicked: %v", recovered)
			}
			if got != tt.want {
				t.Errorf("appendLogValue() = %q, want %q", got, tt.want)
			}
		})
	}
}

type logTestLockProbeLogger struct {
	engine     *engine
	lockFree   bool
	registered bool
}

func (*logTestLockProbeLogger) Info(string, ...any)  {}
func (*logTestLockProbeLogger) Warn(string, ...any)  {}
func (*logTestLockProbeLogger) Print(string, ...any) {}
func (l *logTestLockProbeLogger) Error(string, ...any) {
	if l.engine.assemblyMu.TryLock() {
		l.lockFree = true
		l.engine.assemblyMu.Unlock()
	}
	l.engine.register(methodGet, "/from-logger", func() {})
	l.registered = true
}

func TestSetLoggerFailureLogsOutsideAssemblyLock(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	probe := &logTestLockProbeLogger{engine: e}
	e.setLogger(probe)

	if recovered := logTestPanicValue(func() { e.setLogger(nil) }); recovered == nil {
		t.Fatal("SetLogger(nil) did not fail")
	}
	if !probe.lockFree || !probe.registered {
		t.Fatalf("failure logger ran under assembly lock: lockFree=%t registered=%t", probe.lockFree, probe.registered)
	}
}

type logTestReentrantAssemblyLogger struct {
	engine *engine
	calls  int
}

func (*logTestReentrantAssemblyLogger) Info(string, ...any)  {}
func (*logTestReentrantAssemblyLogger) Warn(string, ...any)  {}
func (*logTestReentrantAssemblyLogger) Print(string, ...any) {}
func (l *logTestReentrantAssemblyLogger) Error(string, ...any) {
	l.calls++
	l.engine.use(func(*Context) {})
}

func TestAssemblingFailureLoggerReentryDoesNotRecurse(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	logTestAbortOnFatal(t)
	e := newEngine()
	defer e.cancelStreams()
	e.runState.Store(runStateRunning)
	logger := &logTestReentrantAssemblyLogger{engine: e}
	logTestStoreLogger(e, logger)

	var recovered any
	logTestCaptureStderr(t, func() {
		recovered = logTestPanicValue(func() { e.use(func(*Context) {}) })
	})
	if _, ok := recovered.(logTestFatalSignal); !ok {
		t.Fatalf("post-Run assembly panic = %T %v, want Logger fatal signal", recovered, recovered)
	}
	if logger.calls != 1 {
		t.Fatalf("assembly failure logger calls = %d, want 1", logger.calls)
	}
}

type logTestReentrantStartupLogger struct {
	engine *engine
	calls  int
}

func (*logTestReentrantStartupLogger) Info(string, ...any)  {}
func (*logTestReentrantStartupLogger) Warn(string, ...any)  {}
func (*logTestReentrantStartupLogger) Print(string, ...any) {}
func (l *logTestReentrantStartupLogger) Error(string, ...any) {
	l.calls++
	l.engine.failStartup(errors.New("reentrant startup failure"))
}

func TestFailStartupLoggerReentryDoesNotRecurse(t *testing.T) {
	logTestDisableDiagnosticFile(t)
	logTestAbortOnFatal(t)
	e := newEngine()
	defer e.cancelStreams()
	logger := &logTestReentrantStartupLogger{engine: e}
	logTestStoreLogger(e, logger)
	var recovered any
	logTestCaptureStderr(t, func() {
		recovered = logTestPanicValue(func() { e.failStartup(errors.New("original startup failure")) })
	})
	if _, ok := recovered.(logTestFatalSignal); !ok {
		t.Fatalf("failStartup panic = %T %v, want Logger fatal signal", recovered, recovered)
	}
	if logger.calls != 1 {
		t.Fatalf("startup failure logger calls = %d, want 1", logger.calls)
	}
}

func TestStdLoggerLevelsAndPrint(t *testing.T) {
	var out bytes.Buffer
	logger := &stdLogger{l: log.New(&out, "", 0), raw: &out}

	logger.Info("ready", "attempt", 1)
	logger.Warn("slow", "route", "/x", "duration", time.Second)
	logger.Error("failed", "error", errors.New("boom"), "retry", true)
	logger.Print("line one\nline two")

	want := "INFO ready attempt=1\n" +
		"WARN slow route=/x duration=1s\n" +
		"ERROR failed error=boom retry=true\n" +
		"line one\nline two\n"
	if got := out.String(); got != want {
		t.Fatalf("stdLogger output = %q, want %q", got, want)
	}
}

type logTestSplitWriter struct {
	mu        sync.Mutex
	body      bytes.Buffer
	active    int
	maxActive int
}

func (w *logTestSplitWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.active++
	w.maxActive = max(w.maxActive, w.active)
	w.mu.Unlock()

	middle := len(p) / 2
	w.mu.Lock()
	_, _ = w.body.Write(p[:middle])
	w.mu.Unlock()
	runtime.Gosched()
	w.mu.Lock()
	_, _ = w.body.Write(p[middle:])
	w.active--
	w.mu.Unlock()
	return len(p), nil
}

func (w *logTestSplitWriter) snapshot() (string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String(), w.maxActive
}

func TestStdLoggerSerializesPrintWithLevels(t *testing.T) {
	const (
		workers = 16
		rounds  = 32
	)
	sink := &logTestSplitWriter{}
	logger := &stdLogger{l: log.New(sink, "", 0), raw: sink}
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range rounds {
				event := fmt.Sprintf("%d-%d", worker, round)
				switch (worker + round) % 4 {
				case 0:
					logger.Info(event)
				case 1:
					logger.Warn(event)
				case 2:
					logger.Error(event)
				case 3:
					logger.Print(event)
				}
			}
		}()
	}
	wg.Wait()

	body, maxActive := sink.snapshot()
	if maxActive != 1 {
		t.Fatalf("concurrent sink writes = %d, want serialized frames", maxActive)
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) != workers*rounds {
		t.Fatalf("log line count = %d, want %d; body: %q", len(lines), workers*rounds, body)
	}
	seen := make(map[string]int, len(lines))
	for _, line := range lines {
		seen[line]++
	}
	for worker := range workers {
		for round := range rounds {
			event := fmt.Sprintf("%d-%d", worker, round)
			var want string
			switch (worker + round) % 4 {
			case 0:
				want = "INFO " + event
			case 1:
				want = "WARN " + event
			case 2:
				want = "ERROR " + event
			case 3:
				want = event
			}
			if seen[want] != 1 {
				t.Errorf("frame %q count = %d, want 1; body: %q", want, seen[want], body)
			}
		}
	}
}

type logTestBlockingStringer struct {
	entered chan struct{}
	release <-chan struct{}
}

func (s logTestBlockingStringer) String() string {
	close(s.entered)
	<-s.release
	return "blocked"
}

func TestStdLoggerFormatsOutsideWriteLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	logger := &stdLogger{l: log.New(io.Discard, "", 0), raw: io.Discard}
	infoDone := make(chan struct{})
	go func() {
		logger.Info("event", "value", logTestBlockingStringer{entered: entered, release: release})
		close(infoDone)
	}()
	testWait(t, entered, "blocked log formatting")
	printDone := make(chan struct{})
	go func() {
		logger.Print("independent frame")
		close(printDone)
	}()
	select {
	case <-printDone:
	case <-time.After(5 * time.Second):
		unblock()
		<-infoDone
		t.Fatal("Print waited for log formatting to release the write lock")
	}
	unblock()
	testWait(t, infoDone, "blocked log formatting to finish")
}

func TestStdLoggerPrintBypassesColorWriter(t *testing.T) {
	var raw, colored bytes.Buffer
	logger := &stdLogger{
		l:   log.New(colorWriter{w: &colored, enabled: true}, "", 0),
		raw: &raw,
	}
	logger.Print("prefix INFO text")
	if got, want := raw.String(), "prefix INFO text\n"; got != want {
		t.Fatalf("raw Print output = %q, want %q", got, want)
	}
	if colored.Len() != 0 {
		t.Fatalf("Print reached colorWriter: %q", colored.String())
	}
}

func TestStdLoggerPrintFormatsFieldsWithoutLevelOrTime(t *testing.T) {
	var out bytes.Buffer
	logger := &stdLogger{l: log.New(&out, "", log.LstdFlags), raw: &out}
	logger.Print("raw\nblock", "key", "two words", "attempt", 3)
	logger.Print("tail", "value")
	if got, want := out.String(), "raw\nblock key=\"two words\" attempt=3\ntail value\n"; got != want {
		t.Fatalf("Print output = %q, want %q", got, want)
	}
}

func TestStdLoggerEscapesControlCharacters(t *testing.T) {
	var out bytes.Buffer
	logger := &stdLogger{l: log.New(&out, "", 0), raw: &out}

	logger.Info("line\nbreak", "key\r\n", "value\\literal\x1b[31m", "error", errors.New("bad\nline"))

	want := "INFO line\\nbreak \"key\\r\\n\"=value\\\\literal\\x1b[31m error=\"bad\\nline\"\n"
	if got := out.String(); got != want {
		t.Fatalf("stdLogger output = %q, want %q", got, want)
	}
}

func TestStdLoggerDoesNotPanicForPanickingValues(t *testing.T) {
	var nilError *logTestPanicError
	var nilStringer *logTestPanicStringer
	tests := []struct {
		name string
		log  func(*stdLogger)
		want string
	}{
		{name: "Info", log: func(l *stdLogger) { l.Info("event", "value", &logTestPanicStringer{}) }, want: "INFO event value=\"%!v(PANIC=String method: stringer boom)\"\n"},
		{name: "Warn", log: func(l *stdLogger) { l.Warn("event", "value", &logTestPanicError{}) }, want: "WARN event value=\"%!v(PANIC=Error method: error boom)\"\n"},
		{name: "Error", log: func(l *stdLogger) { l.Error("event", "value", &logTestPanicFormatter{}) }, want: "ERROR event value=\"%!v(PANIC=Format method: formatter boom)\"\n"},
		{name: "typed nil error", log: func(l *stdLogger) { l.Error("event", "value", nilError) }, want: "ERROR event value=<nil>\n"},
		{name: "typed nil Stringer", log: func(l *stdLogger) { l.Info("event", "value", nilStringer) }, want: "INFO event value=<nil>\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			logger := &stdLogger{l: log.New(&out, "", 0), raw: &out}
			if recovered := logTestPanicValue(func() { tt.log(logger) }); recovered != nil {
				t.Errorf("logger panicked: %v", recovered)
			}
			if got := out.String(); got != tt.want {
				t.Errorf("logger output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewStdLoggerUsesPrivateSink(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	oldOutput := log.Writer()
	oldFlags := log.Flags()
	oldPrefix := log.Prefix()
	defer func() {
		os.Stderr = oldStderr
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
		_ = reader.Close()
		_ = writer.Close()
	}()

	os.Stderr = writer
	logger := newStdLogger()
	if logger.l == nil {
		t.Fatal("newStdLogger returned a nil private logger")
	}
	if got := logger.l.Flags(); got != log.LstdFlags {
		t.Fatalf("private logger flags = %d, want %d", got, log.LstdFlags)
	}
	if got := logger.l.Prefix(); got != "" {
		t.Fatalf("private logger prefix = %q, want empty", got)
	}

	var application bytes.Buffer
	log.SetOutput(&application)
	log.SetFlags(0)
	log.SetPrefix("application: ")
	logger.Info("framework event", "key", "value")
	log.Print("application event")

	if got, want := application.String(), "application: application event\n"; got != want {
		t.Fatalf("global logger output = %q, want %q", got, want)
	}
	_ = writer.Close()
	os.Stderr = oldStderr
	framework, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} INFO framework event key=value\n$`).Match(framework) {
		t.Fatalf("private logger output has unexpected format: %q", framework)
	}
	if strings.Contains(string(framework), "application event") {
		t.Fatalf("framework sink captured global logger output: %q", framework)
	}
}

func TestSetLoggerRoutesLevelsAndRejectsRepeat(t *testing.T) {
	previous := defaultEngine.logger
	previousCustom := defaultEngine.loggerCustom.Load()
	previousRunState := defaultEngine.runState.Load()
	defaultEngine.runState.Store(runStateIdle)
	t.Cleanup(func() {
		defaultEngine.logger = previous
		defaultEngine.loggerCustom.Store(previousCustom)
		defaultEngine.runState.Store(previousRunState)
	})

	first := &logTestCaptureLogger{}
	SetLogger(first)
	Info("info event", "key", 1, "typed", int64(1), "text", "1", "parts", []any{"a b", "c"})
	Warn("warn event", "key", 2)
	Error("error event", "key", 3)
	Print("print event", "key", 4)
	second := &logTestCaptureLogger{}
	recovered := logTestPanicValue(func() { SetLogger(second) })
	if recovered != "gbl: SetLogger may only be called once" {
		t.Fatalf("second SetLogger panic = %#v", recovered)
	}
	Info("after rejected", "ok", true)

	want := []logTestRecord{
		{level: "INFO", msg: "info event", kv: []any{"key", 1, "typed", int64(1), "text", "1", "parts", []any{"a b", "c"}}},
		{level: "WARN", msg: "warn event", kv: []any{"key", 2}},
		{level: "ERROR", msg: "error event", kv: []any{"key", 3}},
		{level: "PRINT", msg: "print event", kv: []any{"key", 4}},
		{level: "ERROR", msg: "startup aborted", kv: []any{"reason", "gbl: SetLogger may only be called once"}},
		{level: "INFO", msg: "after rejected", kv: []any{"ok", true}},
	}
	if len(first.records) != len(want) {
		t.Fatalf("first logger received %d records, want %d", len(first.records), len(want))
	}
	for i, record := range first.records {
		if record.level != want[i].level || record.msg != want[i].msg || !reflect.DeepEqual(record.kv, want[i].kv) {
			t.Errorf("record %d = %#v, want %#v", i, record, want[i])
		}
	}
	if len(second.records) != 0 {
		t.Fatalf("rejected logger records = %#v", second.records)
	}
}

func TestSetLoggerIsFrozenAfterRunClaim(t *testing.T) {
	previous := defaultEngine.logger
	previousLogger := defaultEngine.logger
	previousCustom := defaultEngine.loggerCustom.Load()
	previousRunState := defaultEngine.runState.Load()
	defaultEngine.runState.Store(runStateRunning)
	t.Cleanup(func() {
		defaultEngine.logger = previous
		defaultEngine.loggerCustom.Store(previousCustom)
		defaultEngine.runState.Store(previousRunState)
	})

	recovered := logTestPanicValue(func() { SetLogger(&logTestCaptureLogger{}) })
	if recovered != "gbl: SetLogger must be called before Run; the engine is read-only while serving" {
		t.Fatalf("SetLogger panic = %#v", recovered)
	}
	if defaultEngine.logger != previousLogger {
		t.Fatal("rejected SetLogger changed the logger")
	}
}

func TestEngineSetLoggerInstallsOnceAndFailStartup(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	capture := &logTestCaptureLogger{}
	e.setLogger(capture)
	reason := errors.New("startup failure")
	recovered := logTestPanicValue(func() { e.failStartup(reason) })
	if recovered != reason {
		t.Fatalf("failStartup panic = %#v, want original reason %#v", recovered, reason)
	}
	if len(capture.records) != 1 {
		t.Fatalf("failStartup logged %d records, want 1", len(capture.records))
	}
	record := capture.records[0]
	if record.level != "ERROR" || record.msg != "startup aborted" || len(record.kv) != 2 || record.kv[0] != "reason" || record.kv[1] != reason {
		t.Fatalf("failStartup record = %#v", record)
	}
}

var logTestBenchmarkSink string

func BenchmarkLogLine(b *testing.B) {
	kv := []any{
		"method", "GET",
		"path", "/users/:id",
		"status", 200,
		"duration", 15 * time.Millisecond,
		"cached", false,
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		logTestBenchmarkSink = logLine("INFO", "request completed", kv)
	}
}

func BenchmarkAppendLogValue(b *testing.B) {
	values := []struct {
		name  string
		value any
	}{
		{name: "string", value: "/users/:id"},
		{name: "int", value: 200},
		{name: "duration", value: 15 * time.Millisecond},
		{name: "error", value: errors.New("request failed")},
		{name: "stringer", value: logTestStringer{text: "string value"}},
		{name: "nil", value: nil},
	}

	for _, tt := range values {
		b.Run(tt.name, func(b *testing.B) {
			var line strings.Builder
			line.Grow(128)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				line.Reset()
				appendLogValue(&line, tt.value)
				logTestBenchmarkSink = line.String()
			}
		})
	}
}

type bannerTestAddr string

func (a bannerTestAddr) Network() string { return "tcp" }
func (a bannerTestAddr) String() string  { return string(a) }

type bannerTestRecord struct {
	level string
	msg   string
	kv    []any
}

type bannerTestLogger struct {
	records []bannerTestRecord
}

func (l *bannerTestLogger) Info(msg string, kv ...any) {
	l.records = append(l.records, bannerTestRecord{level: "INFO", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *bannerTestLogger) Warn(msg string, kv ...any) {
	l.records = append(l.records, bannerTestRecord{level: "WARN", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *bannerTestLogger) Error(msg string, kv ...any) {
	l.records = append(l.records, bannerTestRecord{level: "ERROR", msg: msg, kv: append([]any(nil), kv...)})
}

func (l *bannerTestLogger) Print(msg string, kv ...any) {
	l.records = append(l.records, bannerTestRecord{level: "PRINT", msg: msg, kv: append([]any(nil), kv...)})
}

type bannerTestErrorWriter struct{ err error }

func (w bannerTestErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestFrameworkVersion(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{
			name: "main module tagged",
			info: &debug.BuildInfo{Path: modulePath, Main: debug.Module{Path: modulePath, Version: "v1.2.3"}},
			want: "v1.2.3",
		},
		{
			name: "main module untagged",
			info: &debug.BuildInfo{Path: modulePath, Main: debug.Module{Path: modulePath}},
			want: versionDevel,
		},
		{
			name: "dependency tagged",
			info: &debug.BuildInfo{Path: "example.com/app", Main: debug.Module{Path: "example.com/app", Version: "v0.4.0"}, Deps: []*debug.Module{
				{Path: modulePath, Version: "v1.2.3"},
			}},
			want: "v1.2.3",
		},
		{
			name: "dependency untagged",
			info: &debug.BuildInfo{Path: "example.com/app", Deps: []*debug.Module{{Path: modulePath}}},
			want: versionDevel,
		},
		{
			name: "local replacement has no framework tag",
			info: &debug.BuildInfo{Path: "example.com/app", Deps: []*debug.Module{
				{Path: modulePath, Version: "v1.2.3", Replace: &debug.Module{Path: "../gbl"}},
			}},
			want: versionDevel,
		},
		{
			name: "tagged replacement supplies its own version",
			info: &debug.BuildInfo{Path: "example.com/app", Deps: []*debug.Module{
				{Path: modulePath, Version: "v1.2.3", Replace: &debug.Module{Path: "example.com/fork/gbl", Version: "v1.4.0"}},
			}},
			want: "v1.4.0",
		},
		{
			name: "framework absent",
			info: &debug.BuildInfo{Path: "example.com/app", Deps: []*debug.Module{{Path: "example.com/other", Version: "v9.9.9"}}},
			want: versionDevel,
		},
		{
			name: "nil build info",
			info: nil,
			want: versionDevel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := frameworkVersion(tt.info); got != tt.want {
				t.Fatalf("frameworkVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBannerVersionMatchesBuildInfo(t *testing.T) {
	want := versionDevel
	if info, ok := debug.ReadBuildInfo(); ok {
		want = frameworkVersion(info)
	}
	if got := bannerVersion(); got != want {
		t.Fatalf("bannerVersion() = %q, want %q", got, want)
	}
}

func TestCountRouteNodes(t *testing.T) {
	if got := countRouteNodes(nil); got != 0 {
		t.Fatalf("countRouteNodes(nil) = %d, want 0", got)
	}
	root := &routeNode{
		exist:      true,
		staticNode: map[string]*routeNode{"static": {exist: true}},
		varNode: &routeNode{
			exist:      true,
			staticNode: map[string]*routeNode{"child": {exist: true}},
		},
	}
	if got := countRouteNodes(root); got != 4 {
		t.Fatalf("countRouteNodes() = %d, want 4", got)
	}
}

func TestCountRoutesIncludesDynamicAndStaticMethods(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	e.roots[methodGet] = &routeNode{
		exist:      true,
		staticNode: map[string]*routeNode{"users": {exist: true}},
		varNode:    &routeNode{exist: true},
	}
	e.roots[methodPost] = &routeNode{exist: true}
	e.staticRoutes[methodGet] = map[string]*routeHandler{
		"/health": {},
		"/ready":  {},
	}
	e.staticRoutes[methodDelete] = map[string]*routeHandler{
		"/users/1": {},
	}

	if got := e.countRoutes(); got != 7 {
		t.Fatalf("countRoutes() = %d, want 7", got)
	}
}

func TestCountRoutesAfterGenerationCountsConcreteRoutes(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	handler := func() {}
	e.register(methodGet, "/users/:id", handler)
	e.register(methodGet, "/users/:id/posts", handler)
	e.register(methodPost, "/users/:id", handler)
	e.register(methodGet, "/health", handler)
	e.register(methodHead, "/health", handler)
	e.generateRoute()

	if got := e.countRoutes(); got != 5 {
		t.Fatalf("countRoutes() after generation = %d, want 5", got)
	}
}

func TestRenderBannerHTTPAndHTTPS(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	e.roots[methodGet] = &routeNode{exist: true}
	e.staticRoutes[methodPost] = map[string]*routeHandler{"/health": {}}

	tests := []struct {
		name   string
		cfg    *Config
		addr   net.Addr
		scheme string
		tls    string
	}{
		{name: "http wildcard", cfg: defaultConfig(), addr: bannerTestAddr("0.0.0.0:9801"), scheme: "http", tls: "disabled"},
		{name: "https concrete", cfg: &Config{useTLS: true}, addr: bannerTestAddr("127.0.0.1:8443"), scheme: "https", tls: "enabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := [][2]string{
				{"version", bannerVersion()},
				{"listening", tt.scheme + "://" + displayHost(tt.addr)},
				{"tls", tt.tls},
				{"routes", "2"},
			}
			lines := make([]string, len(rows))
			for i, row := range rows {
				lines[i] = fmt.Sprintf("  %-10s %s", row[0], row[1])
			}
			want := bannerArt + "\n\n" + strings.Join(lines, "\n") + "\n"
			if got := e.renderBanner(tt.cfg, tt.addr); got != want {
				t.Fatalf("renderBanner() =\n%q\nwant:\n%q", got, want)
			}
		})
	}
}

func TestYesNo(t *testing.T) {
	if got := yesNo(true); got != "enabled" {
		t.Fatalf("yesNo(true) = %q", got)
	}
	if got := yesNo(false); got != "disabled" {
		t.Fatalf("yesNo(false) = %q", got)
	}
}

func TestPrintBannerUsesPrint(t *testing.T) {
	e := newEngine()
	defer e.cancelStreams()
	logger := &bannerTestLogger{}
	logTestStoreLogger(e, logger)
	cfg := defaultConfig()
	addr := bannerTestAddr(":9801")
	block := e.renderBanner(cfg, addr)

	e.printBanner(cfg, addr)
	if len(logger.records) != 1 {
		t.Fatalf("Print calls = %#v, want one banner record", logger.records)
	}
	if logger.records[0].level != "PRINT" || logger.records[0].msg != block || len(logger.records[0].kv) != 0 {
		t.Fatalf("banner record = %#v", logger.records[0])
	}
	e.logStartupSuccess()
	if len(logger.records) != 2 {
		t.Fatalf("log calls = %#v, want banner and startup success", logger.records)
	}
	if logger.records[1].level != "INFO" || logger.records[1].msg != startupSuccessMessage {
		t.Fatalf("startup success record = %#v", logger.records[1])
	}
}

func TestStdLoggerPrintBypassesTimestamp(t *testing.T) {
	var out bytes.Buffer
	logger := stdLogger{l: log.New(&out, "", log.LstdFlags), raw: &out}
	block := "art\n  version     v1.0.0\n"
	logger.Print(block)
	logger.Print("line")
	if got, want := out.String(), block+"line\n"; got != want {
		t.Fatalf("Print output = %q, want verbatim %q", got, want)
	}
}

func TestDisplayHost(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want string
	}{
		{name: "nil address", addr: nil, want: "?"},
		{name: "unparsed address", addr: bannerTestAddr("/tmp/gbl.sock"), want: "/tmp/gbl.sock"},
		{name: "empty host", addr: bannerTestAddr(":9801"), want: "localhost:9801"},
		{name: "IPv4 wildcard", addr: bannerTestAddr("0.0.0.0:80"), want: "localhost:80"},
		{name: "IPv6 wildcard", addr: bannerTestAddr("[::]:8080"), want: "localhost:8080"},
		{name: "IPv4 concrete", addr: bannerTestAddr("127.0.0.1:8080"), want: "127.0.0.1:8080"},
		{name: "DNS host", addr: bannerTestAddr("example.com:443"), want: "example.com:443"},
		{name: "IPv6 loopback", addr: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 8080}, want: "[::1]:8080"},
		{name: "IPv6 zone", addr: bannerTestAddr("[fe80::1%eth0]:443"), want: "[fe80::1%eth0]:443"},
		{name: "named port", addr: bannerTestAddr("localhost:http"), want: "localhost:http"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := displayHost(tt.addr); got != tt.want {
				t.Fatalf("displayHost(%v) = %q, want %q", tt.addr, got, tt.want)
			}
		})
	}
}

func TestFindLevel(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		level string
		found bool
	}{
		{name: "info", line: "INFO ready", level: "INFO", found: true},
		{name: "warn", line: "WARN slow", level: "WARN", found: true},
		{name: "error", line: "ERROR failed", level: "ERROR", found: true},
		{name: "timestamp prefix", line: "2026/11/26 12:34:56 INFO ready", level: "INFO", found: true},
		{name: "file prefix", line: "2026/11/26 12:34:56 a_logger.go:95 INFO ready", level: "INFO", found: true},
		{name: "level without trailing whitespace", line: "ERROR", level: "ERROR", found: true},
		{name: "first known level wins", line: "INFO WARN ERROR", level: "INFO", found: true},
		{name: "message level after label", line: "INFO request ERROR failed", level: "INFO", found: true},
		{name: "fourth token is scanned", line: "one two three INFO rest", level: "INFO", found: true},
		{name: "fifth token is not scanned", line: "one two three four INFO rest"},
		{name: "tab delimiter", line: "2026/11/26\tINFO\tready", level: "INFO", found: true},
		{name: "carriage return delimiter", line: "prefix\rWARN ready", level: "WARN", found: true},
		{name: "vertical tab delimiter", line: "prefix\vERROR ready", level: "ERROR", found: true},
		{name: "leading whitespace", line: "\tINFO ready", level: "INFO", found: true},
		{name: "repeated spaces", line: "prefix    INFO ready", level: "INFO", found: true},
		{name: "lowercase is not a label", line: "info ready"},
		{name: "substring is not a label", line: "xINFO ready"},
		{name: "empty", line: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end, color, found := findLevel([]byte(tt.line))
			if found != tt.found {
				t.Fatalf("findLevel(%q) found = %t, want %t", tt.line, found, tt.found)
			}
			if !tt.found {
				if start != 0 || end != 0 || color != "" {
					t.Fatalf("not-found result = (%d, %d, %q), want zero values", start, end, color)
				}
				return
			}
			wantStart := strings.Index(tt.line, tt.level)
			wantEnd := wantStart + len(tt.level)
			if start != wantStart || end != wantEnd || color != levelColor[tt.level] {
				t.Fatalf("findLevel(%q) = (%d, %d, %q), want (%d, %d, %q)",
					tt.line, start, end, color, wantStart, wantEnd, levelColor[tt.level])
			}
		})
	}
}

func TestColorWriterTintsOnlyLevelLabel(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		want  string
		found bool
	}{
		{name: "info", line: "INFO ready", want: ansiGreen + "INFO" + ansiReset + " ready", found: true},
		{name: "warn", line: "WARN slow", want: ansiYellow + "WARN" + ansiReset + " slow", found: true},
		{name: "error", line: "ERROR failed", want: ansiRed + "ERROR" + ansiReset + " failed", found: true},
		{name: "timestamp", line: "2026/11/26 12:34:56 INFO ready", want: "2026/11/26 12:34:56 " + ansiGreen + "INFO" + ansiReset + " ready", found: true},
		{name: "label-less banner", line: "art\n  version v1.0.0\n", want: "art\n  version v1.0.0\n"},
		{name: "foreign output", line: "application ready", want: "application ready"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			writer := colorWriter{w: &out, enabled: true}
			n, err := writer.Write([]byte(tt.line))
			if err != nil {
				t.Fatal(err)
			}
			if n != len(tt.line) {
				t.Fatalf("Write returned %d, want original length %d", n, len(tt.line))
			}
			if got := out.String(); got != tt.want {
				t.Fatalf("colored output = %q, want %q", got, tt.want)
			}
			if tt.found && strings.Count(out.String(), ansiReset) != 1 {
				t.Fatalf("colored output did not reset exactly once: %q", out.String())
			}
		})
	}
}

func TestColorWriterDisabledAndErrors(t *testing.T) {
	line := []byte("INFO ready\n")
	var plain bytes.Buffer
	writer := colorWriter{w: &plain, enabled: false}
	n, err := writer.Write(line)
	if err != nil || n != len(line) || !bytes.Equal(plain.Bytes(), line) {
		t.Fatalf("disabled Write = (%d, %v, %q)", n, err, plain.Bytes())
	}

	wantErr := errors.New("sink failed")
	writer = colorWriter{w: bannerTestErrorWriter{err: wantErr}, enabled: false}
	if n, err := writer.Write(line); n != 0 || !errors.Is(err, wantErr) {
		t.Fatalf("disabled error Write = (%d, %v), want (0, %v)", n, err, wantErr)
	}
	writer = colorWriter{w: bannerTestErrorWriter{err: wantErr}, enabled: true}
	if n, err := writer.Write(line); n != 0 || !errors.Is(err, wantErr) {
		t.Fatalf("enabled error Write = (%d, %v), want (0, %v)", n, err, wantErr)
	}
}

func TestNoColorRequested(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset or empty", value: "", want: false},
		{name: "zero still requests no color", value: "0", want: true},
		{name: "false still requests no color", value: "false", want: true},
		{name: "whitespace is non-empty", value: " ", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", tt.value)
			if got := noColorRequested(); got != tt.want {
				t.Fatalf("noColorRequested() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIsTerminalRejectsNonTerminals(t *testing.T) {
	if isTerminal(nil) {
		t.Fatal("isTerminal(nil) = true")
	}

	t.Run("regular file", func(t *testing.T) {
		file, err := os.CreateTemp(t.TempDir(), "gbl-color-*")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if isTerminal(file) {
			t.Fatal("regular file was classified as a terminal")
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir, err := os.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		if isTerminal(dir) {
			t.Fatal("directory was classified as a terminal")
		}
	})

	t.Run("pipe", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		defer writer.Close()
		if isTerminal(reader) || isTerminal(writer) {
			t.Fatal("pipe was classified as a terminal")
		}
	})

	t.Run("closed file", func(t *testing.T) {
		file, err := os.CreateTemp(t.TempDir(), "gbl-color-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if isTerminal(file) {
			t.Fatal("closed file was classified as a terminal")
		}
	})

	t.Run("character device is not necessarily a TTY", func(t *testing.T) {
		file, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if isTerminal(file) {
			t.Fatal("character device was classified as a TTY without a terminal check")
		}
	})
}

func TestConsoleWriterUsesPlainFilesAndNoColor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "gbl-color-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	t.Setenv("NO_COLOR", "")
	if got := consoleWriter(file); got != file {
		t.Fatalf("consoleWriter(regular file) = %T, want the original *os.File", got)
	}
	t.Setenv("NO_COLOR", "1")
	if got := consoleWriter(file); got != file {
		t.Fatalf("consoleWriter with NO_COLOR = %T, want the original *os.File", got)
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if got := consoleWriter(devNull); got != devNull {
		t.Fatalf("consoleWriter with NO_COLOR for a character device = %T, want the original *os.File", got)
	}
}

func TestConsoleWriterTerminalSeam(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	original := isTerminal
	isTerminal = func(*os.File) bool { return true }
	t.Cleanup(func() { isTerminal = original })

	file, err := os.CreateTemp(t.TempDir(), "gbl-color-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	writer, ok := consoleWriter(file).(colorWriter)
	if !ok || writer.w != file {
		t.Fatalf("consoleWriter with terminal seam = %#v, want colorWriter over the original file", writer)
	}
	t.Setenv("TERM", "dumb")
	if got := consoleWriter(file); got != file {
		t.Fatalf("consoleWriter with TERM=dumb = %T, want the original *os.File", got)
	}
}

func TestConsoleWriterDoesNotWrapCharacterDevice(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	file, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if got := consoleWriter(file); got != file {
		t.Fatalf("consoleWriter(character device) = %T, want plain *os.File because it is not a TTY", got)
	}
}

func TestEnableConsoleVTPlatformContract(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "gbl-color-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	want := runtime.GOOS != "windows"
	if got := enableConsoleVT(file); got != want {
		t.Fatalf("enableConsoleVT(regular file) on %s = %t, want %t", runtime.GOOS, got, want)
	}
}

func TestColorWriterPreservesForeignWrites(t *testing.T) {
	line := []byte("prefix\nart version\n")
	var out bytes.Buffer
	writer := colorWriter{w: &out, enabled: true}
	if _, err := io.Copy(writer, bytes.NewReader(line)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), line) {
		t.Fatalf("foreign multiline write changed: %q", out.Bytes())
	}
}
