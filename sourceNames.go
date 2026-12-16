// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// sourceStartup bounds source reads even if the application waits before Run.
// A cached go run executable can legitimately predate an unchanged source file.
var sourceStartup = time.Now()

// newLocalSourceIndex permits local reads only for test programs and recognizable
// go run outputs. A stripped test executable may be rerun after a source edit,
// so reject files newer than the test image even if the edit predates startup.
func newLocalSourceIndex() *sourceNameIndex {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	cutoff := sourceStartup
	if testing.Testing() {
		stat, err := os.Stat(exe)
		if err != nil {
			return nil
		}
		if stat.ModTime().Before(cutoff) {
			cutoff = stat.ModTime()
		}
	} else if !isGoRunOutput(exe) {
		return nil
	}
	return &sourceNameIndex{
		cutoff:  cutoff,
		overlay: hasSourceOverlay(os.Getenv("GOFLAGS")),
		files:   make(map[string]sourceFileNames),
	}
}

// hasSourceOverlay checks only flags inherited by this process. The go tool
// does not expose a command-line -overlay in the program's build settings.
// A later empty assignment cancels an earlier overlay.
func hasSourceOverlay(flags string) bool {
	active := false
	for flag := range strings.FieldsSeq(flags) {
		key, value, ok := strings.Cut(strings.Trim(flag, "\"'"), "=")
		if ok && (key == "-overlay" || key == "--overlay") {
			active = value != ""
		}
	}
	return active
}

// isGoRunOutput recognizes Go 1.27's temporary and cached executable layouts.
// These are toolchain conventions, not a public go run marker. An unknown
// layout deliberately keeps the ordinary DWARF requirement.
func isGoRunOutput(exe string) bool {
	dir := filepath.Dir(exe)
	leaf := filepath.Base(dir)
	parent := filepath.Dir(dir)
	bucket := filepath.Base(parent)
	if leaf == "exe" {
		// .../go-build<digits>/b001/exe/<program>
		build, ok := strings.CutPrefix(filepath.Base(filepath.Dir(parent)), "go-build")
		return ok && decimalSuffix(build) && len(bucket) >= 4 && bucket[0] == 'b' && decimalSuffix(bucket[1:])
	}
	// .../<first two hex digits>/<64 lowercase hex digits>-d/<program>
	digest, ok := strings.CutSuffix(leaf, "-d")
	if !ok || len(digest) != 64 || bucket != digest[:2] {
		return false
	}
	for _, r := range digest {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// decimalSuffix accepts nonempty decimal components of a go build work path.
func decimalSuffix(s string) bool {
	if s == empty {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// sourceNameIndex is private to one serial route compilation. Only compact
// signatures and read errors are cached, never syntax trees or source bytes.
type sourceNameIndex struct {
	cutoff  time.Time
	overlay bool
	files   map[string]sourceFileNames
}

type sourceFileNames struct {
	inputs map[sourcePosition][]string
	err    error
}

// sourcePosition uses the declared function name, or an empty name for a literal.
// Several literals on one line cannot be distinguished by the runtime line table.
type sourcePosition struct {
	line int
	name string
}

// lookup resolves a handler only at its own source location. In particular,
// never interpret a -trimpath import path as a file relative to the server.
func (idx *sourceNameIndex) lookup(v reflect.Value) ([]string, error) {
	if idx.overlay {
		return nil, fmt.Errorf("GOFLAGS specifies -overlay: files on disk may differ from the compiled handlers")
	}
	fn := runtime.FuncForPC(v.Pointer())
	if fn == nil {
		return nil, fmt.Errorf("handler has no runtime symbol")
	}
	path, line := fn.FileLine(fn.Entry())
	if line <= 0 || !filepath.IsAbs(path) || filepath.Ext(path) != ".go" {
		return nil, fmt.Errorf("no absolute Go source path for %s (check -trimpath)", fn.Name())
	}
	info, ok := idx.files[path]
	if !ok {
		info.inputs, info.err = readSourceNames(path, idx.cutoff)
		idx.files[path] = info
	}
	if info.err != nil {
		return nil, info.err
	}
	key := sourcePosition{line: line}
	if functionLiteralOwner(fn.Name()) == empty {
		key.name = fn.Name()[strings.LastIndexByte(fn.Name(), '.')+1:]
	}
	names, ok := info.inputs[key]
	if !ok || names == nil || len(names) != v.Type().NumIn() {
		return nil, fmt.Errorf("no unique matching signature for %s at %s:%d", fn.Name(), path, line)
	}
	return normalizeParamNames(names, v.Type().NumIn()), nil
}

// readSourceNames indexes physical declarations and literals in one file.
// Grouped parameters occupy a slot per identifier. An unnamed parameter still
// occupies a slot so an injected writer or context cannot shift later names.
func readSourceNames(path string, cutoff time.Time) (map[sourcePosition][]string, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular source file", path)
	}
	if stat.ModTime().After(cutoff) {
		return nil, fmt.Errorf("%s changed after compilation or startup; rebuild and restart", path)
	}
	fs := token.NewFileSet()
	file, err := parser.ParseFile(fs, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	// Editors may replace a file atomically while it is parsed. Never publish
	// a signature table if the input changed during this read.
	after, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(stat, after) || !stat.ModTime().Equal(after.ModTime()) || stat.Size() != after.Size() {
		return nil, fmt.Errorf("%s changed while parsing; rebuild and restart", path)
	}
	entries := make(map[sourcePosition][]string)
	// An optimized single-return handler may have no instruction on its
	// declaration line. FileLine(Entry()) then points at the return itself.
	// Defer aliases until declarations with ambiguous positions are marked.
	type returnSite struct{ site, decl sourcePosition }
	var returns []returnSite
	ast.Inspect(file, func(n ast.Node) bool {
		var typ *ast.FuncType
		var body *ast.BlockStmt
		var key sourcePosition
		switch f := n.(type) {
		case *ast.FuncDecl:
			if f.Recv != nil || f.Type.TypeParams != nil || f.Body == nil {
				return true
			}
			typ, body = f.Type, f.Body
			key.name = f.Name.Name
		case *ast.FuncLit:
			typ, body = f.Type, f.Body
		default:
			return true
		}
		pos := fs.PositionFor(typ.Pos(), false)
		if pos != fs.PositionFor(typ.Pos(), true) {
			return true
		}
		key.line = pos.Line
		if len(body.List) == 1 {
			if ret, ok := body.List[0].(*ast.ReturnStmt); ok {
				retPos := fs.PositionFor(ret.Pos(), false)
				if retPos.Line != key.line && retPos == fs.PositionFor(ret.Pos(), true) {
					site := sourcePosition{line: retPos.Line, name: key.name}
					returns = append(returns, returnSite{site, key})
				}
			}
		}
		if _, exists := entries[key]; exists {
			entries[key] = nil
			return true
		}
		names := make([]string, 0, typ.Params.NumFields())
		for _, field := range typ.Params.List {
			if len(field.Names) == 0 {
				names = append(names, empty)
			}
			for _, name := range field.Names {
				names = append(names, name.Name)
			}
		}
		entries[key] = names
		return true
	})
	for _, loc := range returns {
		if _, exists := entries[loc.site]; exists {
			// A different literal also owns the line. Never guess by arity.
			entries[loc.site] = nil
		} else {
			entries[loc.site] = entries[loc.decl]
		}
	}
	return entries, nil
}
