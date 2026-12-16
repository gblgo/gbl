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

var annotation = regexp.MustCompile(`^//\s*@([A-Za-z]+)\b(.*)$`)

var directiveNames = [...]string{"Scan", "Get", "Post", "Put", "Delete", "Patch", "Head", "Options"}

type directive struct {
	name, args string
	pos        token.Position
}

// Unknown annotations belong to other tools. A known name with the wrong
// case is an error, since ignoring @scan would enable the default scope.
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

// parseSource reads directives only from a function's own documentation.
// In-package tests can reserve names but never declare application routes.
func (d *discovery) parseSource(file, pkg string, data []byte) error {
	test := strings.HasSuffix(file, "_test.go")
	reserve := pkg == "" && (bytes.Contains(data, []byte(frameworkAlias)) || bytes.Contains(data, []byte(handlerAlias)))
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
	for _, decl := range src.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Doc == nil {
			continue
		}
		for _, comment := range fn.Doc.List {
			a, err := parseDirective(fs, comment)
			if err != nil {
				return err
			}
			if a.name == "" {
				continue
			}
			if err := d.register(fn, pkg, a); err != nil {
				return err
			}
		}
	}
	return nil
}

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
