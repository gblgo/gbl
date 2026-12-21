// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// scanPlan stores source selection rules and the location of their declaring annotation.
type scanPlan struct {
	// rules lists compiled file selection patterns in annotation order.
	rules []*scanRule
	// scanAt locates the first Scan annotation for duplicate declaration diagnostics.
	scanAt token.Position
}

// setScan reads one @Scan on func main. Parse a Go call so commas, escapes and
// whitespace inside quoted arguments cannot change how rules are separated.
func (r *scanPlan) setScan(tail string, pos token.Position) error {
	if r.scanAt.IsValid() {
		return fmt.Errorf("%s: duplicate @Scan (first declared at %s)", pos, r.scanAt)
	}
	expr, err := parser.ParseExpr(scanDirective + tail)
	call, ok := expr.(*ast.CallExpr)
	if err != nil || !ok || len(call.Args) == 0 || call.Ellipsis.IsValid() {
		return fmt.Errorf(`%s: expected @Scan("directory", "*Handler.go") with at least one rule`, pos)
	}
	if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != scanDirective {
		return fmt.Errorf("%s: invalid @Scan arguments", pos)
	}
	checked := make(map[string]bool)
	for _, arg := range call.Args {
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || !strings.HasPrefix(lit.Value, `"`) {
			return fmt.Errorf("%s: @Scan rules must be double-quoted strings", pos)
		}
		rule, err := strconv.Unquote(lit.Value)
		if err != nil {
			return fmt.Errorf("%s: invalid @Scan string: %w", pos, err)
		}
		pattern, err := scanPattern(rule, checked)
		if err != nil {
			return fmt.Errorf("%s: @Scan(%q): %w", pos, rule, err)
		}
		r.rules = append(r.rules, pattern)
	}
	r.scanAt = pos
	return nil
}

// scanRule pairs a compiled source path pattern with a Go package listing target.
type scanRule struct {
	// Regexp matches slash-separated source paths relative to the application.
	*regexp.Regexp
	// target limits package listing to the rule's longest fixed directory prefix.
	target string
}

// scanTarget restricts go list to the longest fixed directory prefix.
// Explicitly naming directories normally skipped by ./... would change
// which packages Go considers, so stop before those segments as well.
func scanTarget(dirs []string) string {
	for i, dir := range dirs {
		if strings.ContainsAny(dir, "*@") || strings.Contains(dir, "...") ||
			strings.HasPrefix(dir, ".") || strings.HasPrefix(dir, "_") ||
			dir == "testdata" || dir == "vendor" {
			if i == 0 {
				return allPackages
			}
			return "./" + strings.Join(dirs[:i], "/") + "/..."
		}
	}
	return "./" + strings.Join(dirs, "/")
}

// scanPattern compiles a case-sensitive rule against a slash-separated path
// relative to the application. Bare Go filenames match at any depth. A plain
// directory includes its whole subtree. ** consumes zero or more directories.
func scanPattern(rule string, checked map[string]bool) (*scanRule, error) {
	rule = strings.TrimPrefix(rule, "./")
	rule = strings.TrimSuffix(rule, "/")
	if rule == "." {
		rule = "*.go"
	}
	if strings.TrimSpace(rule) == "" || strings.ContainsAny(rule, "\x00\r\n\\:") {
		return nil, fmt.Errorf("use a relative path with / separators")
	}
	if !strings.HasSuffix(rule, goFileSuffix) {
		rule += "/**/*.go"
	} else if !strings.Contains(rule, "/") {
		rule = "**/" + rule
	}
	var pattern strings.Builder
	pattern.WriteString("^")
	parts := strings.Split(rule, "/")
	prefix := "."
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("expected a path within the application directory")
		}
		if strings.Contains(part, "*") {
			prefix = ""
		}
		if prefix != "" && i < len(parts)-1 {
			dir := filepath.Join(prefix, part)
			if !checked[dir] {
				if err := checkScanDir(prefix, part); err != nil {
					return nil, err
				}
				checked[dir] = true
			}
			prefix = dir
		}
		if part == "**" {
			pattern.WriteString(`(?:[^/]+/)*`)
			continue
		}
		if strings.Contains(part, "**") {
			return nil, fmt.Errorf("** must be a whole directory segment")
		}
		pattern.WriteString(strings.ReplaceAll(regexp.QuoteMeta(part), `\*`, "[^/]*"))
		if i < len(parts)-1 {
			pattern.WriteByte('/')
		}
	}
	pattern.WriteString("$")
	compiled, err := regexp.Compile(pattern.String())
	if err != nil {
		return nil, err
	}
	return &scanRule{compiled, scanTarget(parts[:len(parts)-1])}, nil
}

// checkScanDir checks the spelling returned by the directory, since Stat can
// accept different casing on Windows and case-insensitive macOS volumes.
func checkScanDir(parent, name string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == name && entry.IsDir() {
			return nil
		}
	}
	return fmt.Errorf("directory %q not found (paths are case-sensitive)", filepath.Join(parent, name))
}

// targets removes duplicate and overlapping go list patterns. Filename
// matching still runs on active files, including for a bare filename rule.
func (r *scanPlan) targets() []string {
	if len(r.rules) == 0 {
		return []string{allPackages}
	}
	seen := make(map[string]bool)
	for _, rule := range r.rules {
		if rule.target == allPackages {
			return []string{allPackages}
		}
		seen[rule.target] = true
	}
	var targets []string
	for target := range seen {
		dir := strings.TrimPrefix(strings.TrimSuffix(target, "/..."), "./")
		covered := false
		for ; dir != "."; dir = path.Dir(dir) {
			if scope := "./" + dir + "/..."; target != scope && seen[scope] {
				covered = true
				break
			}
		}
		if !covered {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	return targets
}

// matches accepts every eligible subpackage file when @Scan is absent.
// Otherwise, it stops at the first matching rule. scanPackage scans each
// selected file once, even when several rules match.
func (r *scanPlan) matches(dir, file string) bool {
	if len(r.rules) == 0 {
		return true
	}
	name := dir + "/" + file
	for _, pattern := range r.rules {
		if pattern.MatchString(name) {
			return true
		}
	}
	return false
}
