// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package cli

import "strings"

// Flag names exclude the leading dash and any inline value.
const (
	ChangeDirFlag  = "C"
	OverlayFlag    = "overlay"
	ToolExecFlag   = "toolexec"
	ModFlag        = "mod"
	ModFileFlag    = "modfile"
	ModCacheRWFlag = "modcacherw"
)

// FlagSpec describes option value consumption and source-selection forwarding.
type FlagSpec struct {
	// Known distinguishes Go options, including booleans, from custom test flags.
	Known bool
	// TakesValue marks options that consume a following argument when '=' is absent.
	TakesValue bool
	// ForList forwards this option to active-package discovery.
	ForList bool
}

// GoFlag classifies supported build options and, when enabled, test options.
func GoFlag(name string, test bool) FlagSpec {
	switch name {
	case "race", "msan", "asan":
		return FlagSpec{Known: true, ForList: true}
	case "a", "n", "v", "x", "buildvcs", "cover", "json", "linkshared",
		ModCacheRWFlag, "trimpath", "work":
		return FlagSpec{Known: true}
	case "tags", ModFlag, ModFileFlag, "compiler":
		return FlagSpec{Known: true, TakesValue: true, ForList: true}
	case ChangeDirFlag, OverlayFlag, "asmflags", "buildmode", "covermode", "coverpkg", "exec",
		"gccgoflags", "gcflags", "installsuffix", "ldflags", "o", "p", "pgo",
		"pkgdir", ToolExecFlag, "debug-actiongraph", "debug-runtime-trace", "debug-trace":
		return FlagSpec{Known: true, TakesValue: true}
	}
	if test {
		if name == "c" {
			return FlagSpec{Known: true}
		}
		if name == "vet" {
			return FlagSpec{Known: true, TakesValue: true}
		}
		switch strings.TrimPrefix(name, "test.") {
		case "artifacts", "benchmem", "failfast", "fullpath", "short", "v":
			return FlagSpec{Known: true}
		case "bench", "benchtime", "blockprofile", "blockprofilerate", "count",
			"coverprofile", "cpu", "cpuprofile", "fuzz", "fuzztime", "fuzzminimizetime",
			"list", "memprofile", "memprofilerate", "mutexprofile", "mutexprofilefraction",
			"outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace":
			return FlagSpec{Known: true, TakesValue: true}
		}
	}
	return FlagSpec{}
}

// SplitFlag extracts a flag name and optional '=' value after one or two dashes.
func SplitFlag(arg string) (name, value string, assigned bool) {
	return strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
}
