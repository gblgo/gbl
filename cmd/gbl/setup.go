// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

const (
	isWindows      = runtime.GOOS == "windows"
	launcherHome   = ".gbl"
	launcherBinDir = launcherHome + "/bin"

	goLandFlag = "--goland"
	vsCodeFlag = "--vscode"
	initUsage  = "gbl init [" + goLandFlag + "|" + vsCodeFlag + "]"
)

func executableName(name string) string {
	if isWindows {
		return name + ".exe"
	}
	return name
}

// Validate the entry point before writing any files or changing the user PATH.
func initializeProject(args []string, persistPath func(home, bin string) error) error {
	if len(args) > 1 || (len(args) == 1 && args[0] != goLandFlag && args[0] != vsCodeFlag) {
		return errors.New("usage: " + initUsage)
	}
	if err := listPackages(nil, []string{"."}, checkMainPackage); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == goLandFlag {
		return initializeGoLand()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return initializeLauncher(home, nil, persistPath)
	}
	return initializeVSCode(home, persistPath)
}

// initializeLauncher installs the shared command and any requested adapters.
func initializeLauncher(home string, adapters []string, persistPath func(home, bin string) error) error {
	path, addPath, err := launcherPath(home)
	if err != nil {
		return err
	}
	tools := append([]string{path}, adapters...)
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
	return nil
}

// launcherPath never selects an arbitrary writable directory from PATH. Use a
// Go bin directory already on PATH, or a dedicated directory under the home.
func launcherPath(home string) (string, bool, error) {
	path, err := exec.LookPath(cli.Launcher)
	if err == nil {
		if err := checkLauncher(path); err != nil {
			return "", false, fmt.Errorf("another gbl command already exists at %s: %w", path, err)
		}
		return path, false, nil
	}
	if !errors.Is(err, exec.ErrNotFound) {
		return "", false, err
	}

	env, err := cli.ReadGoEnv()
	if err != nil {
		return "", false, err
	}
	bins := []string{env.GOBIN, filepath.Join(home, "go", "bin")}
	if roots := filepath.SplitList(env.GOPATH); len(roots) > 0 && roots[0] != "" {
		bins = append(bins, filepath.Join(roots[0], "bin"))
	}
	exe, fallback := executableName(cli.Launcher), filepath.Join(home, launcherBinDir)
	if !isWindows {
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
		if item == dir || (isWindows && strings.EqualFold(item, dir)) {
			return true
		}
	}
	return false
}
