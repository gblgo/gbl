// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package sdklog forwards client SDK diagnostics to the GBL logger.
package sdklog

import (
	"fmt"
	"strings"

	"github.com/gblgo/gbl"
	"github.com/gblgo/gbl/internal/lifecycle"
)

// Logger identifies the SDK producing printf-style messages.
type Logger string

// SensitiveField keeps live and buffered redaction rules consistent.
func SensitiveField(key string) bool { return lifecycle.SensitiveField(key) }

// message suppresses messages containing MySQL resource IDs before they reach any output.
func message(v ...any) string {
	s := fmt.Sprint(v...)
	// Seata uses MySQL connection strings as resource IDs.
	if strings.Contains(s, "@tcp(") || strings.Contains(s, "@unix(") {
		return "[REDACTED: database connection details]"
	}
	return s
}

// Debug tags debug events so adapters can filter them without extending gbl.Logger.
func (l Logger) Debug(v ...any) { gbl.Info(message(v...), "component", string(l), "sdkLevel", "debug") }

// Info forwards an informational SDK message with its component name.
func (l Logger) Info(v ...any) { gbl.Info(message(v...), "component", string(l)) }

// Warn forwards a recoverable SDK warning.
func (l Logger) Warn(v ...any) { gbl.Warn(message(v...), "component", string(l)) }

// Error reports an SDK failure without changing process control flow.
func (l Logger) Error(v ...any) { gbl.Error(message(v...), "component", string(l)) }

// Infof formats a message for an SDK that uses printf conventions.
func (l Logger) Infof(format string, v ...any) { l.Info(fmt.Sprintf(format, v...)) }

// Warnf formats a warning before applying the SDK message filter.
func (l Logger) Warnf(format string, v ...any) { l.Warn(fmt.Sprintf(format, v...)) }

// Errorf formats an error before applying the SDK message filter.
func (l Logger) Errorf(format string, v ...any) { l.Error(fmt.Sprintf(format, v...)) }

// Debugf preserves the debug level of a formatted SDK message.
func (l Logger) Debugf(format string, v ...any) { l.Debug(fmt.Sprintf(format, v...)) }

// Print routes critical diagnostics from the MySQL driver to the error level.
func (l Logger) Print(v ...any) { l.Error(v...) }

// Println routes Prometheus collection errors to the application logger.
func (l Logger) Println(v ...any) { l.Error(v...) }
