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
	// args contains command-line arguments forwarded to the Go tool.
	args []string
	// list contains options forwarded to active-package discovery.
	list []string
	// cover records whether the requested options enable coverage instrumentation.
	cover bool
	// toolExec retains the existing tool-execution command and arguments.
	toolExec string
	// toolExecEnd locates the end of the wrapper option; GOFLAGS wrappers use zero.
	toolExecEnd int
}

// flagSpec describes option value consumption and source-selection forwarding.
type flagSpec struct {
	// known distinguishes Go options, including booleans, from custom test flags.
	known bool
	// takesValue marks options that consume a following argument when '=' is absent.
	takesValue bool
	// forList forwards this option to active-package discovery.
	forList bool
}

// goFlagSpec classifies supported build options and, when enabled, test options.
func goFlagSpec(name string, test bool) flagSpec {
	switch name {
	case "race", "msan", "asan":
		return flagSpec{known: true, forList: true}
	case "a", "n", "v", "x", "buildvcs", "cover", "json", "linkshared",
		"modcacherw", "trimpath", "work":
		return flagSpec{known: true}
	case "tags", "mod", "modfile", "compiler":
		return flagSpec{known: true, takesValue: true, forList: true}
	case "asmflags", "buildmode", "covermode", "coverpkg", "exec",
		"gccgoflags", "gcflags", "installsuffix", "ldflags", "o", "p", "pgo",
		"pkgdir", "toolexec", "debug-actiongraph", "debug-runtime-trace", "debug-trace":
		return flagSpec{known: true, takesValue: true}
	}
	if test {
		if name == "c" {
			return flagSpec{known: true}
		}
		if name == "vet" {
			return flagSpec{known: true, takesValue: true}
		}
		switch strings.TrimPrefix(name, "test.") {
		case "artifacts", "benchmem", "failfast", "fullpath", "short", "v":
			return flagSpec{known: true}
		case "bench", "benchtime", "blockprofile", "blockprofilerate", "count",
			"coverprofile", "cpu", "cpuprofile", "fuzz", "fuzztime", "fuzzminimizetime",
			"list", "memprofile", "memprofilerate", "mutexprofile", "mutexprofilefraction",
			"outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace":
			return flagSpec{known: true, takesValue: true}
		}
	}
	return flagSpec{}
}

// splitFlag extracts a flag name and optional '=' value after one or two dashes.
func splitFlag(arg string) (name, value string, assigned bool) {
	return strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
}

// buildOption records coverage and wrapper options with their argument positions.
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

// goWords splits Go-style quoted words without interpreting escapes.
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

// defaults reads inherited coverage and wrapper settings and rejects a conflicting overlay.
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
		return start, fmt.Errorf("unsupported %s, run gbl from the application directory "+
			"without a custom overlay", arg)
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

// checkTarget rejects existing named Go files that would omit overlay-generated routes.
func checkTarget(arg string) error {
	if strings.HasSuffix(arg, ".go") {
		if info, err := os.Stat(arg); err == nil && !info.IsDir() {
			return fmt.Errorf("named Go file %q would omit generated routes; use a package target such as . or ./... ", arg)
		}
	}
	return nil
}

// parseGoArgs separates build options, package targets and application arguments.
func parseGoArgs(action string, args []string, defaults string) (goArgs, error) {
	g := goArgs{args: args}
	if err := g.defaults(defaults); err != nil {
		return g, err
	}
	test := action == "test" || action == "test-source"
	inPkgList, seenPkgList, afterFlagWithoutValue := false, false, false
	i := 0
	for i < len(args) {
		arg := args[i]
		wasAfterFlagWithoutValue := afterFlagWithoutValue
		afterFlagWithoutValue = false
		positional := arg == "--" || !strings.HasPrefix(arg, "-") || (test && arg == "-")
		if action == "run" && positional {
			break
		}
		if test && (arg == "-args" || arg == "--args" || arg == "--") {
			break
		}
		if positional {
			if test && seenPkgList && !inPkgList {
				// An unassigned unknown flag may consume one literal before Go option parsing resumes.
				if !wasAfterFlagWithoutValue {
					break
				}
			} else {
				if err := checkTarget(arg); err != nil {
					return g, err
				}
				inPkgList, seenPkgList = true, true
			}
			i++
			continue
		}
		if test {
			inPkgList = false
			name, _, assigned := splitFlag(arg)
			if !goFlagSpec(name, true).known {
				// Unknown flags end the package list even with an '=' value.
				seenPkgList = true
				afterFlagWithoutValue = !assigned
			}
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

// coverage selects the wrapper needed to exclude generated registration from covered builds.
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
