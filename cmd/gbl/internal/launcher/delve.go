// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// runDelve preserves the native Go extension's DAP connection and test filter.
// Only GBL launches and Debug Test set the marker. Version queries, attach and
// unrelated debug sessions go straight to the installed debugger.
func runDelve(args []string) error {
	path, err := findDelve()
	if err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "dap" && os.Getenv("GBL_DEBUG_ROUTES") == "1" {
		return runDebugDAP(path, args)
	}
	return startTool(path, args)
}

// findDelve also checks the default go install locations, since the Go
// extension can find dlv there even when the directory isn't on PATH.
func findDelve() (string, error) {
	if path := os.Getenv("GBL_DLV"); path != "" {
		if !filepath.IsAbs(path) {
			return "", errors.New("GBL_DLV must be an absolute path to Delve")
		}
		self, _ := os.Executable()
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if current, err := os.Stat(self); err == nil && os.SameFile(info, current) {
			return "", errors.New("GBL_DLV points to the launcher itself")
		}
		return exec.LookPath(path)
	}
	if path, err := exec.LookPath("dlv"); err == nil {
		return path, nil
	}
	var env struct{ GOBIN, GOPATH string }
	data, err := exec.Command("go", "env", "-json", "GOBIN", "GOPATH").Output()
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return "", err
	}
	dirs := []string{env.GOBIN}
	for _, root := range filepath.SplitList(env.GOPATH) {
		dirs = append(dirs, filepath.Join(root, "bin"))
	}
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			if path, err := exec.LookPath(filepath.Join(dir, "dlv")); err == nil {
				return path, nil
			}
		}
	}
	return "", errors.New("delve not found: install dlv with the Go extension or set GBL_DLV to its absolute path")
}
