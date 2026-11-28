// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"
)

const loggerFailureFileName = "gbl-logger-errors.log"

// loggerFailure retains the original Logger event and panic. The diagnostic
// path uses value directly so formatting never replaces its type.
type loggerFailure struct {
	stage string
	msg   string
	kv    []any
	value any
	err   error
}

func newLoggerFailure(stage, msg string, kv []any, value any) *loggerFailure {
	failure := &loggerFailure{stage: stage, msg: msg, kv: kv, value: value}
	failure.err, _ = value.(error)
	return failure
}

func (e *loggerFailure) Error() string {
	return fmt.Sprintf("gbl logger %s failed for %q (%T): %v", e.stage, e.msg, e.value, e.value)
}

func (e *loggerFailure) Unwrap() error { return e.err }

var (
	loggerFailureMu       sync.Mutex
	loggerFailureOpenFile = func(path string) (io.WriteCloser, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	// loggerFatal is the non-returning custom Logger failure path. Tests replace
	// it to observe the requested status without terminating the test process.
	loggerFatal = os.Exit
)

func reportLoggerFailure(failure *loggerFailure) {
	event := logPlainLine(failure.msg, failure.kv)
	value := logPlainLine("panic", []any{"value", failure.value})
	message := fmt.Sprintf("%s gbl logger failure: stage=%s event=%s type=%T %s\nstack:\n%s",
		time.Now().UTC().Format(time.RFC3339Nano), failure.stage, event,
		failure.value, value, debug.Stack())

	loggerFailureMu.Lock()
	defer loggerFailureMu.Unlock()
	if err := writeLoggerFailureFile(message); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%sgbl logger diagnostic file failed: %v\n",
			message, err)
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
