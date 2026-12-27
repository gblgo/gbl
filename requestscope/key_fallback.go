// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build !gc || purego || (!amd64 && !arm64)

package requestscope

import (
	"bytes"
	"runtime"
)

// The portable fallback is slower. Fail closed if the traceback format
// changes: a shared default key would mix headers between unrelated requests.
func currentKey() uint64 {
	var buf [96]byte
	line := buf[:runtime.Stack(buf[:], false)]
	if rest, ok := bytes.CutPrefix(line, []byte("goroutine ")); ok {
		var id uint64
		for _, c := range rest {
			if c == ' ' && id != 0 {
				return id
			}
			if c < '0' || c > '9' {
				break
			}
			id = id*10 + uint64(c-'0')
		}
	}
	panic("gbl: cannot identify current goroutine")
}
