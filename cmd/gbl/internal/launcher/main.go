// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Command launcher is the small, version-independent executable installed as
// gbl. Resolve the real command in the caller's module, including local replaces.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// main runs the selected launcher mode and preserves command failure exit codes.
func main() {
	if err := run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "gbl:", err)
		os.Exit(1)
	}
}

// run selects a launcher mode by executable name or invokes the project's GBL command.
func run() error {
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "gbl-dlv":
		return runDelve(os.Args[1:])
	case "gbl-go":
		return runGo(os.Args[1:])
	}
	args := append([]string{"run", "github.com/gblgo/gbl/cmd/gbl"}, os.Args[1:]...)
	cmd := exec.Command("go", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
