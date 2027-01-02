// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package boot

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/gblgo/gbl/boot/internal/snapshot"
)

func TestConfigurationLayers(t *testing.T) {
	files := fstest.MapFS{
		"application.yaml":     {Data: []byte("gbl:\n  server: {port: 8080, read-timeout: 3s}\n  business: {name: local, version: 1}\n")},
		"application-dev.yaml": {Data: []byte("gbl:\n  server: {port: 8181}\n  business: {name: dev}\n")},
	}
	in, err := load(files, []string{"GBL_PROFILES_ACTIVE=dev", "GBL_SERVER_READ_TIMEOUT=4s", "GBL_BUSINESS__VERSION=3"}, []string{"--gbl.server.port=0090", "--", "--gbl.server.port=0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parse(strings.NewReader("gbl:\n  server: {port: 8282}\n  business: {name: remote, version: 2}"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		overlay section
		name    string
	}{{doc, "remote"}, {nil, "dev"}} {
		cfg, err := in.resolve(tc.overlay)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := cfg.settings()
		if err != nil || settings.Port == nil || *settings.Port != "0090" || settings.ReadTimeout == nil || *settings.ReadTimeout != 4*time.Second {
			t.Fatalf("settings=%+v err=%v", settings, err)
		}
		var b struct {
			Name    string
			Version int
		}
		if err := (Config{root: cfg}).Bind("business", &b); err != nil || b.Name != tc.name || b.Version != 3 {
			t.Fatalf("business=%+v err=%v", b, err)
		}
	}
	for _, args := range [][]string{{"--gbl.profiles.active=../test"}, {"--gbl.server.port"}, {"--gbl.server..port=10"}} {
		if _, err := load(files, nil, args, nil); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

type reloadFeed struct {
	updates chan struct{}
	doc     string
	fail    bool
	closed  int
}

func (s *reloadFeed) Load(context.Context) ([]byte, error) {
	if s.fail {
		s.fail = false
		return nil, errors.New("temporary failure")
	}
	return []byte(s.doc), nil
}
func (s *reloadFeed) Changes() <-chan struct{} { return s.updates }
func (s *reloadFeed) Close() error             { s.closed++; return nil }

func TestRemoteReloadRetryAndRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &reloadFeed{doc: "gbl: {business: {count: 1}}", updates: make(chan struct{}, 1)}
		entries := map[string]definition{"provider.remote": {open: func(context.Context, Config) (Source, error) { return src, nil }}}
		in, err := load(fstest.MapFS{}, nil, []string{"--gbl.provider.remote.enabled=true"}, entries)
		if err != nil {
			t.Fatal(err)
		}
		var b coordinator
		cfg, err := b.configuration(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		var reg snapshot.Registry
		get := snapshot.Bind[int](&reg, "business.count", nil)
		if err := reg.Publish(Config{root: cfg}.Bind); err != nil {
			t.Fatal(err)
		}
		if err := b.remote.watch(in, &reg); err != nil {
			t.Fatal(err)
		}
		src.fail = true
		src.doc = "gbl: {business: {count: 2}}"
		src.updates <- struct{}{}
		synctest.Wait()
		if get() != 1 {
			t.Error("failed load changed published value")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if get() != 2 {
			t.Error("missing retry")
		}
		for _, bad := range []string{"", "gbl: {provider: false}", "gbl: {application: {name: override}}", "gbl: {business: {count: bad}}", "gbl: {server: {unknown: 1}}"} {
			src.doc = bad
			src.updates <- struct{}{}
			synctest.Wait()
			if get() != 2 {
				t.Errorf("invalid reload replaced snapshot %q", bad)
			}
		}
		if err := b.remote.close(); err != nil || src.closed != 1 {
			t.Fatalf("close: %d %v", src.closed, err)
		}
	})
}

func TestComponentOrderAndShutdown(t *testing.T) {
	entries := map[string]definition{"web": {dependencies: []string{"db"}}, "db": {}}
	enabled := map[string]bool{"web": true, "db": true}
	names, err := order(entries, enabled)
	if err != nil || !reflect.DeepEqual(names, []string{"db", "web"}) {
		t.Fatal(names, err)
	}
	entries["db"] = definition{dependencies: []string{"web"}}
	if _, err := order(entries, enabled); err == nil {
		t.Fatal("accepted dependency cycle")
	}
	var b coordinator
	var trace []string
	for _, name := range names {
		b.started = append(b.started, instance{name: name, Component: Component{
			Ready:    func(context.Context, net.Addr) error { trace = append(trace, name+" ready"); return nil },
			Check:    func(ctx context.Context) error { return ctx.Err() },
			Stopping: func(context.Context) error { trace = append(trace, name+" stop"); return nil },
			Close: func(context.Context) error {
				trace = append(trace, name+" close")
				if name == "web" {
					panic("close")
				}
				return nil
			},
		}})
	}
	b.health.start()
	if err := b.Ready(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if live, ready, err := b.health.status(t.Context()); err != nil || !live || !ready {
		t.Fatalf("ready: %v %v %v", live, ready, err)
	}
	if err := b.Stopping(t.Context()); err != nil {
		t.Fatal(err)
	}
	if live, ready, _ := b.health.status(t.Context()); !live || ready {
		t.Error("still ready while stopping")
	}
	if err := b.Close(t.Context()); err == nil {
		t.Error("missing close failure")
	}
	if live, ready, _ := b.health.status(t.Context()); live || ready {
		t.Error("closed service is live")
	}
	if got := strings.Join(trace, ","); got != "db ready,web ready,web stop,db stop,web close,db close" {
		t.Fatal(got)
	}
}
