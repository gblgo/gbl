# GBL Boot

Boot is an optional Go module for integration packages. GBL owns the HTTP
server, signals and shutdown. Applications keep a single entry point.

## Application

In a module named `example.org/shop`, use the local adapter shown below.

```go
package main

import (
    _ "example.org/shop/internal/audit"
    "github.com/gblgo/gbl"
)

func main() { gbl.Run() }

// @Get("/ping")
func ping() string { return "pong" }
```

Put `application.yaml` in the working directory and start with `gbl run`.

```yaml
gbl:
  application:
    name: shop
  profiles:
    active: dev
  server:
    port: 9801
    read-header-timeout: 5s
  shutdown:
    timeout: 10s
  audit:
    enabled: true
    label: checkout
```

Only imported adapters can register components. An omitted switch or
`enabled: false` skips configuration and startup for that component. With
Boot loaded, enabling an unknown component fails startup. A core-only
binary has no configuration file reader.

## Adapter

Create `internal/audit/audit.go` in the application.

```go
package audit

import (
    "context"
    "errors"
    "log"

    "github.com/gblgo/gbl/boot"
)

func init() {
    boot.Register("audit", configure)
}

func configure(cfg boot.Config) (boot.Component, error) {
    var options struct{ Label string }
    if err := cfg.Bind("", &options); err != nil {
        return boot.Component{}, err
    }
    if options.Label == "" {
        return boot.Component{}, errors.New("gbl.audit.label is required")
    }
    return boot.Component{
        Start: func(context.Context) error {
            log.Printf("opening audit log for %s", options.Label)
            return nil
        },
        Close: func(context.Context) error {
            log.Printf("closing audit log for %s", options.Label)
            return nil
        },
    }, nil
}
```

- Use a lower-case, dot-separated path under `gbl`. Optional trailing arguments
  to `Register` name required components. Each dependency must be enabled.
- `init` only registers metadata. Boot checks dependencies and runs all
  configuration functions before the first `Start`. Acquire resources in
  `Start`. Independent roots use lexical order, dependencies run first.
- `cfg.Bind("", &options)` reads the component's own fields except `enabled`.
  Use YAML tags for names such as `server-addr`. Unknown struct fields fail
  binding. Use `cfg.Bind("application.name", &name)` for shared values.
  Missing fields retain defaults supplied by the adapter.
- `Ready` receives the actual listening address. `Stopping` undoes registration
  before HTTP drains. `Close` releases resources after drain or startup failure.
  Both run in reverse order and must tolerate partial startup, including a
  failing callback's own work. Honor context cancellation, even during cleanup.
  Callbacks must never synchronously call `gbl.Shutdown`.
- `boot.Health(ctx)` returns liveness, readiness and an aggregate error.
  Liveness begins after startup work completes. Readiness requires all
  `Ready` callbacks and all configured `Check` callbacks to succeed.
  Checks run on demand and must support concurrent callers and cancellation.
  Boot withdraws readiness and cancels active checks before deregistration.
  Probe routes are opt-in and belong to the application or an adapter.

## Configuration

Boot reads optional `application.yaml` and `application-{profile}.yaml` files,
then applies environment variables and finally `--gbl.path=value` arguments.
Mappings merge recursively. Scalars and lists replace earlier values.
Use a single YAML document with nested mappings under `gbl`. Component
selection is fixed for the lifetime of the process.

- Select the profile from `gbl.profiles.active`, `GBL_PROFILES_ACTIVE` or
  `--gbl.profiles.active=dev`, in increasing priority. Use letters, digits,
  hyphens and underscores. Profile files cannot select another profile.
- Examples include `GBL_AUDIT_ENABLED=true`, `GBL_SERVER_READ_TIMEOUT=3s`
  and `--gbl.server.port=0`. Environment keys use the longest known section.
  To specify nested levels explicitly, separate them with double underscores
  and use a single underscore for a hyphen.
- Server fields are `port`, `cert-file`, `key-file`, `read-timeout`,
  `read-header-timeout`, `write-timeout` and `idle-timeout`. Omitted values
  keep GBL defaults. Explicit `gbl.SetConfig` takes priority for the whole
  server configuration. `gbl.shutdown.timeout` controls the core's signal
  and rollback budget. Manual shutdown uses the caller's context.

## Local development

The core lifecycle protocol is currently unreleased. This module uses a
temporary sibling replacement. A separate application needs its own
replacements for both modules while developing against the checkout.

```sh
go mod edit "-replace=github.com/gblgo/gbl=/path/to/gbl"
go mod edit "-replace=github.com/gblgo/gbl/boot=/path/to/gbl/boot"
go mod tidy
```

Run `go test ./...` and `go vet ./...` in both module directories with
`GOWORK=off`. Before publishing Boot, require a released core version,
remove the local replacement and verify an independent consumer without
replacements. Boot tags in the shared repository use the `boot/vX.Y.Z` prefix.
