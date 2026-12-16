// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"

	"github.com/gblgo/gbl/internal/routepath"
)

// canImport mirrors Go's module rule for the innermost internal directory.
// The application may import its own internal/api but not feature/internal/api.
func canImport(root, pkg string) bool {
	i := strings.LastIndex(pkg+"/", "/internal/")
	if i < 0 {
		return true
	}
	parent := pkg[:i]
	return root == parent || strings.HasPrefix(root, parent+"/")
}

// register validates the annotated declaration before accepting a scan
// rule or a handler. An empty package path denotes the main package.
func (d *discovery) register(fn *ast.FuncDecl, pkg string, a directive) error {
	id := fn.Name.Name
	ordinary := fn.Recv == nil && fn.Body != nil && fn.Type.TypeParams == nil
	if a.name == "Scan" {
		if pkg != "" || id != "main" || !ordinary {
			return fmt.Errorf("%s: @Scan must be above func main() in the application package", a.pos)
		}
		return d.plan.setScan(a.args, a.pos)
	}
	if !ordinary || id == "_" || id == "init" || (pkg == "" && id == "main") {
		return fmt.Errorf("%s: route %s must be an ordinary package function", a.pos, id)
	}
	if pkg != "" && !canImport(d.root.ImportPath, pkg) {
		return fmt.Errorf("%s: @Scan selected internal package %s which %s cannot import", a.pos, pkg, d.root.ImportPath)
	}
	if pkg != "" && !fn.Name.IsExported() {
		return fmt.Errorf("%s: export handler %s so main can reference it", a.pos, id)
	}
	path, err := a.routePath()
	if err != nil {
		return err
	}
	return d.routes.add(a.name, path, pkg, id, a.pos)
}

// routeSet retains registration order and the first position of each
// structural route so duplicate diagnostics can point to both declarations.
type routeSet struct {
	used  map[string]token.Position
	calls []routeCall
}

type routeCall struct {
	method, path, pkg, name string
}

func (r *routeSet) add(method, path, pkg, name string, pos token.Position) error {
	pattern, err := routepath.Key(path)
	if err != nil {
		return fmt.Errorf("%s: invalid @%s path %q: %w", pos, method, path, err)
	}
	if r.used == nil {
		r.used = make(map[string]token.Position)
	}
	key := method + " " + pattern
	if prev, ok := r.used[key]; ok {
		return fmt.Errorf("%s: duplicate %s %s (first declared at %s)", pos, method, path, prev)
	}
	r.used[key] = pos
	r.calls = append(r.calls, routeCall{method, path, pkg, name})
	return nil
}
