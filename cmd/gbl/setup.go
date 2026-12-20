// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// initializeProject installs shared tools, omitting editor files in launcher-only mode.
func initializeProject(args []string, persistPath func(home, bin string) error) error {
	vscode := len(args) == 1 && args[0] == "--vscode"
	launcherOnly := len(args) == 1 && args[0] == "--launcher-only"
	if len(args) > 0 && !vscode && !launcherOnly {
		return errors.New("usage: gbl init [--vscode|--launcher-only]")
	}
	cmd := exec.Command("go", "list", "-find", "-f", "{{.Name}}", ".")
	cmd.Stderr = os.Stderr
	name, err := cmd.Output()
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(name)) != "main" {
		return errors.New("run init in the application's main package")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var configs []ideFile
	var adapter, message string
	if vscode {
		adapter = adapterPath(home)
		configs, message, err = planVSCode(adapter)
	} else if !launcherOnly {
		configs, err = planIDE()
	}
	if err != nil {
		return err
	}
	path, addPath, err := launcherPath(home)
	if err != nil {
		return err
	}
	tools := []string{path}
	if vscode {
		tools = append(tools, adapter, goAdapterPath(adapter))
	}
	if err := installLaunchers(tools, buildLauncher); err != nil {
		return err
	}
	if addPath {
		if err := persistPath(home, filepath.Dir(path)); err != nil {
			return fmt.Errorf("adding %s to the user PATH: %w", filepath.Dir(path), err)
		}
	}
	fmt.Println("GBL launcher:", path)
	if addPath {
		fmt.Println("Open a new terminal to pick up the user PATH. Restart an IDE hosting your terminal.")
	}
	if launcherOnly {
		return nil
	}
	if vscode {
		if err := writeIDEFiles(".vscode", configs); err != nil {
			return err
		}
		fmt.Println(message)
		return nil
	}
	if err := installIDE(configs); err != nil {
		return err
	}
	fmt.Println("GoLand: GBL (Run/Debug) and GBL Test in .run")
	return nil
}

// launcherPath never selects an arbitrary writable directory from PATH. Use a
// Go bin directory already on PATH, or a dedicated directory under the home.
func launcherPath(home string) (string, bool, error) {
	path, err := exec.LookPath("gbl")
	if err == nil {
		if err := checkLauncher(path); err != nil {
			return "", false, fmt.Errorf("another gbl command already exists at %s: %w", path, err)
		}
		return path, false, nil
	}
	if !errors.Is(err, exec.ErrNotFound) {
		return "", false, err
	}

	var env struct{ GOBIN, GOPATH string }
	out, err := exec.Command("go", "env", "-json", "GOBIN", "GOPATH").Output()
	if err != nil {
		return "", false, err
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return "", false, err
	}
	bins := []string{env.GOBIN, filepath.Join(home, "go", "bin")}
	if roots := filepath.SplitList(env.GOPATH); len(roots) > 0 && roots[0] != "" {
		bins = append(bins, filepath.Join(roots[0], "bin"))
	}
	exe, fallback := "gbl", filepath.Join(home, ".gbl", "bin")
	if runtime.GOOS == "windows" {
		exe = "gbl.exe"
	} else {
		bins = append(bins, filepath.Join(home, ".local", "bin"))
	}
	for _, dir := range append(bins, fallback) {
		if filepath.IsAbs(dir) && onPath(os.Getenv("PATH"), dir) {
			return filepath.Join(dir, exe), false, nil
		}
	}
	if !filepath.IsAbs(fallback) || strings.ContainsRune(fallback, os.PathListSeparator) {
		return "", false, fmt.Errorf("invalid launcher directory %q", fallback)
	}
	return filepath.Join(fallback, exe), true, nil
}

// onPath checks cleaned PATH entries for dir using case-insensitive matching on Windows.
func onPath(path, dir string) bool {
	dir = filepath.Clean(dir)
	for _, item := range filepath.SplitList(path) {
		item = filepath.Clean(item)
		if item == dir || (runtime.GOOS == "windows" && strings.EqualFold(item, dir)) {
			return true
		}
	}
	return false
}
