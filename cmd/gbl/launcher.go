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
	"runtime/debug"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

// The launcher delegates to each project's module; its build records the framework release.
const (
	launcherPackage      = cli.Package + "/internal/launcher"
	launcherBackupPrefix = ".gbl-previous-"
)

func reportLauncherVersion() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, _, err := launcherPath(home)
	if err != nil {
		return err
	}
	version, err := projectLauncherVersion()
	if err != nil {
		return err
	}
	current, err := checkLauncherVersion(path, version)
	if err != nil {
		return err
	}
	if current {
		fmt.Println("up-to-date")
	} else {
		fmt.Println("outdated")
	}
	return nil
}

// projectLauncherVersion resolves the framework selected by the calling module.
func projectLauncherVersion() (string, error) {
	cmd := exec.Command(cli.GoTool, "list", "-m", "-json", framework)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return "", err
	}
	var module debug.Module
	if err := json.Unmarshal(data, &module); err != nil {
		return "", err
	}
	return launcherModuleVersion(module), nil
}

// launcherFrameworkVersion finds GBL as the main module or a dependency.
// An empty result means the binary lacks the required module metadata.
func launcherFrameworkVersion(info *debug.BuildInfo) string {
	if info != nil {
		if info.Main.Path == framework {
			return launcherModuleVersion(info.Main)
		}
		for _, dep := range info.Deps {
			if dep != nil && dep.Path == framework {
				return launcherModuleVersion(*dep)
			}
		}
	}
	return ""
}

// launcherModuleVersion uses the replacement release when available. Local
// replacements share (devel), so editing their source alone cannot trigger init.
func launcherModuleVersion(module debug.Module) string {
	if module.Replace != nil {
		module = *module.Replace
	}
	if module.Version != "" {
		return module.Version
	}
	return "(devel)"
}

// readLauncher checks the package and returns the inspected file's identity
// so an update can detect a concurrent replacement before publication.
func readLauncher(path string) (*debug.BuildInfo, os.FileInfo, error) {
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("refusing to replace %s", path)
	}
	// Windows obtains Lstat file IDs lazily; freeze identity before opening the file.
	if !os.SameFile(entry, entry) {
		return nil, nil, fmt.Errorf("cannot identify launcher %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = file.Close() }()
	identity, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(entry, identity) {
		return nil, nil, fmt.Errorf("launcher changed during inspection: %s", path)
	}
	info, err := buildinfo.Read(file)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read launcher build information: %w", err)
	}
	if err := checkLauncherPackage(info.Path); err != nil {
		return nil, nil, err
	}
	if launcherFrameworkVersion(info) == "" {
		return nil, nil, fmt.Errorf("launcher has no framework module information: %s", path)
	}
	return info, identity, nil
}

// checkLauncher reads build metadata without running a binary found on PATH.
func checkLauncher(path string) error {
	_, _, err := readLauncher(path)
	return err
}

// checkLauncherVersion treats a missing binary as installable. An unrelated
// or unreadable binary stops installation.
func checkLauncherVersion(path, expectedVersion string) (bool, error) {
	info, _, err := readLauncher(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return launcherFrameworkVersion(info) == expectedVersion, nil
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
	// Local checkout VCS pseudo-versions must not masquerade as a selected module release.
	cmd := exec.Command(cli.GoTool, cli.Build, "-buildvcs=false", "-o", output, launcherPackage)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// launchersToInstall checks every destination before any tools are built.
func launchersToInstall(paths []string, version string) ([]string, error) {
	var pending []string
	for _, path := range paths {
		current, err := checkLauncherVersion(path, version)
		if err != nil {
			return nil, fmt.Errorf("refusing to replace %s: %w", path, err)
		}
		if !current {
			pending = append(pending, path)
		}
	}
	return pending, nil
}

// installLaunchers builds once for missing or differently versioned compatible launchers.
func installLaunchers(paths []string, build func(string) error) error {
	version, err := projectLauncherVersion()
	if err != nil {
		return err
	}
	pending, err := launchersToInstall(paths, version)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		cleanupPreviousLaunchers(paths)
		return nil
	}
	for _, path := range pending {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
	}
	stage, err := os.MkdirTemp(filepath.Dir(pending[0]), ".gbl-install-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	built := filepath.Join(stage, filepath.Base(pending[0]))
	if err := build(built); err != nil {
		return err
	}
	for _, path := range pending {
		if err := updateLauncher(built, path, version); err != nil {
			return err
		}
	}
	cleanupPreviousLaunchers(paths)
	return nil
}

// cleanupPreviousLaunchers retries removal of compatible backups left by
// earlier updates. Running executables may remain locked on Windows.
func cleanupPreviousLaunchers(paths []string) {
	visited := make(map[string]bool)
	for _, path := range paths {
		dir := filepath.Dir(path)
		if visited[dir] {
			continue
		}
		visited[dir] = true
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), launcherBackupPrefix) {
				previous := filepath.Join(dir, entry.Name())
				if checkLauncher(previous) == nil {
					_ = os.Remove(previous)
				}
			}
		}
	}
}

// updateLauncher publishes one staged binary. Rollback is per destination,
// so a later adapter failure leaves earlier successful updates in place.
func updateLauncher(built, path, version string) error {
	info, identity, err := readLauncher(path)
	if errors.Is(err, os.ErrNotExist) {
		return publishLauncher(built, path)
	}
	if err != nil {
		return errors.Join(os.ErrExist, err)
	}
	if launcherFrameworkVersion(info) == version {
		return nil
	}
	latest, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !latest.Mode().IsRegular() || !os.SameFile(identity, latest) {
		return fmt.Errorf("launcher changed during update: %s", path)
	}

	backup, err := os.CreateTemp(filepath.Dir(path), launcherBackupPrefix+"*")
	if err != nil {
		return err
	}
	backupPath := backup.Name()
	if err := backup.Close(); err != nil {
		return errors.Join(err, os.Remove(backupPath))
	}
	// Windows allows renaming a running executable, but not overwriting it.
	if err := os.Rename(path, backupPath); err != nil {
		return errors.Join(err, os.Remove(backupPath))
	}
	// Restore without replacing a file created concurrently. Keep a failed
	// restore's backup available for recovery.
	restore := func(cause error) error {
		if err := publishLauncher(backupPath, path); err != nil {
			return errors.Join(cause, fmt.Errorf("restoring launcher from %s: %w", backupPath, err))
		}
		_ = os.Remove(backupPath)
		return cause
	}
	moved, err := os.Lstat(backupPath)
	if err != nil || !moved.Mode().IsRegular() || !os.SameFile(identity, moved) {
		return restore(errors.Join(fmt.Errorf("launcher changed during update: %s", path), err))
	}
	if err := publishLauncher(built, path); err != nil {
		return restore(err)
	}
	// A running Windows caller may retain the old file until it exits.
	_ = os.Remove(backupPath)
	return nil
}

// publishLauncher installs a completed launcher without overwriting a concurrently created file.
func publishLauncher(built, path string) error {
	if err := os.Link(built, path); err == nil {
		return nil
	}
	src, err := os.Open(built)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			expected, _, expectedErr := readLauncher(built)
			actual, _, actualErr := readLauncher(path)
			if expectedErr == nil && actualErr == nil &&
				launcherFrameworkVersion(expected) == launcherFrameworkVersion(actual) {
				return nil
			}
		}
		return err
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
