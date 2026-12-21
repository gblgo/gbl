// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
	"github.com/gblgo/gbl/cmd/gbl/internal/overlay"
)

// runGo is the workspace's go.alternateTools.go entry. Only go test
// invocations launched from the workspace root can receive a route overlay.
func runGo(args []string) error {
	goTool, err := exec.LookPath(cli.GoTool)
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] != cli.Test || !inTestRoot(os.Getenv(cli.TestRootEnv)) {
		return startTool(goTool, args)
	}

	// Resolve annotations with the project's GBL version, including replace
	// directives. Keep generator output separate from go test -json.
	params := []string{cli.Run, cliPackage, cli.TestSource}
	cmd := exec.Command(goTool, append(params, args[1:]...)...)
	src, err := frameworkOutput(cmd)
	if err != nil {
		return fmt.Errorf("preparing test routes: %v", err)
	}
	if len(src) == 0 {
		return startTool(goTool, args)
	}
	return overlay.Run(goTool, cli.Test, args[1:], src, nil)
}

// inTestRoot checks whether GBL_TEST_ROOT and the working directory refer
// to the same directory, regardless of path spelling. If the variable is
// unset, either lookup fails, or the directories differ, runGo forwards
// the original command without generating routes.
func inTestRoot(root string) bool {
	if root == "" {
		return false
	}
	info, err := os.Stat(root)
	if err != nil {
		return false
	}
	cwd, err := os.Stat(".")
	return err == nil && os.SameFile(info, cwd)
}
