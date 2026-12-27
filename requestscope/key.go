// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build gc && !purego && (amd64 || arm64)

package requestscope

// currentKey reads the runtime's current g as an opaque identity, never a
// field within it. This depends on the gc ABI, not on a stable Go API.
func currentKey() uint64
