// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

// Command gbl runs the Go tool with annotation-based route registration.
// Run it from the application's main package. Only init installs a launcher;
// editor configuration generation is optional. It never edits application Go files.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/gblgo/gbl/cmd/gbl/internal/cli"
	"github.com/gblgo/gbl/cmd/gbl/internal/overlay"
)

const framework = cli.Framework

// usage describes CLI commands, route annotations and optional editor setup.
const usage = `Usage: ` + initUsage + `
       gbl run [build flags] [. program arguments]
       gbl build [go build flags] [.]
       gbl test [go test flags] [./...]
       gbl check-launcher

Run from the main package. By default GBL scans it and all eligible subpackages
in the same module. To limit additional files, put this directly above func main:
  // @Scan("api", "internal/**/*Controller.go", "*Handler.go")
Directories include descendants. Bare filenames match at any depth. The main
package is always scanned. Paths, filenames and annotations are case-sensitive.
Use // @Get("/users/{id}") above a function. Export it outside the main package.
Supported verbs: @Get, @Post, @Put, @Patch, @Delete, @Head, @Options.
Routes use annotations only. Generated Go files stay outside the project.
Use // @Group("/api") above one package declaration for that package's route prefix.
Register global middleware and exception handlers in code before gbl.Run().
Use package targets for build and test. Named .go files omit generated routes.
Use "gbl run . -port 8080" to pass flags to the application.

Optional setup from the application's main package:
  gbl init           Install or update only the per-user launcher and PATH if needed.
  gbl init --goland  Create GoLand run and test configurations in .run only.
  gbl init --vscode  Install the launcher, VS Code adapters and project settings.
Without a launcher, replace gbl with go run ` + cli.Package + `.
GoLand uses go run directly and needs no launcher or PATH change.
Choose one setup mode per invocation. Debugging requires Delve.
Each project selects its own GBL version through Go modules and local replaces.
check-launcher compares embedded launcher build information with the project's
selected framework version, reporting "up-to-date" or "outdated" without a version number.
init rebuilds missing or differently versioned compatible launchers. Local replacements
use "(devel)"; edits within the same version do not trigger a rebuild.
`

// main prints help or executes a CLI action while preserving command failure exit codes.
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

// execute waits for the Go command before releasing its temporary inputs.
//
// GoLand calls prepare and prepare-test to refresh separate application
// and test manifests on disk. The VS Code adapters read stdout directly.
// debug-flags prints GOFLAGS for Delve, and test-source writes Go source
// for the test overlay. Library packages leave stdout empty.
// Keep diagnostics on stderr so they stay out of the generated flags and source.
func execute(action string, args []string) error {
	var debugDir string
	if action == cli.DebugFlags {
		for i, arg := range args {
			if arg == "--" {
				if len(args[i+1:]) != 1 {
					return errors.New("debug-flags expects one directory after --")
				}
				debugDir, args = args[i+1], args[:i]
				break
			}
		}
	}
	switch action {
	case cli.CoverTool:
		// Go invokes this helper via -toolexec during coverage builds.
		// Forward the tool's streams without running route discovery again.
		return overlay.CoverTool(args)
	case cli.Init:
		return initializeProject(args, addUserPath)
	case cli.CheckLauncher:
		if len(args) != 0 {
			return errors.New("check-launcher takes no arguments")
		}
		return reportLauncherVersion()
	case cli.Prepare, cli.PrepareTest:
		if len(args) != 0 {
			return fmt.Errorf("%s takes no arguments", action)
		}
	case cli.Run, cli.Test, cli.Build, cli.TestSource, cli.DebugFlags:
	default:
		return fmt.Errorf("unknown command %q (use gbl help)", action)
	}
	defaults, err := exec.Command(cli.GoTool, "env", cli.GoFlagsEnv).Output()
	if err != nil {
		return fmt.Errorf("reading GOFLAGS: %w", err)
	}
	flags, err := parseGoArgs(action, args, string(defaults))
	if err != nil {
		return err
	}
	if debugDir != "" {
		defaults, err = prepareDebugDirectory(debugDir, flags.list, defaults)
		if err != nil {
			return err
		}
	}
	test := action == cli.Test || action == cli.TestSource || action == cli.PrepareTest
	// Debug builds reserve test identifiers without registering test-only handlers.
	data, err := discover(flags.list, test || action == cli.DebugFlags)
	if err != nil {
		return err
	}
	switch action {
	case cli.Prepare, cli.PrepareTest:
		return prepareIDE(data, test)
	case cli.DebugFlags:
		return printDebugFlags(data, strings.TrimSpace(string(defaults)))
	case cli.TestSource:
		// The VS Code launcher runs go test directly to preserve its exit status.
		_, err := os.Stdout.Write(data)
		return err
	}
	cover, err := flags.coverage(action, data)
	if err != nil {
		return err
	}
	return overlay.Run(cli.GoTool, action, flags.args, data, cover)
}
