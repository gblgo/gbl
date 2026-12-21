// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
)

const (
	mainName       = "main"
	allPackages    = "./..."
	goFileSuffix   = ".go"
	testFileSuffix = "_test" + goFileSuffix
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

// activeFiles keeps the order reported by go list without extending its slices.
func (pkg sourcePackage) activeFiles(test bool) []string {
	var tests []string
	if test {
		tests = pkg.TestGoFiles
	}
	if len(pkg.CgoFiles) == 0 && len(tests) == 0 {
		return pkg.GoFiles
	}
	return slices.Concat(pkg.GoFiles, pkg.CgoFiles, tests)
}

// listPackages streams one record at a time. Close the pipe before waiting
// on early returns, including when an annotation error stops discovery.
func listPackages(flags, targets []string, visit func(sourcePackage) error) error {
	args := append([]string{"list", "-find", "-e", "-json=Dir,ImportPath,Name,GoFiles,CgoFiles,TestGoFiles,Module,Error"}, flags...)
	cmd := exec.Command(cli.GoTool, append(args, targets...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = out.Close()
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
			// Closing the pipe may cause a secondary broken-pipe error.
			// Preserve the original decoding or annotation diagnostic.
			_ = out.Close()
			_ = cmd.Wait()
			return err
		}
	}
}

// checkMainPackage validates the active entry point before init installs
// launchers or changes editor settings. A package may have zero routes.
func checkMainPackage(pkg sourcePackage) error {
	if pkg.Error != nil {
		return errors.New(pkg.Error.Err)
	}
	if pkg.Name != mainName {
		return errors.New("run init in the application's main package")
	}
	found := false
	for _, name := range pkg.activeFiles(false) {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != mainName {
				continue
			}
			if found || !isMainFunction(fn) {
				return errors.New("init requires exactly one func main() with no parameters or results")
			}
			found = true
		}
	}
	if !found {
		return errors.New("init requires func main() in an active non-test file")
	}
	return nil
}

// isMainFunction checks the entry signature shared by init and @Scan.
func isMainFunction(fn *ast.FuncDecl) bool {
	return fn.Name.Name == mainName && fn.Recv == nil && fn.Body != nil &&
		fn.Type.TypeParams == nil && fn.Type.Params.NumFields() == 0 && fn.Type.Results.NumFields() == 0
}

// mayHaveScan probes for a Scan directive to choose the initial package-listing scope.
func mayHaveScan() bool {
	entries, err := os.ReadDir(".")
	if err != nil {
		return true
	}
	buf := make([]byte, 4096)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, goFileSuffix) || strings.HasSuffix(name, testFileSuffix) ||
			name[0] == '.' || name[0] == '_' {
			continue
		}
		if fileMayHaveScan(name, buf) {
			return true
		}
	}
	return false
}

// A read error or an oversized line requires the full parser to decide.
func fileMayHaveScan(name string, buf []byte) bool {
	file, err := os.Open(name)
	if err != nil {
		return true
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(buf, cap(buf))
	for scanner.Scan() {
		if bytes.Contains(scanner.Bytes(), []byte("@"+scanDirective)) {
			return true
		}
	}
	return scanner.Err() != nil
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
		targets = append(targets, allPackages)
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
	if scoped && d.root.Name == mainName {
		if err := listPackages(flags, d.plan.targets(), d.scanPackage); err != nil {
			return nil, err
		}
	}
	if d.root.Name != mainName {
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
	if pkg.Name != mainName {
		return nil
	}
	for _, file := range pkg.activeFiles(test) {
		if err := d.scanFile(filepath.Join(pkg.Dir, file), ""); err != nil {
			return err
		}
	}
	return nil
}

// scanPackage scans eligible same-module subpackages selected by the scan plan.
func (d *discovery) scanPackage(pkg sourcePackage) error {
	if d.root.Name != mainName || pkg.Name == mainName || pkg.Dir == "" || pkg.Module.Path != d.root.Module.Path {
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
	files := pkg.activeFiles(false)
	if !slices.ContainsFunc(files, func(file string) bool { return d.plan.matches(dir, file) }) {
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
