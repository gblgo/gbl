// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/overlay"
)

// goArgs is a single interpretation of the build flags, package targets and
// application arguments. Only flags affecting source selection go to go list.
type goArgs struct {
	args, list  []string
	cover       bool
	toolExec    string
	toolExecEnd int
}

// Describe argument consumption and go list forwarding together. Boolean
// flags accept an explicit value only with "=". Unknown flags pass through.
type flagSpec struct {
	takesValue bool
	forList    bool
}

func goFlagSpec(name string, test bool) flagSpec {
	switch name {
	case "race", "msan", "asan":
		return flagSpec{forList: true}
	case "tags", "mod", "modfile", "compiler":
		return flagSpec{takesValue: true, forList: true}
	case "asmflags", "buildmode", "covermode", "coverpkg", "exec",
		"gccgoflags", "gcflags", "installsuffix", "ldflags", "o", "p", "pgo",
		"pkgdir", "toolexec", "debug-actiongraph", "debug-runtime-trace", "debug-trace":
		return flagSpec{takesValue: true}
	}
	if test {
		switch strings.TrimPrefix(name, "test.") {
		case "bench", "benchtime", "blockprofile", "blockprofilerate", "count",
			"coverprofile", "cpu", "cpuprofile", "fuzz", "fuzztime", "fuzzminimizetime",
			"list", "memprofile", "memprofilerate", "mutexprofile", "mutexprofilefraction",
			"outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace", "vet":
			return flagSpec{takesValue: true}
		}
	}
	return flagSpec{}
}

func splitFlag(arg string) (name, value string, assigned bool) {
	return strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
}

func (g *goArgs) buildOption(name, value string, assigned bool, end int) {
	switch name {
	case "cover":
		on, _ := strconv.ParseBool(value)
		g.cover = !assigned || on
	case "covermode", "coverpkg":
		g.cover = true
	case "toolexec":
		g.toolExec, g.toolExecEnd = value, end
	}
}

// Go permits single or double quotes around a whole word in GOFLAGS and
// -toolexec. Interior quotes and backslashes are literal.
func goWords(s string) ([]string, error) {
	var words []string
	for {
		s = strings.TrimLeft(s, " \r\n\t")
		if s == "" {
			return words, nil
		}
		var word string
		if s[0] == '"' || s[0] == '\'' {
			var ok bool
			word, s, ok = strings.Cut(s[1:], s[:1])
			if !ok {
				return nil, errors.New("unterminated quote")
			}
		} else if end := strings.IndexAny(s, " \r\n\t"); end >= 0 {
			word, s = s[:end], s[end:]
		} else {
			word, s = s, ""
		}
		words = append(words, word)
	}
}

// The Go tool already applies GOFLAGS. Inspect only the settings that
// influence overlay handling, before applying any command-line overrides.
func (g *goArgs) defaults(s string) error {
	words, err := goWords(s)
	if err != nil {
		return fmt.Errorf("GOFLAGS: %w", err)
	}
	for _, word := range words {
		name, value, assigned := splitFlag(word)
		if name == "overlay" && value != "" {
			return errors.New("cannot combine a GOFLAGS overlay with generated routes")
		}
		g.buildOption(name, value, assigned, 0)
	}
	return nil
}

// consumeFlag advances past one complete option. Its value can itself
// look like a flag, a package target or a separator.
func (g *goArgs) consumeFlag(start int, test bool) (int, error) {
	arg := g.args[start]
	name, value, assigned := splitFlag(arg)
	if name == "overlay" || name == "C" {
		return start, fmt.Errorf("unsupported %s, run gbl from the application directory without a custom overlay", arg)
	}
	spec := goFlagSpec(name, test)
	end := start + 1
	if spec.takesValue && !assigned {
		if end == len(g.args) {
			return start, fmt.Errorf("missing value for %s", arg)
		}
		value = g.args[end]
		end++
	}
	g.buildOption(name, value, assigned, end)
	if spec.forList {
		g.list = append(g.list, g.args[start:end]...)
	}
	return end, nil
}

// Named-file builds ignore files added by an overlay. A directory or
// import path ending in .go is still a valid package target.
func checkTarget(arg string) error {
	if strings.HasSuffix(arg, ".go") {
		if info, err := os.Stat(arg); err == nil && !info.IsDir() {
			return fmt.Errorf("named Go file %q would omit generated routes; use a package target such as ", arg)
		}
	}
	return nil
}

func parseGoArgs(action string, args []string, defaults string) (goArgs, error) {
	g := goArgs{args: args}
	if err := g.defaults(defaults); err != nil {
		return g, err
	}
	test := action == "test" || action == "test-source"
	i := 0
	for i < len(args) {
		arg := args[i]
		positional := arg == "--" || !strings.HasPrefix(arg, "-")
		if action == "run" && positional {
			break
		}
		if test && (arg == "-args" || arg == "--args" || arg == "--") {
			break
		}
		if positional {
			if err := checkTarget(arg); err != nil {
				return g, err
			}
			i++
			continue
		}
		next, err := g.consumeFlag(i, test)
		if err != nil {
			return g, err
		}
		i = next
	}
	if action == "run" {
		// PowerShell can consume "--", so accept "." and bare arguments too.
		g.args = append(args[:i:i], ".")
		if i < len(args) && (args[i] == "." || args[i] == "--") {
			i++
		}
		g.args = append(g.args, args[i:]...)
	}
	return g, nil
}

// Tests inject a _test.go file. Only instrumented production builds with
// generated routes need to compose a wrapper with the user's -toolexec.
func (g *goArgs) coverage(action string, src []byte) (*overlay.Coverage, error) {
	if !g.cover || action == "test" || len(src) == 0 {
		return nil, nil
	}
	wrapper, err := goWords(g.toolExec)
	if err != nil {
		return nil, fmt.Errorf("-toolexec: %w", err)
	}
	return &overlay.Coverage{Wrapper: wrapper, After: g.toolExecEnd}, nil
}
