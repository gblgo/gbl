// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const launcherPackage = framework + "/cmd/gbl/internal/launcher"

// initialize checks the project and any existing configurations before changing
// the user's environment. The launcher is shared, the configurations are local.
func initialize(persistPath func(home, bin string) error) error {
	return initializeProject(persistPath, false)
}

func initializeProject(persistPath func(home, bin string) error, vscode bool) error {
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
	} else {
		configs, err = planIDE()
	}
	if err != nil {
		return err
	}
	path, addPath, err := launcherPath(home)
	if err != nil {
		return err
	}
	if err := installLauncher(path); err != nil {
		return err
	}
	if vscode {
		for _, tool := range []string{adapter, goAdapterPath(adapter)} {
			if err := installLauncher(tool); err != nil {
				return err
			}
		}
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
		if !isLauncher(path) {
			return "", false, fmt.Errorf("another gbl command already exists at %s", path)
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

// isLauncher distinguishes our executable from unrelated tools with the same
// name. A later init reuses it without replacing a running Windows executable.
func isLauncher(path string) bool {
	info, err := buildinfo.ReadFile(path)
	return err == nil && info.Path == launcherPackage
}

func installLauncher(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().IsRegular() && isLauncher(path) {
			return nil
		}
		return fmt.Errorf("refusing to replace %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".gbl-install-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	built := filepath.Join(stage, filepath.Base(path))
	cmd := exec.Command("go", "build", "-o", built, launcherPackage)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	// Link the finished executable in one step, without replacing a file
	// created by another process between the initial check and the build.
	if err := os.Link(built, path); err == nil {
		return nil
	}
	// Some sandbox policies and filesystems forbid hard links. Exclusive
	// creation retains the same protection against overwriting another tool.
	src, err := os.Open(built)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		if errors.Is(err, os.ErrExist) && isLauncher(path) {
			return nil
		}
		return err
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}
