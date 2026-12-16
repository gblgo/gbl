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

// Only active non-test files can declare routes. In-package test files
// can also declare names which the generated imports must avoid.
type sourcePackage struct {
	Dir, ImportPath, Name          string
	GoFiles, CgoFiles, TestGoFiles []string
	Module                         struct{ Path string }
	Error                          *struct{ Err string }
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

// A hint only chooses whether to split go list into two calls. If the
// bounded probe misses a rule, the full listing is still filtered using
// the active files returned by Go, including platform-specific entry points.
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
	}
	return false
}

// discovery holds the scan rules and declarations for one invocation.
// Only validated calls and reserved names are needed to generate source.
type discovery struct {
	root     sourcePackage
	plan     scanPlan
	routes   routeSet
	reserved map[string]bool
}

// Request "." first so the active entry point determines the scan rules.
// Without a possible @Scan, stream all packages in one go list invocation.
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
	return renderRoutes(d.routes.calls, d.reserved)
}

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
	for _, file := range append(pkg.GoFiles, pkg.CgoFiles...) {
		if !d.plan.matches(dir, file) {
			continue
		}
		if pkg.Error != nil {
			return errors.New(pkg.Error.Err)
		}
		if err := d.scanFile(filepath.Join(pkg.Dir, file), pkg.ImportPath); err != nil {
			return err
		}
	}
	return nil
}

// Unannotated files still matter when they declare a possible import alias.
func (d *discovery) scanFile(file, pkg string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return d.parseSource(file, pkg, data)
}
