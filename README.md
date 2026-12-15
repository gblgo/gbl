<h1 align="center">Grand Blue Lore</h1>

<p align="center">
    <img alt="Go Badge" src="https://img.shields.io/badge/Go-2b7d9c?logo=go&logoColor=fff&style=flat"/>
    <img alt="License Badge" src="https://img.shields.io/github/license/gblgo/gbl"/>
</p>
<p align="center">
    <img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/gblgo/gbl.svg">
    <img alt="GitHub forks" src="https://img.shields.io/github/forks/gblgo/gbl.svg">
    <img alt="GitHub watchers" src="https://img.shields.io/github/watchers/gblgo/gbl.svg">
</p>

> **Full documentation: <https://gblgo.pages.dev/>** — this README covers the essentials only.

---

## Quick start

Requires **Go 1.27+**.

```bash
mkdir hello-gbl && cd hello-gbl
go mod init hello-gbl
go get github.com/gblgo/gbl
```

`main.go`:

```go
package main

import "github.com/gblgo/gbl"

func main() {
    gbl.Get("/hello", func() string {
        return "hello, gbl"
    })

    gbl.Run() // listens on :9801 by default
}
```

```bash
go run .
# GET http://localhost:9801/hello -> hello, gbl
```

## Handlers and binding

A handler is a non-nil function with **at most one return value**. gbl fills its
parameters by type and name, then writes the return value as the response.

| Parameter | What gbl supplies |
|---|---|
| `*gbl.Context` | Request context and middleware helpers |
| `*http.Request` / `http.ResponseWriter` | Direct request and response control |
| `gbl.SSEWriter` | SSE stream on GET routes |
| Any other type | Business value bound from path, query, form or JSON |

```go
type User struct {
    Id   int
    Name string
}

// path parameter + query value
gbl.Get("/user/:id", func(id int, verbose bool) string {
    return fmt.Sprintf("user %d verbose=%v", id, verbose)
})

// JSON body in, JSON out
gbl.Post("/user", func(u User) *User {
    u.Name = strings.ToUpper(u.Name)
    return &u
})
```

Binding rules in short:

- A same-named **path parameter wins** over every other source.
- A non-empty JSON `Content-Type` reads the body; other content types read form
  and query values.
- Only `POST`, `PUT` and `PATCH` read request bodies.
- Struct fields match by JSON tag, or by field name with the first letter
  lowercased (`Name` becomes `name`).

Return values are serialized automatically: plain text for scalars, JSON for
composites, the message for `error`, an empty body when nothing is returned.

## Validation

Implement `Validate() error` on a bound type. It runs after binding and before
the handler; a non-nil error answers `400` with your message.

```go
func (u User) Validate() error {
    if u.Name == "" {
        return errors.New("name is required")
    }
    return nil
}
```

## Routes, groups and middleware

```go
gbl.Get("/items/:id", func(id int) string { return strconv.Itoa(id) })
gbl.Post("/items", func(item Item) Item { return item })
gbl.Delete("/items/:id", func(id int) { deleteItem(id) })

api := gbl.Group("/api")
api.Get("/ping", func() string { return "pong" })

gbl.Use(func(c *gbl.Context) {
    start := time.Now()
    c.Next()
    gbl.Info("request", "path", c.Path(),
        "status", c.StatusCode(), "cost", time.Since(start))
})
```

- Static routes take precedence over dynamic routes; overlapping dynamic patterns
  are rejected at startup.
- `c.Next()` runs the remaining chain; code after it runs while the chain unwinds.
- `AbortWithStatusString` / `AbortWithStatusJSON`, binding errors and validation
  errors stop downstream execution.

## Configuration

Every registration and configuration call must run **before `Run`**.
`SetConfig` replaces the whole configuration and may be called only once.

```go
gbl.SetConfig(&gbl.Config{
    Port:         "8080",
    WriteTimeout: 30 * time.Second,
})

gbl.Get("/ready", func() string { return "ok" })
gbl.Run() // handles SIGINT/SIGTERM and shuts down gracefully
```

## License

[MIT](./LICENSE) © lutme
