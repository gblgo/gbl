// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const framework = "github.com/gblgo/gbl"

// sourcePackage deliberately excludes test files and dependencies. Only source
// files selected by the Go command for the current build can declare routes.
type sourcePackage struct {
	Dir, ImportPath, Name string
	Match                 []string
	GoFiles, CgoFiles     []string
	Module                struct{ Path string }
	Error                 *struct{ Err string }
}

// discover resolves build constraints once. Read the active main package first
// so @Scan applies even when the entry point lives in a platform-specific file.
// -e keeps an unrelated broken package outside the selection from blocking run.
func discover(flags []string) ([]byte, error) {
	args := append([]string{"list", "-find", "-e", "-json=Dir,ImportPath,Name,Match,GoFiles,CgoFiles,Module,Error"}, flags...)
	cmd := exec.Command("go", append(args, ".", "./...")...)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var root sourcePackage
	var packages []sourcePackage
	for {
		var pkg sourcePackage
		err = dec.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if slices.Contains(pkg.Match, ".") {
			root = pkg
		} else if pkg.Name != "main" {
			packages = append(packages, pkg)
		}
	}
	if root.Error != nil {
		return nil, errors.New(root.Error.Err)
	}
	if root.Name != "main" {
		return nil, nil
	}
	var routes routeSet
	for _, file := range append(root.GoFiles, root.CgoFiles...) {
		if err := routes.scan(filepath.Join(root.Dir, file), ""); err != nil {
			return nil, err
		}
	}
	for _, pkg := range packages {
		if pkg.Module.Path != root.Module.Path {
			continue
		}
		dir, err := filepath.Rel(root.Dir, pkg.Dir)
		if err != nil {
			return nil, err
		}
		if !filepath.IsLocal(dir) || dir == "." {
			continue
		}
		for _, file := range append(pkg.GoFiles, pkg.CgoFiles...) {
			if !routes.matches(filepath.ToSlash(dir), file) {
				continue
			}
			if pkg.Error != nil {
				return nil, errors.New(pkg.Error.Err)
			}
			if err := routes.scan(filepath.Join(pkg.Dir, file), pkg.ImportPath); err != nil {
				return nil, err
			}
		}
	}
	return routes.render()
}

// routeSet assigns import aliases in discovery order. Two packages can
// share a short name or export a handler with the same name.
type routeSet struct {
	rules   []*regexp.Regexp
	scanAt  token.Position
	imports []string
	aliases map[string]string
	used    map[string]token.Position
	calls   bytes.Buffer
}

var annotation = regexp.MustCompile(`^//\s*@([A-Za-z]+)\b(.*)$`)

// Known directives require exact spelling. Recognize case variants only to
// diagnose typos, especially @scan which would otherwise enable default rules.
var directiveNames = [...]string{"Scan", "Get", "Post", "Put", "Delete", "Patch", "Head", "Options"}

// scan only interprets route directives in a function's own documentation.
// Other annotations, including API documentation tags, are left alone.
func (r *routeSet) scan(file, pkg string) error {
	data, err := os.ReadFile(file)
	if err != nil || !bytes.Contains(data, []byte("@")) {
		return err
	}
	fs := token.NewFileSet()
	src, err := parser.ParseFile(fs, file, data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, decl := range src.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Doc == nil {
			continue
		}
		for _, comment := range fn.Doc.List {
			parts := annotation.FindStringSubmatch(comment.Text)
			if parts == nil {
				continue
			}
			pos := fs.Position(comment.Pos())
			method := parts[1]
			i := slices.IndexFunc(directiveNames[:], func(name string) bool { return strings.EqualFold(method, name) })
			if i < 0 {
				continue
			}
			if method != directiveNames[i] {
				return fmt.Errorf("%s: @%s is case-sensitive, use @%s", pos, method, directiveNames[i])
			}
			tail := strings.TrimSpace(parts[2])
			id := fn.Name.Name
			if method == "Scan" {
				if pkg != "" || id != "main" || fn.Recv != nil || fn.Body == nil || fn.Type.TypeParams != nil {
					return fmt.Errorf("%s: @Scan must be above func main() in the application package", pos)
				}
				if err := r.setScan(tail, pos); err != nil {
					return err
				}
				continue
			}
			if fn.Recv != nil || fn.Type.TypeParams != nil || fn.Body == nil || id == "_" || id == "init" || (pkg == "" && id == "main") {
				return fmt.Errorf("%s: route %s must be an ordinary package function", pos, id)
			}
			if pkg != "" && !fn.Name.IsExported() {
				return fmt.Errorf("%s: export handler %s so main can reference it", pos, id)
			}
			if len(tail) < 4 || tail[0] != '(' || tail[len(tail)-1] != ')' {
				return fmt.Errorf("%s: expected @%s(\"/path\")", pos, method)
			}
			raw := strings.TrimSpace(tail[1 : len(tail)-1])
			path, err := strconv.Unquote(raw)
			if err != nil || !strings.HasPrefix(raw, "\"") || !strings.HasPrefix(path, "/") || strings.Trim(path, "/") == "" || strings.ContainsAny(path, "\r\n\x00") {
				return fmt.Errorf("%s: invalid @%s route path", pos, method)
			}
			if err := r.add(method, path, pkg, id, pos); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *routeSet) add(method, path, pkg, name string, pos token.Position) error {
	if r.used == nil {
		r.used = make(map[string]token.Position)
		r.aliases = make(map[string]string)
	}
	key := method + " " + path
	if prev, ok := r.used[key]; ok {
		return fmt.Errorf("%s: duplicate %s (first declared at %s)", pos, key, prev)
	}
	r.used[key] = pos
	if pkg != "" {
		alias, found := r.aliases[pkg]
		if !found {
			alias = fmt.Sprintf("gblAPI%d", len(r.imports))
			r.aliases[pkg] = alias
			r.imports = append(r.imports, pkg)
		}
		name = alias + "." + name
	}
	fmt.Fprintf(&r.calls, "gblRoutes.%s(%q, %s)\n", method, path, name)
	return nil
}

// render returns nil when no handler opted in, preserving normal Go builds.
func (r *routeSet) render() ([]byte, error) {
	if r.calls.Len() == 0 {
		return nil, nil
	}
	var src bytes.Buffer
	fmt.Fprintf(&src, "// Code generated by gbl. DO NOT EDIT.\npackage main\nimport (\ngblRoutes %q\n", framework)
	for _, pkg := range r.imports {
		fmt.Fprintf(&src, "%s %q\n", r.aliases[pkg], pkg)
	}
	fmt.Fprintln(&src, ")\nfunc init(){")
	src.Write(r.calls.Bytes())
	fmt.Fprintln(&src, "}")
	return format.Source(src.Bytes())
}
