// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"bytes"
	"io"
	"os"
	"sync"
)

// Constants used only by this file: the ANSI SGR sequences that tint the level
// label on a terminal and the bound for the label scan.
const (
	// Automatic level tinting is enabled only for supported terminals at construction.
	// restores default terminal attributes after a tint
	ansiReset = "\x1b[0m"
	// tint of ERROR labels
	ansiRed = "\x1b[31m"
	// tint of INFO labels
	ansiGreen = "\x1b[32m"
	// tint of WARN labels
	ansiYellow = "\x1b[33m"

	// maxLevelScanTokens bounds the level search across optional date, time and source-position prefixes.
	maxLevelScanTokens = 4
	// largest tinted log line retained by the scratch pool
	maxPooledColorCapacity = 256 << 10
)

// levelColor maps a log level label to its terminal tint: ordinary info in
// green, warnings in yellow, errors in red.
var levelColor = map[string]string{
	"INFO":  ansiGreen,
	"WARN":  ansiYellow,
	"ERROR": ansiRed,
}

// findLevel returns the first known level token within maxLevelScanTokens, including its byte range and tint.
func findLevel(p []byte) (start, end int, ansi string, found bool) {
	for offset, scanned := 0, 0; offset < len(p) && scanned < maxLevelScanTokens; scanned++ {
		for offset < len(p) && isASCIIWhitespace(p[offset]) {
			offset++
		}
		if offset == len(p) {
			break
		}
		start := offset
		for offset < len(p) && !isASCIIWhitespace(p[offset]) {
			offset++
		}
		if color, ok := levelColor[string(p[start:offset])]; ok {
			return start, offset, color, true
		}
	}
	return 0, 0, "", false
}

// isASCIIWhitespace recognizes the six ASCII whitespace bytes: space, tab,
// newline, vertical tab, form feed and carriage return.
func isASCIIWhitespace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

// colorBufPool reuses tinting buffers within maxPooledColorCapacity; larger lines may allocate again.
var colorBufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// colorWriter optionally tints the first recognized level token and otherwise forwards bytes unchanged.
type colorWriter struct {
	// w is the wrapped console destination
	w io.Writer
	// enabled records whether ANSI coloring is active
	enabled bool
}

// Write tints the level label when enabled and forwards the line to the
// underlying console. It reports the original byte count to the caller so
// log.Logger sees the whole line consumed; the extra escape bytes belong to this writer.
func (c colorWriter) Write(p []byte) (int, error) {
	if !c.enabled {
		return c.w.Write(p)
	}

	levelStart, levelEnd, color, found := findLevel(p)
	if !found {
		return c.w.Write(p)
	}

	buf := colorBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	buf.Write(p[:levelStart])
	buf.WriteString(color)
	buf.Write(p[levelStart:levelEnd])
	buf.WriteString(ansiReset)
	buf.Write(p[levelEnd:])
	_, err := c.w.Write(buf.Bytes())
	if buf.Cap() <= maxPooledColorCapacity {
		buf.Reset()
		colorBufPool.Put(buf)
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// noColorRequested reports whether the de facto NO_COLOR convention asks for
// plain output: the variable is set and non-empty, whatever it holds. It is
// consulted once, while the package-level engine builds its default logger.
func noColorRequested() bool {
	return os.Getenv("NO_COLOR") != empty
}

// consoleWriter disables level tinting for non-terminals, TERM=dumb, nonempty NO_COLOR, or failed Windows VT setup.
// The decision is made once during package initialization, so the environment
// must already be set before the process starts.
func consoleWriter(f *os.File) io.Writer {
	if noColorRequested() || os.Getenv("TERM") == "dumb" || !detectTerminal(f) {
		return f
	}
	return colorWriter{w: f, enabled: enableConsoleVT(f)}
}
