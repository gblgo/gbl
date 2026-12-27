// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

func TestRegistrationGuards(t *testing.T) {
	var r registry
	entry := definition{configure: func(Config) (Component, error) { return Component{}, nil }}
	r.add("db", entry)
	check := func(name, reason string) {
		t.Helper()
		defer func() {
			if v := recover(); v == nil || !strings.Contains(fmt.Sprint(v), reason) {
				t.Fatalf("registration %s: %v", name, v)
			}
		}()
		r.add(name, entry)
	}
	check("db", "duplicate")
	r.freeze()
	check("other", "after startup")
}

func TestRollbackOrderAndHealth(t *testing.T) {
	for _, fail := range []string{"start", "ready", "check", "close", "none"} {
		t.Run(fail, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("application.yaml", []byte("gbl: {store: {enabled: true}, api: {enabled: true}}"), 0600); err != nil {
				t.Fatal(err)
			}
			var b coordinator
			ctx := t.Context()
			var log []string
			for _, name := range []string{"store", "api", "unused"} {
				var deps []string
				if name == "api" {
					deps = []string{"store"}
				}
				b.registry.add(name, definition{dependencies: deps, configure: func(Config) (Component, error) {
					if name == "unused" {
						t.Fatal("inactive component configured")
					}
					stage := func(s string) error {
						log = append(log, s+"."+name)
						if name == "api" && s == fail {
							if s == "close" {
								panic("cleanup failure")
							}
							return errors.New("injected failure")
						}
						return nil
					}
					return Component{
						Start:    func(context.Context) error { return stage("start") },
						Ready:    func(context.Context, net.Addr) error { return stage("ready") },
						Check:    func(context.Context) error { return stage("check") },
						Stopping: func(context.Context) error { return stage("stop") },
						Close:    func(context.Context) error { return stage("close") },
					}, nil
				}})
			}
			want := "start.store start.api"
			_, err := b.Prepare(ctx)
			if (err != nil) != (fail == "start") {
				t.Fatalf("prepare: %v", err)
			}
			if err == nil {
				if live, ready, _ := b.health.status(ctx); !live || ready {
					t.Fatal("unexpected initial health")
				}
				err = b.Ready(ctx, &net.TCPAddr{Port: 1428})
				if (err != nil) != (fail == "ready") {
					t.Fatalf("ready: %v", err)
				}
				want += " ready.store ready.api"
				if err == nil {
					live, ready, checkErr := b.health.status(ctx)
					if !live || ready != (fail != "check") || (checkErr != nil) != (fail == "check") {
						t.Fatalf("health: %v %v %v", live, ready, checkErr)
					}
					want += " check.store check.api"
				}
				for range 2 {
					if err := b.Stopping(ctx); err != nil {
						t.Fatal(err)
					}
				}
				want += " stop.api stop.store"
			}
			if err := b.Close(ctx); (err != nil) != (fail == "close") {
				t.Fatalf("close: %v", err)
			}
			if err := b.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if live, ready, _ := b.health.status(ctx); live || ready {
				t.Fatal("live after close")
			}
			if got := strings.Join(log, " "); got != want+" close.api close.store" {
				t.Fatal(got)
			}
		})
	}
}

func BenchmarkLocalConfiguration(b *testing.B) {
	files := fstest.MapFS{"application.yaml": {Data: []byte("gbl: {server: {port: 8080}, profiles: {active: dev}}")}, "application-dev.yaml": {Data: []byte("gbl: {server: {read-timeout: 5s}}")}}
	b.ReportAllocs()
	for b.Loop() {
		in, err := load(files, nil, nil, nil)
		if err != nil {
			b.Fatal(err)
		}
		cfg, err := in.resolve(nil)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := cfg.settings(); err != nil {
			b.Fatal(err)
		}
	}
}
