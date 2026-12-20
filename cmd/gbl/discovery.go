// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// sourcePackage carries active-file and package metadata returned by the Go tool.
type sourcePackage struct {
	// Dir is the package's absolute source directory reported by go list.
	Dir string
	// ImportPath identifies the package for generated imports and import eligibility checks.
	ImportPath string
	// Name is the package declaration name used to distinguish main packages.
	Name string
	// GoFiles lists active Go source files without cgo or internal test files.
	GoFiles []string
	// CgoFiles lists active Go source files that import C.
	CgoFiles []string
	// TestGoFiles lists internal test files used to reserve names for test builds.
	TestGoFiles []string
	// Module identifies the module that owns this package.
	Module struct {
		// Path is the owning module's import path used to limit discovery to that module.
		Path string
	}
	// Error holds a package-loading failure reported by go list.
	Error *struct {
		// Err is the package-loading error message returned to the caller.
		Err string
	}
}

// listPackages streams one record at a time. Close the pipe before waiting
// on early returns, including when an annotation error stops discovery.
func listPackages(flags, targets []string, visit func(sourcePackage) error) error {
	args := append([]string{"list", "-find", "-e", "-json=Dir,ImportPath,Name,GoFiles,CgoFiles,TestGoFiles,Module,Error"}, flags...)
	cmd := exec.Command("go", append(args, targets...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	dec := json.NewDecoder(out)
	for {
		var pkg sourcePackage
		err = dec.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			return cmd.Wait()
		}
		if err == nil {
			err = visit(pkg)
		}
		if err != nil {
			out.Close()
			cmd.Wait()
			return err
		}
	}
}

// mayHaveScan probes for a Scan directive to choose the initial package-listing scope.
func mayHaveScan() bool {
	entries, _ := os.ReadDir(".")
	buf := make([]byte, 4096)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			name[0] == '.' || name[0] == '_' {
			continue
		}
		file, err := os.Open(name)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(buf, cap(buf))
		for scanner.Scan() {
			if bytes.Contains(scanner.Bytes(), []byte("@Scan")) {
				file.Close()
				return true
			}
		}
		file.Close()
		if scanner.Err() != nil {
			return true
		}
	}
	return false
}

// discovery holds the scan rules and declarations for one invocation.
// Only validated calls and reserved names are needed to generate source.
type discovery struct {
	// root is the entry package that determines the module and scan origin.
	root sourcePackage
	// plan holds the scan rules declared by the entry package.
	plan scanPlan
	// routes collects validated route declarations for generated registration.
	routes routeSet
	// groups maps each package to its independently declared route prefix.
	groups map[string]packageGroup
	// reserved records existing identifiers that generated import aliases must avoid.
	reserved map[string]bool
}

// discover lists active packages and renders the validated route table for a main package.
func discover(flags []string, test bool) ([]byte, error) {
	targets := []string{"."}
	scoped := mayHaveScan()
	if !scoped {
		targets = append(targets, "./...")
	}
	var d discovery
	if err := listPackages(flags, targets, func(pkg sourcePackage) error {
		if d.root.Dir == "" {
			return d.scanMain(pkg, test)
		}
		return d.scanPackage(pkg)
	}); err != nil {
		return nil, err
	}
	if scoped && d.root.Name == "main" {
		if err := listPackages(flags, d.plan.targets(), d.scanPackage); err != nil {
			return nil, err
		}
	}
	if d.root.Name != "main" {
		return nil, nil
	}
	if err := d.routes.applyGroups(d.groups); err != nil {
		return nil, err
	}
	return renderRoutes(d.routes.calls, d.reserved)
}

// scanMain records the root package and scans its active main-package source files.
func (d *discovery) scanMain(pkg sourcePackage, test bool) error {
	if pkg.Error != nil {
		return errors.New(pkg.Error.Err)
	}
	d.root = pkg
	if pkg.Name != "main" {
		return nil
	}
	files := append(pkg.GoFiles, pkg.CgoFiles...)
	if test {
		files = append(files, pkg.TestGoFiles...)
	}
	for _, file := range files {
		if err := d.scanFile(filepath.Join(pkg.Dir, file), ""); err != nil {
			return err
		}
	}
	return nil
}

// scanPackage scans eligible same-module subpackages selected by the scan plan.
func (d *discovery) scanPackage(pkg sourcePackage) error {
	if d.root.Name != "main" || pkg.Name == "main" || pkg.Dir == "" || pkg.Module.Path != d.root.Module.Path {
		return nil
	}
	dir, err := filepath.Rel(d.root.Dir, pkg.Dir)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(dir) || dir == "." || (len(d.plan.rules) == 0 && !canImport(d.root.ImportPath, pkg.ImportPath)) {
		return nil
	}
	dir = filepath.ToSlash(dir)
	files := append(pkg.GoFiles, pkg.CgoFiles...)
	selected := false
	for _, file := range files {
		if d.plan.matches(dir, file) {
			selected = true
			break
		}
	}
	if !selected {
		return nil
	}
	if pkg.Error != nil {
		return errors.New(pkg.Error.Err)
	}
	for _, file := range files {
		path := filepath.Join(pkg.Dir, file)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := d.parseSourceSelection(path, pkg.ImportPath, data, d.plan.matches(dir, file)); err != nil {
			return err
		}
	}
	return nil
}

// scanFile parses an active source file for routes, package prefixes and reserved names.
func (d *discovery) scanFile(file, pkg string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return d.parseSource(file, pkg, data)
}
