// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package lifecycle

import (
	"context"
	"strings"
)

// Logger mirrors the core contract without importing the parent package.
type Logger interface {
	// Info records a routine event with optional key/value pairs.
	Info(string, ...any)
	// Warn reports a recoverable problem.
	Warn(string, ...any)
	// Error reports a failure without terminating the process.
	Error(string, ...any)
	// Print preserves preformatted text such as the startup banner.
	Print(string, ...any)
}

// Logging is bound by the core before Boot registers any adapters.
// Only the engine owns the sink, including the final shutdown diagnostic.
var Logging interface {
	// Buffer queues events until the merged configuration selects a logger.
	Buffer()
	// Custom reports whether the application explicitly called SetLogger.
	Custom() bool
	// Publish installs the first selection and its optional cleanup callback.
	// A nil logger releases pending records to the default logger.
	Publish(Logger, func(context.Context) error)
}

// SensitiveField protects the same credential names during replay and live
// delivery, even if a configuration source could not be opened.
func SensitiveField(key string) bool {
	if i := strings.LastIndexByte(key, '.'); i >= 0 && SensitiveField(key[i+1:]) {
		return true
	}
	k := strings.Map(func(r rune) rune {
		switch r {
		case '-', '_', '.', ' ':
			return -1
		}
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, key)
	switch k {
	case "authorization", "proxyauthorization", "cookie", "setcookie", "password", "passwd", "secret", "accesskey", "accesskeyid", "accesskeysecret", "apikey", "privatekey", "token", "accesstoken", "refreshtoken", "dsn":
		return true
	}
	return false
}
