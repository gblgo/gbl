// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build unix

package main

import (
	"os"
	"syscall"
)

// Replace the launcher to preserve signals and Delve's log descriptor 3.
func startTool(path string, args []string) error {
	return syscall.Exec(path, append([]string{path}, args...), os.Environ())
}
