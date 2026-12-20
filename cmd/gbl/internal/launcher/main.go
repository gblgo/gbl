// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Command launcher is the small, version-independent executable installed as
// gbl. Resolve the real command in the caller's module, including local replaces.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const framework = "github.com/gblgo/gbl"
const cliPackage = framework + "/cmd/gbl"
const missingCLIError = "no required module provides package " + cliPackage + "; to add it:\n\tgo get " + cliPackage
const frameworkDependencyHint = "WARN GBL framework dependency is missing or does not include the CLI.\nTo add it: go get " + framework

var missingCLIErrors = []string{missingCLIError, strings.ReplaceAll(missingCLIError, "\n", "\r\n")}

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
	args := append([]string{"run", cliPackage}, os.Args[1:]...)
	cmd := exec.Command("go", args...)
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	stderr := &frameworkStderr{output: os.Stderr}
	cmd.Stderr = stderr
	err := cmd.Run()
	return errors.Join(err, stderr.flush())
}

type frameworkStderr struct {
	output  io.Writer
	pending string
}

func (w *frameworkStderr) Write(data []byte) (int, error) {
	w.pending += string(data)
	for _, diagnostic := range missingCLIErrors {
		w.pending = strings.ReplaceAll(w.pending, diagnostic, frameworkDependencyHint)
	}
	keep := 0
	for _, diagnostic := range missingCLIErrors {
		for length := min(len(w.pending), len(diagnostic)-1); length > keep; length-- {
			if strings.HasSuffix(w.pending, diagnostic[:length]) {
				keep = length
				break
			}
		}
	}
	end := len(w.pending) - keep
	_, err := io.WriteString(w.output, w.pending[:end])
	w.pending = w.pending[end:]
	return len(data), err
}

func (w *frameworkStderr) flush() error {
	_, err := io.WriteString(w.output, w.pending)
	w.pending = ""
	return err
}
