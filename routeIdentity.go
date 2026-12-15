// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
)

// Runtime name markers distinguish declared functions and scoped literals from unsupported handlers.
const (
	// methodValueSuffix marks a bound method value such as hs.Lookup.
	methodValueSuffix = "-fm"
	// reflectFuncPrefix marks reflect-synthesized functions such as reflect.MakeFunc.
	reflectFuncPrefix = "reflect."
	// goPseudoPackage marks compiler-generated wrappers, never a user package.
	goPseudoPackage = "go:"
	// nameSeparator divides the package path from the final identifier.
	nameSeparator = "."
)

// functionLiteralOwner removes a compiler-generated literal suffix and returns the enclosing symbol.
func functionLiteralOwner(name string) string {
	index := strings.LastIndexByte(name, '.')
	if index < 0 {
		return empty
	}
	owner := name[:index]
	if strings.IndexByte(owner[strings.LastIndexByte(owner, '/')+1:], '.') < 0 {
		return empty
	}
	suffix := strings.TrimPrefix(name[index+1:], "func")
	if suffix == empty {
		return empty
	}
	for i := range len(suffix) {
		if suffix[i] < '0' || suffix[i] > '9' {
			return empty
		}
	}
	return owner
}

// literalInRegistrationScope checks whether the literal's owner appears on the registration stack.
func literalInRegistrationScope(fn any) bool {
	value := reflect.ValueOf(fn)
	if !value.IsValid() || value.Kind() != reflect.Func || value.IsNil() {
		return false
	}
	function := runtime.FuncForPC(value.Pointer())
	if function == nil {
		return false
	}
	owner := functionLiteralOwner(function.Name())
	if owner == empty {
		return false
	}
	var stack [16]uintptr
	pcs := stack[:]
	var count int
	for {
		count = runtime.Callers(2, pcs)
		if count < len(pcs) {
			break
		}
		pcs = make([]uintptr, len(pcs)*2)
	}
	frames := runtime.CallersFrames(pcs[:count])
	var buffer [16]runtime.Frame
	chain := buffer[:0]
	for {
		frame, more := frames.Next()
		if frame.Function == owner {
			return true
		}
		chain = append(chain, frame)
		if !more {
			return matchesLiteralOwner(owner, chain)
		}
	}
}

// matchesLiteralOwner also accounts for inlined owners when their enclosing frames match.
func matchesLiteralOwner(owner string, chain []runtime.Frame) bool {
	for index, frame := range chain {
		caller := frame.Function
		if owner == caller {
			return true
		}
		if frame.Func != nil {
			continue
		}
		start := strings.LastIndexByte(caller, '/') + 1
		separator := strings.IndexByte(caller[start:], '.')
		if separator < 0 {
			continue
		}
		separator += start
		if !strings.HasPrefix(owner, caller[:separator+1]) ||
			!strings.HasSuffix(owner, caller[separator:]) {
			continue
		}
		// A compiler-added prefix must also belong to the active inline call chain.
		prefix := owner[:len(owner)-len(caller[separator:])]
		if matchesLiteralOwner(prefix, chain[index+1:]) {
			return true
		}
	}
	return false
}

// isDeclaredFunctionName reports whether name identifies a declared function
// such as main.hello or example.com/pkg.Handler. A method expression shares this
// shape and is separated later by its first parameter type.
func isDeclaredFunctionName(name string) bool {
	dot := strings.LastIndex(name, nameSeparator)
	if dot < 0 || dot == len(name)-1 {
		return false
	}
	return isGoIdentifier(name[dot+1:])
}

