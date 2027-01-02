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

    "github.com/gblgo/gbl"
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
            gbl.Info("Opening audit log", "label", options.Label)
            return nil
        },
        Close: func(context.Context) error {
            gbl.Info("Closing audit log", "label", options.Label)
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
merges an optional remote document, then applies environment variables and
finally `--gbl.path=value` arguments.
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

After the listener starts, a timed-out shutdown can be retried. The retry
waits for any in-progress `Stopping` or `Close` without invoking it again.
Forced shutdown closes the listener and allows Run to return. Pending cleanup
waits for Ready and in-flight checks before releasing resources. Callbacks
must honor cancellation to finish before process exit. Startup preparation
and rollback before listener publication also require cooperative callbacks.

## Typed application settings

Declare readers at package scope with `github.com/gblgo/gbl/boot/config`.
Importing this package enables Boot even for local-only applications.
Keep application values under `gbl.business` so that a nested `enabled`
flag is treated as a business setting. Read after startup.

```go
var quantity = config.Bind("business.quantity", func(n int) error {
    if n < 0 {
        return errors.New("quantity cannot be negative")
    }
    return nil
})
```

`quantity()` returns the current validated value. Missing fields use Go
zero values. Use a validator to require nonzero fields. Bind related fields
as one struct when a read must see one version. Readers return independent
values. Simple slices of strings or ints and string-to-string maps are
cloned from the validated value. Other mutable structures are decoded again
on read. Validators must be pure and their errors safe to log.

Adapters use `boot.RegisterSource` to declare an optional document source.
The enabled provider opens before component configuration and closes after
component cleanup. Configure at most one source. Its parent section,
`application.name` and `profiles` are local bootstrap settings. Publish
one YAML document with a nonempty `gbl` mapping. Initial load or validation
failure aborts startup. Each notification rebuilds from the original local
files, so removed keys fall back to local values. Readers change together
after all bindings validate. On failure the previous snapshot remains in
use. Transient read errors trigger backoff. Runtime changes do not restart
components or rebind listeners.

Enabled adapters can use `Component.Reload` to validate rule changes.
Boot checks all component candidates and typed bindings before running
the returned commits. An error or panic triggers a reverse pass over
attempted commits, including the failing one. Boot calls Reload with
the previous configuration and runs the returned restore function.
Implementations must tolerate restoration after a partial commit.
The typed snapshot changes only after success. External components can
briefly observe different versions. Restore failures are reported together
with the original error and require operator attention.
Sentinel uses this mechanism to reload route limits and service breakers.

## HTTP guards and routes

After startup and before the HTTP listener opens, Boot collects each enabled
component's `Authenticate` and `Authorize` callbacks. All authentication
callbacks run first, followed by authorization, application middleware and
the route handler. An HTTP guard rejects a request with a GBL abort method.
The JWT adapter sets `gbl.security.subject` on the request context. A custom
`Authenticate` guard can set the same string key after verifying identity.

An optional `Component.Routes` function receives a private copy of the route
metadata generated by the CLI. Its additional routes go through the same
validation, middleware and guards as application routes. A generation error
or a conflicting route fails startup. Swagger uses this hook to serve its
OpenAPI document and bundled assets.

## HTTP observations

Adapters can opt into `Component.RequestContext` to let synchronous calls
on the handler goroutine inherit the current deadline and cancellation.
Cloud Client, RocketMQ publishers and Redis use this setting. Cloning
inbound headers remains independent and requires a generated header hook.

`Component.HTTP` runs for an inbound exchange or a logical Cloud Client
call. Its returned completion function runs in reverse startup order
after the final response or error. The exchange includes a route template,
context, status, duration, response bytes and attempts. The server reports
automatic writeback and recovered panics. Retain only detached values.
The request, exchange and pooled GBL context expire at completion.

## RocketMQ configuration

Import `github.com/gblgo/contrib/mq/rocketmq` to register `gbl.mq.rocketmq`.
Boot `v0.2.0` already supports this component path. The new import hint
helps diagnose an enabled component with a missing import. The published
Cloud Alibaba adapter still registers the original `gbl.cloud.rocketmq` path.

## Local development

Go tests are kept locally. The test commands below require those files.

Boot requires an explicit core version. For the shared source checkout, verify
that `go env GOWORK` points to the workspace file and run `go test ./...` and
`go vet ./...` in both modules. For a checkout of only the GBL repository,
create a development workspace in its root if one does not already exist.

```sh
go work init . ./boot
go work edit -replace=github.com/gblgo/gbl@v0.2.0=.
go test ./... ./boot/...
```

The version-specific mapping stays in the development workspace. It allows
Go to load matching local changes to the core and Boot. The core and Boot
are published as `v0.2.0` and `boot/v0.2.0`. For a new release, test an
independent consumer with `GOWORK=off`, a clean cache and a module
proxy containing the intended versions. Verify the build with `go version -m`.
