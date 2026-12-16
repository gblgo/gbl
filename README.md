<h1 align="center">Grand Blue Lore</h1>

<p align="center">
    <img alt="Go Badge" src="https://img.shields.io/badge/Go-2b7d9c?logo=go&logoColor=fff&style=flat"/>
    <img alt="License Badge" src="https://img.shields.io/github/license/gblgo/gbl"/>
</p>

<p align="center">
    <a href="https://gblgo.pages.dev/">Visit the official GBL documentation</a>
</p>

## Project setup

Use **Go 1.27 or later**. In a new project directory, run these commands once.
Skip `go mod init` if you already have a module.

```sh
go mod init example.com/hello
go get github.com/gblgo/gbl
```

## 1. Register routes in Go

Call `gbl.Get`, `gbl.Post`, or another registration function before `gbl.Run()`.
You can also register routes in `init()` or group them under a shared prefix.

```go
package main

import "github.com/gblgo/gbl"

func hello(name string) string {
	return "Hello, " + name + "!"
}

func main() {
	gbl.Get("/hello", hello)
	gbl.Group("/v1").Get("/ping", func() string { return "pong" })
	gbl.Run()
}
```

Save this as `main.go` and run `go run .`. Open
[http://localhost:9801/hello?name=Ada](http://localhost:9801/hello?name=Ada)
to see `Hello, Ada!`. Manual registration needs no CLI setup.

## 2. Register routes with annotations

For the same greeting, use this alternative `main.go` and add
`controller/hello.go`. Use a GBL version that includes `cmd/gbl`.

**`main.go`**

```go
package main

import "github.com/gblgo/gbl"

func main() {
	gbl.Run()
}
```

**`controller/hello.go`**

```go
package controller

// @Get("/hello")
func Hello(name string) string {
	return "Hello, " + name + "!"
}
```

Run `go run github.com/gblgo/gbl/cmd/gbl run` from the directory containing
the main package. The CLI imports the handler package and registers the route
through a temporary Go build overlay. Generated Go files stay outside the project.

Place each annotation directly above an ordinary, non-generic function.
Handlers outside the main package must be exported. **Spelling is case-sensitive.**
Use `@Get`, `@Post`, `@Put`, `@Patch`, `@Delete`, `@Head`, or `@Options`.
The CLI reports misspellings such as `@GET`, `@post`, and `@scan` with the source location.

### Choose which files to scan

**Without `@Scan`**, GBL scans the main package and eligible subpackages
recursively under the application directory in the same module. There is no
required folder or filename suffix. Go build constraints apply. Test files,
dependencies, nested modules, and other main packages are excluded.
GBL skips `internal` packages that the main package cannot import.

**With `@Scan`**, GBL scans the entire main package plus files matching
any listed rule. For example, replace the `main` function above with this one.

```go
// @Scan("controller", "*Handler.go")
func main() {
	gbl.Run()
}
```

This includes all files under `controller/` and files ending in `Handler.go`
at any depth. A file matching several rules is scanned once. The `api/`
directory has no special status.

| Rule | Matches |
| --- | --- |
| `"controller"` | All Go files in `controller/` and its subdirectories |
| `"hello.go"` | Files named `hello.go` at any depth |
| `"*Api.go"` | Files such as `UserApi.go`, with that exact case |
| `"api_*.go"` | Filenames starting with `api_` at any depth |
| `"api/*.go"` | Only Go files directly inside `api/` |
| `"internal/**/*Controller.go"` | Matching files in `internal/` and its descendants |

Use one `// @Scan(...)` directly above `func main()` with one or more
double-quoted rules. Paths are relative to the main package. Use `/` on all
platforms. Directory and file names are **case-sensitive even on Windows**.
A missing or incorrectly cased directory such as `"Controller"` instead of
`"controller"` causes an error. Filename patterns can match zero files.
If `@Scan` selects a handler in an `internal` package the main package
cannot import, the CLI reports an error.

## GBL CLI

Run commands in the main package directory. Plain `go run .`, `go test`,
and `go build` only include manual registrations. For annotated routes,
use the GBL commands or the editor configurations below.

### Optional one-time setup

Choose the command for your editor **once per project and editor**.

| Editor | First setup | What to use afterwards |
| --- | --- | --- |
| GoLand | `go run github.com/gblgo/gbl/cmd/gbl init` | **GBL** or **GBL Test** in the run configurations |
| VS Code | `go run github.com/gblgo/gbl/cmd/gbl init --vscode` | **GBL**, **GBL Test**, **Run Test**, or **Debug Test** |

The first setup installs the shared `gbl` shortcut for your user account
and updates PATH if needed. Reopen your terminal or IDE after a PATH change.
For another project, run `gbl init` or `gbl init --vscode` once to create
its local editor configuration in `.run/` or `.vscode/`. Adding routes or
changing `@Scan` requires no further setup. VS Code debugging requires Delve.

If you set up GoLand with an earlier version of GBL, run `gbl init` again
to update the generated configurations. GBL won't overwrite customized files.

### Everyday commands

Use package paths such as `.` or `./...` with `gbl build` and `gbl test`.
Individual `.go` files are unsupported.

| Task | With the shortcut | Without setup |
| --- | --- | --- |
| Start the app | `gbl run` | `go run github.com/gblgo/gbl/cmd/gbl run` |
| Run tests | `gbl test ./...` | `go run github.com/gblgo/gbl/cmd/gbl test ./...` |
| Run tests with coverage | `gbl test -cover ./...` | `go run github.com/gblgo/gbl/cmd/gbl test -cover ./...` |
| Build a binary | `gbl build` | `go run github.com/gblgo/gbl/cmd/gbl build` |
| Show help | `gbl help` | `go run github.com/gblgo/gbl/cmd/gbl help` |

Each run, test, or build refreshes annotated routes automatically.
The built binary runs on its own without source files or the GBL CLI.
