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

// message suppresses messages containing connection details or branch data before they reach any output.
func (l Logger) message(v ...any) string {
	s := fmt.Sprint(v...)
	// Driver errors and Seata resource identifiers may include a full DSN.
	lower := strings.ToLower(s)
	if l == "seata" && (strings.Contains(lower, "actioncontext") || strings.Contains(lower, "applicationdata") ||
		strings.Contains(lower, "setting params to stmt:") || strings.Contains(lower, "received message:") || strings.Contains(lower, "statemachine loaded:") ||
		strings.Contains(lower, "start to execute state[") || strings.Contains(lower, "execute finish. result:")) {
		return "[REDACTED: transaction branch data]"
	}
	if strings.Contains(lower, "@tcp(") || strings.Contains(lower, "@unix(") ||
		strings.Contains(lower, "postgres://") || strings.Contains(lower, "postgresql://") ||
		strings.Contains(lower, "password=") || strings.Contains(lower, "password =") {
		return "[REDACTED: database connection details]"
	}
	return s
}

// Debug forwards Info with a typed component tag. Zap restores the debug
// level from that tag. Other sinks may display it at info level.
func (l Logger) Debug(v ...any) {
	gbl.Info(l.message(v...), "component", l, "sdkLevel", "debug")
}

// Info forwards an informational SDK message with its component name.
func (l Logger) Info(v ...any) { gbl.Info(l.message(v...), "component", string(l)) }

// Warn forwards a recoverable SDK warning.
func (l Logger) Warn(v ...any) { gbl.Warn(l.message(v...), "component", string(l)) }

// Error reports an SDK failure without changing process control flow.
func (l Logger) Error(v ...any) { gbl.Error(l.message(v...), "component", string(l)) }

// Infof formats a message for an SDK that uses printf conventions.
func (l Logger) Infof(format string, v ...any) { l.Info(fmt.Sprintf(format, v...)) }

// Warnf formats a warning before applying the SDK message filter.
func (l Logger) Warnf(format string, v ...any) { l.Warn(fmt.Sprintf(format, v...)) }

// Errorf formats an error before applying the SDK message filter.
func (l Logger) Errorf(format string, v ...any) { l.Error(fmt.Sprintf(format, v...)) }

// Debugf formats its arguments before applying the same tagging as Debug.
func (l Logger) Debugf(format string, v ...any) { l.Debug(fmt.Sprintf(format, v...)) }

// Print routes critical diagnostics from the MySQL driver to the error level.
func (l Logger) Print(v ...any) { l.Error(v...) }

// Println routes Prometheus collection errors to the application logger.
func (l Logger) Println(v ...any) { l.Error(v...) }
