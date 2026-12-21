// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build !unix

package main

import (
	"os"
	"os/exec"
	"strconv"
)

// startTool runs a child with the launcher's standard streams.
func startTool(path string, args []string) error {
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// cancelDebugGenerator includes the generator's children on Windows and
// falls back to killing the direct child if task kill fails.
func cancelDebugGenerator(cmd *exec.Cmd) {
	if !isWindows {
		return
	}
	cmd.Cancel = func() error {
		if err := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
