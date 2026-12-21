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
needed and add GBL.

```sh
go mod init example.com/hello
go get github.com/gblgo/gbl
```

Save this complete program as **`main.go`** before running any GBL command.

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

Run the following command from the directory containing that main package.

```sh
go run github.com/gblgo/gbl/cmd/gbl run
```

Open [http://localhost:9801/hello?name=Ada](http://localhost:9801/hello?name=Ada)
to get `Hello, Ada!`.

The CLI generates `RegisterRoutes([]Route{...})` with each route's method,
path, handler and parameter names, then passes it to Go through a build overlay.
Generated source stays outside your checkout. `Run` requires that generated
table, even for an application with no routes. Registration is automatic.
Plain `go run .` omits the table and fails at startup. Plain Go builds and
tests also skip annotation discovery. Reserve `zz_gbl_routes.go` and
`zz_gbl_routes_test.go` for the overlay.

Use `//` line comments directly above ordinary, non-generic package functions.
Methods, `main` and `init` cannot be handlers. Export handlers outside the main package.
Use `@Get`, `@Post`, `@Put`, `@Patch`, `@Delete`, `@Head` or `@Options`.
Spelling is case-sensitive. Known directives with the wrong case produce
source-location diagnostics. Path parameters support both `/users/{id}` and
`/users/:id`. Route paths and package prefixes need a nonempty segment.
`/` alone is unsupported. Each parameter must occupy a whole segment and
have a distinct Go identifier other than `_`. The combined path allows up to
1,024 nonempty segments. Changing parameter names or switching between
`{id}` and `:id` cannot distinguish two routes with the same method.

Literal matches take priority. HEAD tries explicit HEAD routes before falling
back to GET. A known path without an explicit OPTIONS handler returns 204
with `Allow` for ordinary OPTIONS. Another supported method on that path
returns 405 if unmatched. An unknown path returns 404. Requests containing an
encoded slash (`%2F`) are rejected with 400.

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

## Handler signatures and binding

Handlers must be non-variadic and may return at most one value. Name every
business and file parameter. A single self-describing struct can also bind
through its fields alone. GBL injects `*gbl.Context`, `http.ResponseWriter` and
`gbl.SSEWriter` separately. Use `c.Context()` for cancellation and `c.Body()`
for raw reads. A bare `*http.Request` parameter is unsupported.

Add this handler to the quickstart to bind a JSON object and a path parameter.

```go
type UserInput struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// @Post("/users/{id}")
func updateUser(input UserInput) UserInput {
	return input
}
```

With `Content-Type: application/json`, posting `{"id":2,"name":"Ada"}` to
`/users/7` returns `{"id":7,"name":"Ada"}`. A string in the numeric `id`
field fails with 400 before the path override.

| Method and media type | Automatic inputs in addition to the path |
| --- | --- |
| GET, HEAD, DELETE, OPTIONS | URL query only |
| POST, PUT, PATCH with nonempty `application/json` or `application/*+json` | JSON body. Missing JSON fields do not fall back to query values |
| POST, PUT, PATCH with `application/x-www-form-urlencoded` or no Content-Type | Form values, then query values for absent keys |
| POST, PUT, PATCH with `multipart/form-data` | Body fields and files, then query values for absent text keys |
| POST, PUT, PATCH with another valid media type | URL query. The body stays available for manual reading |

- A single business parameter receives the whole JSON value. For `func save(name string)`
  the body is `"Ada"`. For `func save(name string, count int)` use
  `{"name":"Ada","count":2}`. Injected parameters do not change that count.
- JSON member names match exactly, including nested struct fields. Set an explicit
  `json` tag or GBL lowercases only the first rune (`ID` becomes `iD`).
  `json:"-"` skips a field. Unknown names are ignored. A type implementing
  `json.Unmarshaler` controls its own decoding.
- A bound value or its pointer can implement `Validate() error`. The first
  non-nil error stops the handler and normally returns its message with 400.
  Keep validation messages safe to display. Nil pointers skip validation.
- Structs, maps, arrays and non-byte slices return JSON. Scalars, byte slices
  and errors produce text. Returning an error alone does not choose an error
  status. Use an explicit response or a context abort to set one.

## Startup, middleware and shutdown

Configure the single engine before `Run`. Each of `SetConfig`, `SetLogger`,
`SetCorsConfig`, `SetCompress`, `SetMaxBodySize`, `SetMaxFileSize` and
`SetMaxUploadFileSize` may be called once. `Run` blocks and can be claimed
only once per process, even if startup fails.

The default listener uses **all interfaces** on port `9801`. Read, header-read,
write and idle timeouts default to 10s, 5s, 10s and 60s respectively.
`SetConfig` replaces the entire snapshot. Supply a decimal `Port` string
without a leading colon and either both TLS paths (`CertFile`, `KeyFile`) or
neither. Zero read and write timeouts disable their server deadlines. Zero
header-read and idle timeouts inherit the read timeout. SSE applies a separate
per-frame deadline.

Custom loggers must handle concurrent calls, return promptly and avoid
calling the GBL logging functions recursively. At startup GBL probes
`Warn` and `Error`. A logger panic triggers a best-effort diagnostic and
exits the process with status 1, skipping pending defers.

For middleware that checks a request before the handler, replace the
quickstart's `main` with the following function.

```go
func main() {
	gbl.Use(func(c *gbl.Context) {
		if c.Path() == "/hello" && c.Query("name") == "" {
			c.AbortWithStatusString(400, "name is required")
		}
		c.Next()
	})
	gbl.Run()
}
```

`Use` appends middleware in registration order. `Next` runs the rest of the
chain immediately, so code after it can inspect `c.Result()`. Returning
without calling `Next` still lets the chain continue. `AbortWithStatusString`
and `AbortWithStatusJSON` terminate it and skip ordinary code after `Next`.
Deferred cleanup still runs. An already recorded status or response is preserved.
Keep the pooled context, writer and body within the request lifetime.

The default panic renderer preserves framework errors and sends a generic 500
for unexpected panics. **`RegisterPanicProcessor` takes over the status and
body even for binding, validation and body-limit failures** reaching the
outer panic boundary. An unconditional 500 processor turns those 400 and 413
responses into 500s. Avoid disclosing internal errors. Committed or hijacked
responses cannot be replaced. `http.ErrAbortHandler` propagates to `net/http`.

SIGINT or SIGTERM starts a five-second graceful shutdown. For explicit
shutdown, call `gbl.Shutdown(ctx)` from another goroutine and wait for it
to return before the process exits. Windows services should use their own
stop hook because SIGTERM may never arrive.

## CLI and optional editor integration

The full `go run github.com/gblgo/gbl/cmd/gbl ...` command needs no installation
or editor setup. Every run, test or build regenerates the route table.
Use package targets such as `.` or `./...` for build and test, not named Go files:

```text
named Go file "main.go" would omit generated routes, use a package target such as "." or "./..."
```

`gbl run` always builds the current main package; use `gbl run . <arguments>`
to pass arguments to your program. Arguments after `.` are not build targets.
There is no `setup` command.

`run`, `build` and `test` forward Go build/test flags, with GBL supplying the
route-registration overlay. Source-selection flags such as `-tags` also apply
to route discovery. Change directory before invoking GBL. The CLI rejects
`-C` and a custom `-overlay`, including an overlay inherited from `GOFLAGS`.

### Optional setup

Run each command you need from the application's main package. The project
needs a `go.mod` and a valid `func main()` in an active non-test file.

| Goal | Command | What changes |
| --- | --- | --- |
| Install or update the `gbl` shortcut | `go run github.com/gblgo/gbl/cmd/gbl init` | Per-user launcher and user PATH if needed. No editor files. |
| Configure GoLand | `go run github.com/gblgo/gbl/cmd/gbl init --goland` | **GBL** and **GBL Test** in `.run/` only. No launcher installation or PATH changes. |
| Configure VS Code without the GBL extension | `go run github.com/gblgo/gbl/cmd/gbl init --vscode` | Launcher, user PATH if needed, VS Code adapters and project settings for **Run Test**, **Debug Test** and **F5**. |

**Upgrading from an earlier CLI?** Plain `init` now handles the launcher only.
If your script used it to configure GoLand, add `init --goland` as a separate
step. GoLand runs the project CLI through `go run` and works without the shortcut.
With the GBL VS Code extension, use its **Initialize or Update Launcher** command
or let it prepare the launcher on first use. You can skip `init --vscode`.

Restart the terminal or IDE after a PATH change. The launcher resolves the
current project's GBL module and local replacements on each invocation.
Once installed, use `gbl init --goland` or `gbl init --vscode` in another project.
Choose one editor flag per invocation. Route changes need no repeated setup.
Debugging requires Delve. Initialization creates no Go source and checks the
entry point only. Use `gbl build .` for full compilation.

`check-launcher` compares the launcher's embedded Go module version with the
project's selected GBL version and prints `up-to-date` or `outdated`, not a version
number. `init` rebuilds missing or differently versioned compatible launchers,
including the debug/test adapters in `--vscode` mode. No separate version file or
manually maintained version constant is needed. Versioned replacements use their
actual release; local replacements use `(devel)`. Same-version source edits do not
trigger a rebuild. Unrelated executables and symbolic links are never overwritten.
Updates build before replacing the old executable. A running Windows launcher may
leave a `.gbl-previous-*` backup until it exits; a later launcher update removes
unlocked compatible backups.

GoLand configurations live in `.run/`. For fresh generated configurations,
`init --goland` also creates `.run/.gitignore` when no local ignore file already exists,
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
run `.\hello.exe` in PowerShell. Quote flags with dotted filenames in PowerShell,
for example `gbl test '-coverprofile=coverage.out' ./...` and
`go tool cover '-func=coverage.out'`. The binary needs neither application
source nor the GBL CLI or DWARF metadata at runtime. Parameter names and
route metadata are compiled into the generated table. `-trimpath` and
symbol/DWARF stripping are supported.

## Request limits and streaming

- `Context.Query` and `QueryValues` are tolerant accessors. Strict query/form
  syntax checks run only on binding paths that parse those inputs; JSON binding
  does not parse an unused malformed query. The 10,000-parameter query cap is
  checked before routing even for JSON. URL-encoded bodies have a separate
  10,000-parameter cap. Empty pairs between ampersands count.
- A handler with only injected parameters does not trigger automatic binding.
  `FormValue` and `PostFormValue` do not initiate parsing. Before binding,
  `FormValue` can only read the query. After binding, the body may be exhausted.
  A known oversized POST, PUT or PATCH body fails with 413 before the handler.
  For unknown lengths, a raw reader must handle `*http.MaxBytesError` itself.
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
  aggregate in-memory file content (2 MiB by default). Its effective budget is
  capped by the per-file limit. Known bodies of at least
  64 KiB stream only when the total cap fits both that limit and the file memory
  budget. Other bodies remain buffered and may require a file-size scan before
  parsing can spill to disk. Use named `multipart.FileHeader` parameters,
  pointers to them or slices of either. Close opened files and copy any data
  you need before request cleanup removes temporary files.
- `SetCorsConfig` handles preflights before routing. A preflight needs a
  single valid method token. List `Authorization` explicitly in `AllowedHeaders`.
  With credentials enabled, origins, methods and request headers must all be
  explicit. Actual requests can still reach handlers when CORS permission
  is denied. Enforce access control in your application.
- To stream server-sent events, declare `gbl.SSEWriter` on a GET handler
  with no return value or other response writer. Check errors from `Send`
  and select on `Done()` to stop a long-running stream. Returning ends it.

## Generated-source cache

CLI run/test/build overlays are private temporary inputs removed after the Go
command finishes. IDE preparation instead retains immutable generated sources
under the user home at `.gbl/overlays/<checkout-hash>/`, with separate application,
test and debug manifests. The checkout path determines the hash.

Old persistent sources are not automatically garbage-collected: native Go/IDE
build readers do not register their lifetime, so even an older manifest's source
may still be in use. **Stop all related Go builds, IDE launches and debug sessions
first**, then, if needed, manually remove only this checkout's cache directory
under the user home. The next `prepare`/`prepare-test` (including IDE pre-launch preparation), debug
preparation or initialized editor launch recreates the needed inputs. Use
`init --goland` or `init --vscode` to restore generated editor settings.
Neither command populates the route cache. The manifest path appears in GoLand's generated run configurations or
`gbl debug-flags` output. Do not remove another checkout's cache or clear it during
active builds or debugging.

## Testing the framework

The framework's `*_test.go` files are local and excluded from Git. With those
files present, run `go test -count=1 ./...` and `go vet ./...` from the repository root.
These tests exercise the framework and its CLI directly. The CLI tests use
temporary application modules with a local replacement. The debug adapter
test starts a child process and uses the local loopback interface. Run
`go test -race -count=1 ./...` on a supported platform with cgo and a C
compiler available. In an annotated application, continue to use `gbl test`
so the application receives its generated route table.
