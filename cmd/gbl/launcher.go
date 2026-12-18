// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The shared launcher delegates to each project's module, so its protocol
// is independent of the framework release. The original package is v1.
// A breaking protocol change can use a versioned entry point under it.
const launcherPackage = framework + "/cmd/gbl/internal/launcher"

// checkLauncher reads build metadata without running a binary found on PATH.
// Never replace an incompatible adapter or an unrelated command during init.
func checkLauncher(path string) error {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read launcher build information: %w", err)
	}
	return checkLauncherPackage(info.Path)
}

// checkLauncherPackage accepts the expected launcher package and rejects incompatible commands.
func checkLauncherPackage(pkg string) error {
	if pkg == launcherPackage {
		return nil
	}
	if strings.HasPrefix(pkg, launcherPackage+"/v") {
		return fmt.Errorf("incompatible GBL launcher %q, expected %q", pkg, launcherPackage)
	}
	return fmt.Errorf("unrelated command %q", pkg)
}

// buildLauncher compiles the shared launcher package to the requested output path.
func buildLauncher(output string) error {
	cmd := exec.Command("go", "build", "-o", output, launcherPackage)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// missingLaunchers checks every target before the first build or write.
func missingLaunchers(paths []string) ([]string, error) {
	var missing []string
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, path)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("refusing to replace %s", path)
		}
		if err := checkLauncher(path); err != nil {
			return nil, fmt.Errorf("refusing to replace %s: %w", path, err)
		}
	}
	return missing, nil
}

// installLaunchers builds one executable and publishes it under every missing launcher name.
func installLaunchers(paths []string, build func(string) error) error {
	missing, err := missingLaunchers(paths)
	if err != nil || len(missing) == 0 {
		return err
	}
	for _, path := range missing {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
	}
	stage, err := os.MkdirTemp(filepath.Dir(missing[0]), ".gbl-install-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	built := filepath.Join(stage, filepath.Base(missing[0]))
	if err := build(built); err != nil {
		return err
	}
	for _, path := range missing {
		if err := publishLauncher(built, path); err != nil {
			return err
		}
	}
	return nil
}

// publishLauncher installs a completed launcher without overwriting a concurrently created file.
func publishLauncher(built, path string) error {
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
		if errors.Is(err, os.ErrExist) && checkLauncher(path) == nil {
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
