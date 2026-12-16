// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Command gbl runs the Go tool with annotation-based route registration.
// Run it from the application's main package. Only init installs a launcher
// and writes IDE configurations. It never edits the application's Go files.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/overlay"
)

const framework = "github.com/gblgo/gbl"

const usage = `Usage: gbl init [--vscode]
       gbl run [build flags] [. program arguments]
       gbl build [go build flags]
       gbl test [go test flags] [./...]

Run from the main package. By default GBL scans it and all eligible subpackages
in the same module. To limit additional files, put this directly above func main:
  // @Scan("api", "internal/**/*Controller.go", "*Handler.go")
Directories include descendants. Bare filenames match at any depth. The main
package is always scanned. Paths, filenames and annotations are case-sensitive.
Use // @Get("/users/{id}") above a function. Export it outside the main package.
Supported verbs: @Get, @Post, @Put, @Patch, @Delete, @Head, @Options.
Ordinary registrations keep working. Generated Go files stay outside the project.
Use "gbl run . -port 8080" to pass flags to the application.

Optional one-time setup per application and editor:
  go run github.com/gblgo/gbl/cmd/gbl init
  go run github.com/gblgo/gbl/cmd/gbl init --vscode
Installs a per-user gbl launcher, updates the user PATH if needed and adds
GoLand configurations in .run. Use init --vscode for VS Code instead, including
the Go extension's Run Test and Debug Test actions. Debugging requires Delve.
Each project selects its own GBL version through Go modules.
`

func main() {
	if len(os.Args) == 1 || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Print(usage)
		return
	}
	if err := execute(os.Args[1], os.Args[2:]); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "gbl:", err)
		os.Exit(1)
	}
}

// splitRun separates Go flags from application arguments. PowerShell functions
// can consume a standalone "--", so also accept "." and bare positional values.
func splitRun(args []string) (build, program []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "." || a == "--" {
			return args[:i], args[i+1:]
		}
		if !strings.HasPrefix(a, "-") {
			return args[:i], args[i:]
		}
		// A flag value can itself be a path or a string starting with '-'.
		// The -flag=value spelling needs no special handling.
		switch strings.TrimPrefix(a, "-") {
		case "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "exec",
			"gccgoflags", "gcflags", "installsuffix", "ldflags", "mod", "modfile",
			"p", "pgo", "pkgdir", "tags", "toolexec":
			i++
		}
	}
	return args, nil
}

// execute waits for the Go command before releasing its temporary inputs.
//
// GoLand calls prepare and prepare-test to refresh separate application
// and test manifests on disk. The VS Code adapters read stdout directly.
// debug-flags prints GOFLAGS for Delve, and test-source writes Go source
// for the test overlay. Both leave stdout empty when no routes are generated.
// Keep diagnostics on stderr so they stay out of the generated flags and source.
func execute(action string, args []string) error {
	var program []string
	switch action {
	case "init":
		return initializeProject(args, addUserPath)
	case "prepare", "prepare-test", "debug-flags":
		if len(args) != 0 {
			return fmt.Errorf("%s takes no arguments", action)
		}
	case "run":
		args, program = splitRun(args)
	case "test", "build", "test-source":
	default:
		return fmt.Errorf("unknown command %q (use gbl help)", action)
	}
	defaults, err := exec.Command("go", "env", "GOFLAGS").Output()
	if err != nil {
		return fmt.Errorf("reading GOFLAGS: %s", err)
	}
	flags, err := listFlags(args, string(defaults))
	if err != nil {
		return err
	}
	test := action == "test" || action == "test-source" || action == "prepare-test"
	// Delve chooses between application and test mode after debug-flags
	// runs. Avoid in-package test identifiers in either debug mode.
	data, err := discover(flags, test || action == "debug-flags")
	if err != nil {
		return err
	}
	switch action {
	case "prepare", "prepare-test":
		return prepareIDE(data, test)
	case "debug-flags":
		return printDebugFlags(data, strings.TrimSpace(string(defaults)))
	case "test-source":
		// The VS Code launcher runs go test directly to preserve its exit status.
		_, err := os.Stdout.Write(data)
		return err
	}
	if action == "run" {
		// splitRun returns two slices of the same argv. Keep the first
		// application argument intact when inserting the package name.
		args = append(args[:len(args):len(args)], ".")
		args = append(args, program...)
	}
	return overlay.Run("go", action, args, data)
}

// listFlags mirrors source selection in go list. Go applies GOFLAGS itself.
// An existing overlay may change handler signatures or add source files, so
// never replace it with an independently generated view of the application.
func listFlags(args []string, defaults string) ([]string, error) {
	for flag := range strings.FieldsSeq(defaults) {
		key, value, _ := strings.Cut(strings.Trim(flag, "\"'"), "=")
		if (key == "-overlay" || key == "--overlay") && value != "" {
			return nil, errors.New("cannot combine a GOFLAGS overlay with generated routes")
		}
	}
	var flags []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-args" || a == "--args" || a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, assigned := strings.Cut(strings.TrimPrefix(a, "-"), "=")
		switch strings.TrimPrefix(name, "-") {
		case "overlay", "C":
			return nil, fmt.Errorf("unsupported %s, run gbl from the application directory without a custom overlay", a)
		case "race", "msan", "asan":
			flags = append(flags, a)
		case "tags", "mod", "modfile", "compiler":
			flags = append(flags, a)
			if !assigned {
				i++
				if i >= len(args) {
					return nil, fmt.Errorf("missing value for %s", a)
				}
				flags = append(flags, args[i])
			}
		}
	}
	return flags, nil
}
