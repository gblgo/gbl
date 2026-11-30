// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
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

const loggerFailureFileName = "gbl-logger-errors.log"

// loggerFailure retains only the failed stage and recovered panic. Diagnostic
// formatting must not execute methods on the recovered value.
type loggerFailure struct {
	stage string
	value any
}

func newLoggerFailure(stage string, value any) *loggerFailure {
	return &loggerFailure{stage: stage, value: value}
}

func (e *loggerFailure) Error() string {
	var b strings.Builder
	b.WriteString("gbl logger ")
	writeLoggerFailureSummary(&b, e)
	return b.String()
}

var (
	loggerFailureMu        sync.Mutex
	loggerFailureStateMu   sync.Mutex
	loggerFailureReporting bool
	loggerFailureDone      chan struct{}
	loggerFailureOpenFile  = func(path string) (io.WriteCloser, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	// loggerFatal is the non-returning custom Logger failure path. Tests replace
	// it to observe the requested status without terminating the test process.
	loggerFatal = os.Exit
)

func writeLoggerFailureSummary(b *strings.Builder, failure *loggerFailure) {
	b.WriteString("stage=")
	b.WriteString(failure.stage)
	b.WriteString(" panic=")
	if failure.value == nil {
		b.WriteString("<nil>")
		return
	}
	b.WriteString(reflect.TypeOf(failure.value).String())
	if text, ok := safeLoggerPanicValue(failure.value); ok {
		b.WriteString(" value=")
		b.WriteString(text)
	}
}

func safeLoggerPanicValue(value any) (string, bool) {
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

func writeLoggerFailureFile(message string) error {
	executable, err := osExecutable()
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(executable), loggerFailureFileName)
	file, err := loggerFailureOpenFile(path)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(file, message); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
