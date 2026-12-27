// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

type memorySource struct {
	data    string
	changes chan struct{}
	closed  int
}

type transientSource struct {
	memorySource
	attempts atomic.Int32
}

func (s *transientSource) Load(ctx context.Context) ([]byte, error) {
	if s.attempts.Add(1) == 1 {
		return nil, errors.New("temporary rate limit")
	}
	return s.memorySource.Load(ctx)
}

func TestReloadRetriesWithoutSecondEvent(t *testing.T) {
	var reg snapshot.Registry
	read := snapshot.Bind[int](&reg, "business.stock", nil)
	if err := reg.Publish(func(string, any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	s := &transientSource{memorySource: memorySource{changes: make(chan struct{}, 1), data: "gbl: {business: {stock: 88}}"}}
	r := remoteConfig{src: s}
	r.watch(&inputs{local: section{}}, &reg)
	defer r.close()
	s.changes <- struct{}{}
	deadline := time.Now().Add(3 * time.Second)
	for read() != 88 {
		if time.Now().After(deadline) {
			t.Fatal("rate limit lost the only notification")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := s.attempts.Load(); n != 2 {
		t.Fatalf("expected two reads, got %d", n)
	}
}

func (s *memorySource) Load(ctx context.Context) ([]byte, error) { return []byte(s.data), ctx.Err() }
func (s *memorySource) Changes() <-chan struct{}                 { return s.changes }
func (s *memorySource) Close() error                             { s.closed++; return nil }

func TestConfigurationOrder(t *testing.T) {
	files := fstest.MapFS{
		"application.yaml":     {Data: []byte("gbl: {profiles: {active: dev}, business: {a: 1, b: 1, c: 1, d: 1}, cloud: {nacos: {config: {enabled: true}}}}")},
		"application-dev.yaml": {Data: []byte("gbl: {business: {a: 2, b: 2}}")},
	}
	source := &memorySource{data: "gbl: {business: {a: 3, b: 3, c: 3, d: 3}}"}
	entries := map[string]definition{"cloud.nacos.config": {open: func(context.Context, Config) (Source, error) { return source, nil }}}
	in, err := load(files, []string{"GBL_BUSINESS_C=4", "GBL_BUSINESS_D=4"}, []string{"--gbl.business.d=5"}, entries)
	if err != nil {
		t.Fatal(err)
	}
	var b coordinator
	first, err := b.configuration(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	defer b.remote.close()
	check := func(s section, want [4]int) {
		t.Helper()
		var fields struct{ A, B, C, D int }
		if err := (Config{root: s}).Bind("business", &fields); err != nil {
			t.Fatal(err)
		}
		if got := [4]int{fields.A, fields.B, fields.C, fields.D}; got != want {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	check(first, [4]int{3, 3, 4, 5})
	source.data = "gbl: {business: {b: 9}}"
	next, err := b.remote.read(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	check(next, [4]int{2, 9, 4, 5})
	check(first, [4]int{3, 3, 4, 5})
	for _, bad := range []string{"", "gbl: [", "gbl: {business: 1, business: 2}", "gbl: {application: {name: other}}", "gbl: {profiles: {active: changed}}", "gbl: {cloud: null}", "gbl: {cloud: {nacos: {server-addr: other}}}", "gbl: {business: 1}\n---\ngbl: {business: 2}"} {
		source.data = bad
		if _, err := b.remote.read(t.Context(), in); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestAtomicReload(t *testing.T) {
	var reg snapshot.Registry
	count := snapshot.Bind[int](&reg, "business.count", nil)
	tags := snapshot.Bind[[]string](&reg, "business.tags", func(v []string) error {
		if len(v) == 0 {
			return errors.New("missing tags")
		}
		if v[0] == "panic" {
			panic("bad validator")
		}
		return nil
	})
	in := &inputs{local: section{}}
	r := remoteConfig{}
	load := func(data string) error {
		r.src = &memorySource{data: data}
		s, err := r.read(t.Context(), in)
		if err != nil {
			return err
		}
		return reg.Publish(Config{root: s}.Bind)
	}
	if err := load("gbl: {business: {count: 1, tags: [a]}}"); err != nil {
		t.Fatal(err)
	}
	tags()[0] = "mutated"
	for _, bad := range []string{"count: 5, tags: []", "count: 5, tags: [panic]", "count: invalid, tags: [b]"} {
		if err := load("gbl: {business: {" + bad + "}}"); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		if count() != 1 || tags()[0] != "a" {
			t.Fatal("published a partially validated update")
		}
	}
	var done sync.WaitGroup
	for range 5 {
		done.Go(func() {
			for range 120 {
				if count() < 1 || len(tags()) != 1 {
					t.Error("corrupt read")
				}
			}
		})
	}
	for i := 2; i <= 15; i++ {
		if err := load(fmt.Sprintf("gbl: {business: {count: %d, tags: [b]}}", i)); err != nil {
			t.Fatal(err)
		}
	}
	done.Wait()
	if count() != 15 || tags()[0] != "b" {
		t.Fatal("no recovery")
	}
}

func TestReloadValidatesRulesAndBindings(t *testing.T) {
	var reg snapshot.Registry
	count := snapshot.Bind[int](&reg, "business.count", func(n int) error {
		if n < 1 {
			return errors.New("invalid count")
		}
		return nil
	})
	s := new(memorySource)
	r := remoteConfig{src: s}
	in := &inputs{local: section{}}
	var active int
	adapter := instance{name: "limits", Component: Component{Reload: func(cfg Config) (func() error, error) {
		var rule struct{ QPS int }
		if err := cfg.Bind("", &rule); err != nil {
			return nil, err
		}
		if rule.QPS <= 0 {
			return nil, errors.New("invalid QPS")
		}
		return func() error {
			if rule.QPS > 100 {
				return errors.New("installation failed")
			}
			active = rule.QPS
			return nil
		}, nil
	}}}
	for _, v := range []struct{ value, limit, want int }{{1, 1, 1}, {0, 2, 1}, {3, 0, 1}, {4, 101, 1}, {5, 5, 5}} {
		s.data = fmt.Sprintf("gbl: {business: {count: %d}, limits: {qps: %d}}", v.value, v.limit)
		err := r.refresh(t.Context(), in, &reg, []instance{adapter})
		if (err == nil) != (v.want == v.value) || active != v.want || count() != v.want {
			t.Fatalf("refresh %v: %v, active=%d count=%d", v, err, active, count())
		}
	}
}

func TestRemoteLifecycle(t *testing.T) {
	for _, tc := range []struct {
		label, local, data, want string
		opened                   bool
	}{
		{"disabled", "false", "bad", "", false},
		{"start", "true", "gbl: {server: {port: 31001}}", "", true},
		{"invalid", "true", "invalid", "expected one", true},
		{"unknown", "true", "gbl: {cache: {redis: {enabled: true}}}", "github.com/gblgo/contrib/cache/redis", true},
		{"partial start", "true", "gbl: {other: {enabled: true}}", "start failed", true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("application.yaml", []byte("gbl: {cloud: {nacos: {config: {enabled: "+tc.local+"}}}}"), 0600); err != nil {
				t.Fatal(err)
			}
			var b coordinator
			s := &memorySource{data: tc.data, changes: make(chan struct{}, 1)}
			var opened, closed bool
			b.registry.add("cloud.nacos.config", definition{open: func(context.Context, Config) (Source, error) { opened = true; return s, nil }})
			b.registry.add("other", definition{configure: func(Config) (Component, error) {
				return Component{Start: func(context.Context) error { return errors.New("start failed") }, Close: func(context.Context) error {
					if s.closed != 0 {
						t.Error("source released before component")
					}
					closed = true
					return nil
				}}, nil
			}})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			settings, err := b.Prepare(ctx)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Prepare: %v", err)
			}
			if tc.label == "start" && (settings.Port == nil || *settings.Port != "31001") {
				t.Fatal("first remote config not applied")
			}
			for range 2 {
				if err := b.Close(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if opened != tc.opened || s.closed > 1 || (s.closed == 1) != opened || (tc.label == "partial start") != closed {
				t.Fatal("wrong lifecycle")
			}
		})
	}
}
