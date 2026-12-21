// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Package cli defines the command names and options shared by gbl and its adapters.
package cli

import (
	"encoding/json"
	"os/exec"
)

// Module paths and executable names used during installation and dispatch.
const (
	Framework = "github.com/gblgo/gbl"
	Package   = Framework + "/cmd/gbl"

	Launcher     = "gbl"
	DelveAdapter = "gbl-dlv"
	GoAdapter    = "gbl-go"
	GoTool       = "go"
	Delve        = "dlv"
)

// Commands invoked by users, IDE tasks and Go tool wrappers.
const (
	Init          = "init"
	CheckLauncher = "check-launcher"
	Run           = "run"
	Test          = "test"
	Build         = "build"
	Prepare       = "prepare"
	PrepareTest   = "prepare-test"
	TestSource    = "test-source"
	DebugFlags    = "debug-flags"
	CoverTool     = "cover-tool"
)

// Environment variables read by the adapters and the Go tool.
const (
	DebugRoutesEnv     = "GBL_DEBUG_ROUTES"
	DebugRoutesEnabled = "1"
	TestRootEnv        = "GBL_TEST_ROOT"
	DelveEnv           = "GBL_DLV"
	GoFlagsEnv         = "GOFLAGS"
)

// GoEnv contains the installation locations reported by the active Go tool.
type GoEnv struct {
	GOBIN, GOPATH string
}

// ReadGoEnv uses the same Go installation as the project commands.
func ReadGoEnv() (GoEnv, error) {
	var env GoEnv
	data, err := exec.Command(GoTool, "env", "-json", "GOBIN", "GOPATH").Output()
	if err != nil {
		return env, err
	}
	err = json.Unmarshal(data, &env)
	return env, err
}
