// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build unix

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// startTool replaces the launcher, preserving signals and inherited file descriptors.
func startTool(path string, args []string) error {
	return syscall.Exec(path, append([]string{path}, args...), os.Environ())
}

// cancelDebugGenerator isolates go run and its children in a process group
// so cancellation can stop the entire generator without signaling the editor.
func cancelDebugGenerator(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != syscall.ESRCH {
			return err
		}
		return os.ErrProcessDone
	}
}
