// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// annotation recognizes one line-comment directive.
var annotation = regexp.MustCompile(`^//\s*@([A-Za-z]+)\b(.*)$`)

const (
	scanDirective  = "Scan"
	groupDirective = "Group"
)

// directiveNames lists the supported case-sensitive annotations.
var directiveNames = [...]string{scanDirective, groupDirective, "Get", "Post", "Put", "Delete", "Patch", "Head", "Options"}

// directive retains an annotation and its source location.
type directive struct {
	// name and args identify the directive and its call arguments.
	name, args string
	// pos locates the directive for diagnostics.
	pos token.Position
}

// parseDirective reads supported case-sensitive annotations and ignores other names.
func parseDirective(fs *token.FileSet, comment *ast.Comment) (directive, error) {
	parts := annotation.FindStringSubmatch(comment.Text)
	if parts == nil {
		return directive{}, nil
	}
	name := parts[1]
	i := slices.IndexFunc(directiveNames[:], func(s string) bool { return strings.EqualFold(name, s) })
	if i < 0 {
		return directive{}, nil
	}
	pos := fs.Position(comment.Pos())
	if name != directiveNames[i] {
		return directive{}, fmt.Errorf("%s: @%s is case-sensitive, use @%s", pos, name, directiveNames[i])
	}
	return directive{name: name, args: strings.TrimSpace(parts[2]), pos: pos}, nil
}

// routePath accepts a single double-quoted absolute path. The shared
// route grammar checks its segments during registration.
func (a directive) routePath() (string, error) {
	tail := a.args
	if len(tail) < 4 || tail[0] != '(' || tail[len(tail)-1] != ')' {
		return "", fmt.Errorf("%s: expected @%s(\"/path\")", a.pos, a.name)
	}
	raw := strings.TrimSpace(tail[1 : len(tail)-1])
	path, err := strconv.Unquote(raw)
	if err != nil || !strings.HasPrefix(raw, "\"") || !strings.HasPrefix(path, "/") || strings.Trim(path, "/") == "" || strings.ContainsAny(path, "\r\n\x00") {
		return "", fmt.Errorf("%s: invalid @%s route path", a.pos, a.name)
	}
	return path, nil
}

// parseSourceDirective ignores route directives in files outside Scan's selection.
func parseSourceDirective(fs *token.FileSet, comment *ast.Comment, selected bool) (directive, error) {
	if !selected {
		parts := annotation.FindStringSubmatch(comment.Text)
		if parts == nil || !strings.EqualFold(parts[1], groupDirective) {
			return directive{}, nil
		}
	}
	return parseDirective(fs, comment)
}

// parseSource reads package prefixes and routes from an active selected source file.
func (d *discovery) parseSource(file, pkg string, data []byte) error {
	return d.parseSourceSelection(file, pkg, data, true)
}

// parseSourceSelection reads package prefixes even when Scan excludes a file's routes.
func (d *discovery) parseSourceSelection(file, pkg string, data []byte, selected bool) error {
	test := strings.HasSuffix(file, testFileSuffix)
	reserve := selected && pkg == "" &&
		(bytes.Contains(data, []byte(frameworkAlias)) || bytes.Contains(data, []byte(handlerAlias)))
	if !reserve && (test || !bytes.Contains(data, []byte("@"))) {
		return nil
	}
	fs := token.NewFileSet()
	src, err := parser.ParseFile(fs, file, data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	if reserve {
		d.reserveNames(src)
	}
	if test {
		return nil
	}
	consumed := make(map[token.Pos]bool)
	if src.Doc != nil {
		for _, comment := range src.Doc.List {
			a, err := parseSourceDirective(fs, comment, selected)
			if err != nil {
				return err
			}
			if a.name != groupDirective {
				continue
			}
			if err := d.setGroup(pkg, a); err != nil {
				return err
			}
			consumed[comment.Pos()] = true
		}
	}
	if selected {
		for _, decl := range src.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Doc == nil {
				continue
			}
			for _, comment := range fn.Doc.List {
				a, err := parseSourceDirective(fs, comment, selected)
				if err != nil {
					return err
				}
				if a.name == "" {
					continue
				}
				if err := d.register(fn, pkg, a); err != nil {
					return err
				}
				consumed[comment.Pos()] = true
			}
		}
	}
	for _, group := range src.Comments {
		for _, comment := range group.List {
			if consumed[comment.Pos()] {
				continue
			}
			a, err := parseSourceDirective(fs, comment, selected)
			if err != nil {
				return err
			}
			if a.name == groupDirective {
				return fmt.Errorf("%s: @Group must be above the package declaration", a.pos)
			}
			if selected && a.name != "" {
				return fmt.Errorf("%s: @%s must be above an ordinary package function", a.pos, a.name)
			}
		}
	}
	return nil
}

// reserveNames records identifiers outside function bodies that could conflict with import aliases.
func (d *discovery) reserveNames(src *ast.File) {
	if d.reserved == nil {
		d.reserved = make(map[string]bool)
	}
	ast.Inspect(src, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && (strings.HasPrefix(id.Name, frameworkAlias) || strings.HasPrefix(id.Name, handlerAlias)) {
			d.reserved[id.Name] = true
		}
		_, body := n.(*ast.BlockStmt)
		return !body
	})
}
