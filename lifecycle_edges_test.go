// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

func expectStartupFailure(t *testing.T, want string, start func()) {
	t.Helper()
	defer func() {
		if v := recover(); v == nil || !strings.Contains(fmt.Sprint(v), want) {
			t.Fatalf("wanted startup failure containing %q, got %v", want, v)
		}
	}()
	start()
}

func TestLifecycleServerOverrides(t *testing.T) {
	e := newEngine()
	defaults := *e.cfg
	port, zero := "0", time.Duration(0)
	e.prepareConfig(&lifecycle.Settings{Port: &port, ReadTimeout: &zero})
	defaults.Port, defaults.ReadTimeout = port, zero
	if *e.cfg != defaults {
		t.Fatalf("file overrides: %+v", e.cfg)
	}

	explicit := Config{Port: "9281"}
	e = newEngine()
	e.setConfig(&explicit)
	e.prepareConfig(&lifecycle.Settings{Port: &port, WriteTimeout: new(time.Second)})
	if *e.cfg != explicit {
		t.Fatalf("overrode explicit configuration: %+v", e.cfg)
	}
	for _, tc := range []struct {
		msg string
		s   lifecycle.Settings
	}{
		{"Port", lifecycle.Settings{Port: new("65536")}},
		{"CertFile", lifecycle.Settings{KeyFile: new("server.key")}},
		{"CertFile", lifecycle.Settings{CertFile: new("server.crt")}},
		{"WriteTimeout", lifecycle.Settings{WriteTimeout: new(-time.Second)}},
	} {
		expectStartupFailure(t, tc.msg, func() { newEngine().prepareConfig(&tc.s) })
	}
}

func TestLifecycleDrainsSSEBeforeClosingDependencies(t *testing.T) {
	e := newEngine()
	p := &testPublication{port: "0", ready: make(chan net.Addr, 1)}
	e.registerRoutes([]Route{{Method: "GET", Path: "/stream", ParamNames: []string{"stream"}, Handler: func(stream SSEWriter) {
		if err := stream.Send("open"); err != nil {
			t.Error(err)
			return
		}
		<-stream.Done()
		p.record("stream-ended")
	}}})
	done := make(chan struct{})
	go func() { defer close(done); e.runWithLifecycle(p) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var port int
	select {
	case addr := <-p.ready:
		port = addr.(*net.TCPAddr).Port
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer func() {
		if !e.shutdownDone.Load() {
			e.shutdownWithTimeout()
		}
	}()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/stream", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %s %v", resp.Status, resp.Header)
	}
	if err := e.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := fmt.Sprint(p.stages); got != "[prepare ready stop stream-ended close]" {
		t.Fatal(got)
	}
}

func TestRetryShutdownAfterBusyReady(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p := &lifecycleProbe{
		prepare: func(context.Context) (*lifecycle.Settings, error) { return &lifecycle.Settings{Port: new("0")}, nil },
		publish: func(ctx context.Context, _ net.Addr) error {
			close(entered)
			<-release
			return ctx.Err()
		},
	}
	e := newEngine()
	e.routesLoaded = true
	go func() { defer close(done); e.runWithLifecycle(p) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	err := e.shutdown(short)
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first shutdown: %v", err)
	}
	if err := e.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := fmt.Sprint(p.stages); got != "[prepare ready stop close]" {
		t.Fatal(got)
	}
}

type lifecycleProbe struct {
	testPublication
	prepare func(context.Context) (*lifecycle.Settings, error)
	publish func(context.Context, net.Addr) error
}

func (p *lifecycleProbe) Prepare(ctx context.Context) (*lifecycle.Settings, error) {
	p.record("prepare")
	return p.prepare(ctx)
}
func (p *lifecycleProbe) Ready(ctx context.Context, a net.Addr) error {
	p.record("ready")
	return p.publish(ctx, a)
}

func TestLifecycleCancelDuringPrepare(t *testing.T) {
	started := make(chan struct{})
	p := &lifecycleProbe{prepare: func(ctx context.Context) (*lifecycle.Settings, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	e := newEngine()
	e.routesLoaded = true
	done := make(chan struct{})
	go func() { defer close(done); e.runWithLifecycle(p) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := e.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := fmt.Sprint(p.stages); got != "[prepare close]" {
		t.Fatal(got)
	}
	expectStartupFailure(t, "Run called twice", func() { e.runWithLifecycle(p) })
}

func TestTLSReadyAndFailedPublication(t *testing.T) {
	// Use the loopback certificate shipped with Go's httptest.
	fixture := httptest.NewTLSServer(nil)
	pair := fixture.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	fixture.Close()
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	certFile := write("server.crt", "CERTIFICATE", pair.Certificate[0])
	keyFile := write("server.key", "PRIVATE KEY", key)
	e := newEngine()
	e.registerRoutes([]Route{{Method: "GET", Path: "/live", Handler: func() string { return "ok" }}})
	p := &lifecycleProbe{
		prepare: func(context.Context) (*lifecycle.Settings, error) {
			return &lifecycle.Settings{Port: new("0"), CertFile: &certFile, KeyFile: &keyFile}, nil
		},
		publish: func(ctx context.Context, a net.Addr) error {
			client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
			defer client.CloseIdleConnections()
			req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("https://127.0.0.1:%d/live", a.(*net.TCPAddr).Port), nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				return fmt.Errorf("unexpected status: %s", resp.Status)
			}
			return errors.New("partial publication")
		},
	}
	expectStartupFailure(t, "partial publication", func() { e.runWithLifecycle(p) })
	if got := fmt.Sprint(p.stages); got != "[prepare ready stop close]" {
		t.Fatal(got)
	}
}
