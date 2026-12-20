<h1 align="center">Grand Blue Lore</h1>

<p align="center">
    <img alt="Go Badge" src="https://img.shields.io/badge/Go-2b7d9c?logo=go&logoColor=fff&style=flat"/>
    <img alt="License Badge" src="https://img.shields.io/github/license/gblgo/gbl"/>
</p>

<p align="center">
    <a href="https://gblgo.pages.dev/">Visit the official GBL documentation</a>
</p>

## Annotation-only quickstart

Use **Go 1.27 or later**. In your application directory, create a module if
needed and add GBL:

```sh
go mod init example.com/hello
go get github.com/gblgo/gbl
```

Save this complete program as **`main.go`** before running any GBL command:

```go
package main

import "github.com/gblgo/gbl"

func main() {
	gbl.Run()
}

// @Get("/hello")
func hello(name string) string {
	return "Hello, " + name + "!"
}
```

Run from the directory containing that main package:

```sh
go run github.com/gblgo/gbl/cmd/gbl run
```

Open [http://localhost:9801/hello?name=Ada](http://localhost:9801/hello?name=Ada)
to get `Hello, Ada!`.

The CLI generates `RegisterRoutes([]Route{...})` with each route's method,
path, handler and parameter names, then passes it to Go through a build overlay.
Generated source stays outside your checkout. `Run` requires that generated
table, even for an application with no routes. There is no manual route
registration workflow: plain `go run .` omits the table and fails at startup;
plain Go builds and tests likewise do not discover annotations.

Place route annotations directly above ordinary, non-generic package functions,
not methods, `main` or `init`. Handlers outside the main package must be exported.
Use `@Get`, `@Post`, `@Put`, `@Patch`, `@Delete`, `@Head` or `@Options`.
Spelling is case-sensitive; known directives with the wrong case produce
source-location diagnostics. Path parameters support both `/users/{id}` and
`/users/:id`. Route paths and package prefixes must contain a nonempty segment;
`/` alone is not supported.

## Scan scope

Without `@Scan`, the CLI scans the main package and eligible subpackages
recursively below the application directory in the same module. No folder name
or filename suffix is required. Go's active-file selection and build constraints
apply. Test files do not declare routes; dependencies, nested modules, other main
packages and packages skipped by Go's recursive package listing are excluded.
By default, internal packages that the main package cannot import are skipped.

To limit additional route files, put one `@Scan` directly above `func main()`:

```go
// @Scan("controller", "*Handler.go")
func main() {
	gbl.Run()
}
```

The entire main package is always scanned. Other packages contribute routes only
from files matching at least one rule; a file matching several rules is scanned
once. The example includes descendants of `controller/` and filenames ending in
`Handler.go` at any depth. The `api/` directory has no special status.

| Rule | Matches |
| --- | --- |
| `"controller"` | Active Go files in `controller/` and its descendants |
| `"hello.go"` | Files named `hello.go` at any depth |
| `"*Api.go"` | Filenames such as `UserApi.go`, with that exact case |
| `"api_*.go"` | Filenames starting with `api_` at any depth |
| `"api/*.go"` | Go files directly inside `api/`, not its descendants |
| `"internal/**/*Controller.go"` | Matching files in `internal/` and its descendants |

Use one or more double-quoted rules relative to the main package directory,
with `/` separators on every platform. `*` matches within a path segment;
`**` must be a whole directory segment and matches zero or more directories.
Directory and filename matching is case-sensitive even on Windows. Fixed
directory prefixes must exist with the exact spelling; filename patterns may
match zero files. Selecting a handler in an internal package that main cannot
import is an error. Scan rules do not override Go's active-file or package rules.

## Package route prefixes

Optionally replace the `package main` line in the quickstart with:

```go
// @Group("/v1")
package main
```

The greeting then lives at `/v1/hello`. Declare `@Group` above the package
declaration in **only one active non-test file per package**. It prefixes every
selected route in that package, including routes in other files. It is only a
path prefix: there is no `@GroupUse`, group middleware or inheritance into
subpackages. Each subpackage declares its own prefix independently.

When `@Scan` selects route files in a package, prefix metadata is still read from
all its active non-test files, even if the file declaring `@Group` is excluded
from route selection. Build-excluded files do not contribute that metadata.
Duplicate package declarations of `@Group` are errors, even with equal prefixes.

## Middleware and exceptions

Inject global middleware and the panic processor through ordinary code in
`main`, before `Run`, not annotations. For example, replace the quickstart's
`main` function with:

```go
func main() {
	gbl.Use(func(c *gbl.Context) {
		c.Next()
	})
	gbl.RegisterPanicProcessor(func(_ any) (any, gbl.HTTPStatus) {
		return "Internal Server Error", gbl.HTTPStatus(500)
	})
	gbl.Run()
}
```

`Use` appends middleware to the global route chain. A panic processor renders
panics reaching the outer request boundary only while the response is
uncommitted and unhijacked; it must not expose internal error details.
`http.ErrAbortHandler` bypasses framework logging and panic rendering and
propagates to `net/http` to abort the request, rather than becoming a 500 reply.

## CLI and optional editor integration

The full `go run github.com/gblgo/gbl/cmd/gbl ...` command needs no installation
or editor setup. Every run, test or build regenerates the route table.
Use package targets such as `.` or `./...` for build and test, not named Go files:

```text
named Go file "main.go" would omit generated routes; use a package target such as . or ./...
```

`gbl run` always builds the current main package; use `gbl run . <arguments>`
to pass arguments to your program. Arguments after `.` are not build targets.
There is no `setup` command.

`run`, `build` and `test` forward Go build/test flags, with GBL supplying the
route-registration overlay. Source-selection flags such as `-tags` also apply
to route discovery.

If you want a per-user `gbl` shortcut, optionally run one of these commands
from the application's main package:

| Mode | Optional initialization | Afterwards |
| --- | --- | --- |
| GoLand | `go run github.com/gblgo/gbl/cmd/gbl init` | **GBL** (Run/Debug) or **GBL Test** |
| VS Code without an extension | `go run github.com/gblgo/gbl/cmd/gbl init --vscode` | **GBL**, **GBL Test**, **Run Test** or **Debug Test** |
| Launcher only | `go run github.com/gblgo/gbl/cmd/gbl init --launcher-only` | Global `gbl` command; no IDE files or debug/test adapters |

`--vscode` and `--launcher-only` are mutually exclusive. Launcher-only mode is
for command-line use or extensions that manage their own IDE integration; it
creates neither `.vscode/` nor `.run/` configurations.

Before `init`, have an existing `go.mod` and a buildable main package with its
`func main()` entry point. `init` is not a project scaffolder and creates no Go
source. It installs shared launchers, may update the user PATH and, unless
`--launcher-only` is selected, writes local editor configurations. Restart the
terminal/IDE if PATH changed. Debugging requires Delve.

The global launcher delegates to `go run github.com/gblgo/gbl/cmd/gbl` in the
calling project, using that project's selected dependency and local replacements.
It does not pin every project to one global framework version. After installation,
another project can use `gbl init`, `gbl init --vscode` or `gbl init --launcher-only`.
Route changes require no repeated initialization.

`check-launcher` compares the launcher's embedded Go module version with the
project's selected GBL version and prints `up-to-date` or `outdated`, not a version
number. `init` rebuilds missing or differently versioned compatible launchers,
including the debug/test adapters in `--vscode` mode. No separate version file or
manually maintained version constant is needed. Versioned replacements use their
actual release; local replacements use `(devel)`. Same-version source edits do not
trigger a rebuild. Unrelated executables and symbolic links are never overwritten.
Updates build before replacing the old executable. A running Windows launcher may
leave a `.gbl-previous-*` backup until it exits; a later successful `init` removes
unlocked compatible backups.

GoLand configurations live in `.run/`. For fresh generated configurations,
`init` also creates `.run/.gitignore` when no local ignore file already exists,
ignoring only its generated configuration files and that ignore file. This is
an intentional local Git ignore, not a build exclusion: **GBL Run/Debug still
works**. Existing ignore rules are not overwritten, and customized editor
configurations are not replaced. Exact older generated configurations may be
upgraded; VS Code can use a separate `GBL.code-workspace` when existing settings
conflict.

| Task | With the optional shortcut | Without initialization |
| --- | --- | --- |
| Start the app | `gbl run` | `go run github.com/gblgo/gbl/cmd/gbl run` |
| Run tests | `gbl test ./...` | `go run github.com/gblgo/gbl/cmd/gbl test ./...` |
| Test coverage | `gbl test -coverprofile=coverage.out ./...` | `go run github.com/gblgo/gbl/cmd/gbl test -coverprofile=coverage.out ./...` |
| Build | `gbl build -o hello .` | `go run github.com/gblgo/gbl/cmd/gbl build -o hello .` |
| Build with coverage | `gbl build -cover -o hello .` | `go run github.com/gblgo/gbl/cmd/gbl build -cover -o hello .` |
| Check launcher status | `gbl check-launcher` | `go run github.com/gblgo/gbl/cmd/gbl check-launcher` |
| Show help | `gbl help` | `go run github.com/gblgo/gbl/cmd/gbl help` |

Test registration is injected as a `_test.go` file, outside production coverage.
Instrumented `gbl build -cover` and `gbl run -cover` exclude generated registration
through a coverage-tool wrapper while retaining application instrumentation.
An existing `-toolexec` wrapper is preserved. Inspect test coverage with
`go tool cover -func=coverage.out`. For binary coverage, set `GOCOVERDIR` to an
existing directory when running the instrumented binary, exercise the app and
stop it gracefully, then use `go tool covdata textfmt -i=<directory> -o=coverage.out`.
These registration-exclusion guarantees apply to `gbl test` and CLI coverage
builds/runs, not generally to IDE debug-test launches. IDE testing and debugging
use separate preparation paths; do not assume identical coverage treatment.

For a stripped deployment binary:

```sh
go run github.com/gblgo/gbl/cmd/gbl build -trimpath -ldflags="-s -w" -o hello .
```

Run the binary itself with `./hello`. On Windows, build with `-o hello.exe` and
run `hello.exe`. It needs neither application source nor the GBL CLI or DWARF
metadata at runtime; parameter names
and route metadata are compiled into the generated table. `-trimpath` and
symbol/DWARF stripping are supported.

## Request semantics

- `Context.Query` and `QueryValues` are tolerant accessors. Strict query/form
  syntax checks run only on binding paths that parse those inputs; JSON binding
  does not parse an unused malformed query.
- For JSON struct arguments, successful JSON decoding and field-type checks
  precede path-field overrides. A path value does not hide an invalid JSON field
  type. Scalar parameters retain their separate path-first rule; JSON syntax
  is still checked even when path values supply all business parameters.
- With `SetCompress`, rejecting `identity` forces an acceptable gzip encoding
  even for small, noncompressible or non-beneficial automatic responses; if gzip
  is also unacceptable, the automatic response becomes an empty 406. This does
  not take ownership of already encoded, committed, hijacked, streaming, partial
  or body-forbidden responses.
- Multipart uses `SetMaxBodySize` for the total body cap (5 MiB by default) and
  `SetMaxUploadFileSize` for each file (1 MiB by default). `SetMaxFileSize` controls
  aggregate in-memory file content, not upload size or total request memory; its
  effective budget is capped by the per-file limit. Known bodies of at least
  64 KiB stream only when the total cap fits both that limit and the file memory
  budget. Other bodies remain buffered and may require a file-size scan before
  parsing can spill to disk.

## Generated-source cache

CLI run/test/build overlays are private temporary inputs removed after the Go
command finishes. IDE preparation instead retains immutable generated sources
under the user home at `.gbl/overlays/<checkout-hash>/`, with separate application,
test and debug manifests. The checkout path determines the hash.

Old persistent sources are not automatically garbage-collected: native Go/IDE
build readers do not register their lifetime, so even an older manifest's source
may still be in use. **Stop all related Go builds, IDE launches and debug sessions
first**, then, if needed, manually remove only this checkout's cache directory
under the user home. The
next `prepare`/`prepare-test` (including IDE pre-launch preparation), debug
preparation or initialized editor launch recreates the needed inputs. `init`
can restore generated editor integration but does not itself populate the route
cache. The manifest path appears in GoLand's generated run configurations or
`gbl debug-flags` output. Do not remove another checkout's cache or clear it during
active builds or debugging.