// isCompilerWrapperName reports nested compiler wrappers such as pkg.outer.deferwrap1.
func isCompilerWrapperName(name string) bool {
	// Inlining may append a #...# suffix to compiler-generated symbols.
	if first := strings.IndexByte(name, '#'); first >= 0 {
		if last := strings.LastIndexByte(name, '#'); last > first {
			name = name[:first]
		}
	}
	for _, marker := range []string{".deferwrap", ".gowrap"} {
		index := strings.LastIndex(name, marker)
		if index < 0 {
			continue
		}
		suffix := name[index+len(marker):]
		if suffix == empty {
			continue
		}
		digits := true
		for _, r := range suffix {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if digits && isDeclaredFunctionName(name[:index]) {
			return true
		}
	}
	return false
}

// isGenericInstantiationName reports whether name is a compiler-generated
// instantiation symbol such as pkg.Handler[go.shape.int] or pkg.G[...].M.
// Instantiated generic functions, method expressions, and .funcN closures are
// all rejected: compiler-synthesized method-value closures can have the same
// .funcN shape as source literals, so the name alone cannot distinguish them.
func isGenericInstantiationName(name string) bool {
	return strings.Contains(name, "[")
}

// isMethodExpression resolves name collisions using compiler type identity, never a .funcN exemption.
func (e *engine) isMethodExpression(v reflect.Value, t reflect.Type) (bool, error) {
	if t.NumIn() == 0 {
		return false, nil
	}
	fun := runtime.FuncForPC(v.Pointer())
	if fun == nil {
		return false, fmt.Errorf("runtime function identity is unavailable")
	}
	if !isMethodExpressionName(fun.Name(), t.In(0)) {
		return false, nil
	}
	// Reflection erases local type scope suffixes; only colliding names need DWARF to distinguish them.
	entry, found, _ := e.lookupHandlerDWARF(v)
	if !found || entry.ambiguous || entry.firstType == empty {
		// Public reflection omits private methods, so missing identity cannot safely prove a closure.
		if e.dwarfIndexErr != nil {
			return false, e.dwarfIndexErr
		}
		return false, fmt.Errorf("DWARF has no unique first-parameter type")
	}
	if len(entry.names) != t.NumIn() {
		return false, fmt.Errorf("DWARF omits inputs needed to identify the receiver")
	}
	return isMethodExpressionTypeName(fun.Name(), entry.firstType), nil
}

// isMethodExpressionName is only a candidate filter: a local type can shadow its enclosing function name.
func isMethodExpressionName(name string, receiverType reflect.Type) bool {
	receiver, ok := derefType(receiverType)
	if !ok {
		return false
	}
	// Promoted methods on local types retain ·N in symbols but lose it in reflection.
	if scope := strings.Index(name, "·"); scope >= 0 {
		end := scope + len("·")
		for end < len(name) && name[end] >= '0' && name[end] <= '9' {
			end++
		}
		if end > scope+len("·") {
			name = name[:scope] + name[end:]
		}
	}
	return isMethodExpressionTypeName(name, runtimePackagePrefix(receiver.PkgPath())+"."+receiver.Name())
}

// isMethodExpressionTypeName keeps package identity and local scope suffixes, including for private methods.
func isMethodExpressionTypeName(name, typeName string) bool {
	methodDot := strings.LastIndexByte(name, '.')
	if methodDot < 0 {
		return false
	}
	prefix := name[:methodDot]
	identity := strings.TrimLeft(typeName, "*")
	typeDot := strings.LastIndexByte(identity, '.')
	if typeDot < 0 {
		return false
	}
	pointerIdentity := identity[:typeDot+1] + "(*" + identity[typeDot+1:] + ")"
	// Prefix and suffix matches can confuse other packages or closures nested inside methods with the receiver.
	return prefix == identity || prefix == pointerIdentity
}

// runtimePackagePrefix mirrors Go's symbol escaping; reflection retains the unescaped import path.
func runtimePackagePrefix(path string) string {
	lastSlash := strings.LastIndexByte(path, '/')
	var escaped strings.Builder
	const hex = "0123456789abcdef"
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= ' ' || c == '.' && i > lastSlash || c == '%' || c == '"' || c >= 0x7f {
			if escaped.Cap() == 0 {
				escaped.Grow(len(path) + 2)
				escaped.WriteString(path[:i])
			}
			escaped.WriteByte('%')
			escaped.WriteByte(hex[c>>4])
			escaped.WriteByte(hex[c&0xf])
		} else if escaped.Cap() != 0 {
			escaped.WriteByte(c)
		}
	}
	if escaped.Cap() == 0 {
		return path
	}
	return escaped.String()
}

// resolveParamNames prefers the executable's own metadata. Conflicting DWARF
// entries must never be silently replaced by a source-level guess.
func (e *engine) resolveParamNames(v reflect.Value) ([]string, error) {
	entry, found, key := e.lookupHandlerDWARF(v)
	switch {
	case found && entry.ambiguous:
		return nil, fmt.Errorf("conflicting DWARF parameter metadata for %s; rebuild with matching debug information or bind through a struct", key)
	case found && len(entry.names) != 0:
		if len(entry.names) != v.Type().NumIn() {
			return nil, fmt.Errorf("DWARF input parameter count mismatch: got %d names for %d parameters", len(entry.names), v.Type().NumIn())
		}
		return normalizeParamNames(entry.names, v.Type().NumIn()), nil
	case e.sourceNames != nil:
		names, err := e.sourceNames.lookup(v)
		if err != nil {
			return nil, fmt.Errorf("local source lookup failed: %w; keep DWARF or bind through a struct", err)
		}
		return names, nil
	case e.dwarfIndexErr != nil:
		return nil, fmt.Errorf("reading DWARF from the executable failed: %w; rebuild without -s or -w, or bind through a struct", e.dwarfIndexErr)
	default:
		return nil, fmt.Errorf("no usable DWARF input parameter metadata; rebuild with complete debug information or bind through a struct")
	}
}

// lookupHandlerDWARF shares one lazy symbol index between name binding and identity checks.
func (e *engine) lookupHandlerDWARF(v reflect.Value) (dwarfParamNames, bool, string) {
	if e.dwarfIndex == nil {
		index, err := buildDWARFIndexFor(e.dwarfTargets)
		e.dwarfIndexErr = err
		// go run can link debug information for dependencies while omitting
		// the main package. Decide which source to use per handler.
		e.sourceNames = newLocalSourceIndex()
		if index == nil {
			// No readable DWARF: cache an empty map so later handlers do not reparse
			// a binary that will never yield names. The reason stays in
			// dwarfIndexErr for the startup diagnostic.
			index = map[string]dwarfParamNames{}
		}
		e.dwarfIndex = index
	}
	if len(e.dwarfIndex) == 0 {
		return dwarfParamNames{}, false, empty
	}

	pc := v.Pointer()
	funPc := runtime.FuncForPC(pc)
	if funPc == nil {
		return dwarfParamNames{}, false, empty
	}

	key := funPc.Name()
	entry, found := e.dwarfIndex[key]
	return entry, found, key
}

// normalizeParamNames copies recovered names to exactly count entries without
// inventing placeholders. Missing names remain empty so route generation can
// reject name-based binding instead of guessing.
func normalizeParamNames(names []string, count int) []string {
	normalized := make([]string, count)
	copy(normalized, names)
	return normalized
}
