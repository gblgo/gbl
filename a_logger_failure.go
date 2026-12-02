// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// loggerFailureFileName names the diagnostic file written beside the executable.
const loggerFailureFileName = "gbl-logger-errors.log"

// loggerFailure retains only the failed stage and recovered panic. Diagnostic
// formatting must not execute methods on the recovered value.
type loggerFailure struct {
	// stage identifies the custom Logger method that panicked.
	stage string
	// value is the recovered panic retained for restricted scalar formatting.
	value any
}

// newLoggerFailure captures the failed stage and recovered value.
func newLoggerFailure(stage string, value any) *loggerFailure {
	return &loggerFailure{stage: stage, value: value}
}

// Error renders the restricted diagnostic without invoking arbitrary value methods.
func (e *loggerFailure) Error() string {
	var b strings.Builder
	b.WriteString("gbl logger ")
	writeLoggerFailureSummary(&b, e)
	return b.String()
}

var (
	// loggerFailureMu serializes diagnostic file and fallback stderr writes.
	loggerFailureMu sync.Mutex
	// loggerFailureStateMu guards the shared reporting state and completion channel.
	loggerFailureStateMu sync.Mutex
	// loggerFailureReporting records whether another goroutine is writing a diagnostic.
	loggerFailureReporting bool
	// loggerFailureDone is closed after the active diagnostic has been written.
	loggerFailureDone chan struct{}
	// loggerFailureOpenFile isolates diagnostic file creation for failure-injection tests.
	loggerFailureOpenFile = func(path string) (io.WriteCloser, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	// loggerFailureCreateTemp creates the temp-directory fallback diagnostic. The
	// fresh O_EXCL 0600 file cannot follow a pre-existing symlink, unlike a fixed
	// name opened with O_APPEND in a shared temp directory.
	loggerFailureCreateTemp = os.CreateTemp
	// loggerFatal is the non-returning custom Logger failure path. Tests replace
	// it to observe the requested status without terminating the test process.
	loggerFatal = os.Exit
)

// writeLoggerFailureSummary appends the stage and safely formatted panic summary.
func writeLoggerFailureSummary(b *strings.Builder, failure *loggerFailure) {
	b.WriteString("stage=")
	b.WriteString(failure.stage)
	b.WriteString(" panic=")
	b.WriteString(formatPanicValue(failure.value))
}

// formatPanicValue describes a recovered value without invoking application-defined methods.
func formatPanicValue(value any) string {
	if value == nil {
		return "<nil>"
	}
	summary := reflect.TypeOf(value).String()
	if text, ok := safePanicValue(value); ok {
		summary += " value=" + text
	}
	return summary
}

// safePanicValue formats supported scalars without invoking application-defined methods.
func safePanicValue(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return strconv.Quote(v), true
	case bool:
		return strconv.FormatBool(v), true
	case time.Duration:
		return v.String(), true
	case int:
		return strconv.FormatInt(int64(v), 10), true
	case int8:
		return strconv.FormatInt(int64(v), 10), true
	case int16:
		return strconv.FormatInt(int64(v), 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint:
		return strconv.FormatUint(uint64(v), 10), true
	case uint8:
		return strconv.FormatUint(uint64(v), 10), true
	case uint16:
		return strconv.FormatUint(uint64(v), 10), true
	case uint32:
		return strconv.FormatUint(uint64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case uintptr:
		return strconv.FormatUint(uint64(v), 10), true
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32), true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	default:
		return empty, false
	}
}

// reportLoggerFailure writes one timestamped diagnostic and falls back to stderr on file failure.
func reportLoggerFailure(failure *loggerFailure) {
	var b strings.Builder
	b.WriteString(time.Now().UTC().Format(time.RFC3339Nano))
	b.WriteString(" gbl logger failure: ")
	writeLoggerFailureSummary(&b, failure)
	b.WriteString("\nstack:\n")
	_, _ = b.Write(debug.Stack())
	message := b.String()

	loggerFailureMu.Lock()
	defer loggerFailureMu.Unlock()
	if err := writeLoggerFailureFile(message); err != nil {
		_, _ = io.WriteString(os.Stderr, message+"gbl logger diagnostic file failed: "+err.Error()+"\n")
	}
}

// writeLoggerFailureFile appends one diagnostic beside the running executable and
// falls back to a fresh file in the system temp directory. The executable
// directory is unwritable in read-only container images and mounted volumes, and
// losing the diagnostic there would hide the failure that is terminating the
// process. A successful fallback reports where it went; stderr remains the last
// resort when neither location is writable.
func writeLoggerFailureFile(message string) error {
	executable, err := osExecutable()
	if err == nil {
		path := filepath.Join(filepath.Dir(executable), loggerFailureFileName)
		err = writeLoggerFailureAt(path, message)
		if err == nil {
			return nil
		}
	}

	file, tempErr := loggerFailureCreateTemp(empty, loggerFailureFileName+".*")
	if tempErr != nil {
		return errors.Join(err, tempErr)
	}
	if writeErr := writeLoggerFailureTo(file, message); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	_, _ = io.WriteString(os.Stderr, "gbl logger diagnostic written to "+file.Name()+"\n")
	return nil
}

// writeLoggerFailureAt appends one complete diagnostic to path through the
// injectable open seam.
func writeLoggerFailureAt(path, message string) error {
	file, err := loggerFailureOpenFile(path)
	if err != nil {
		return err
	}
	return writeLoggerFailureTo(file, message)
}

// writeLoggerFailureTo writes the diagnostic and always closes the file.
func writeLoggerFailureTo(file io.WriteCloser, message string) error {
	if _, err := io.WriteString(file, message); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
