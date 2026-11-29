// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"fmt"
	"testing"
	"time"
)

func configTestPanicValue(fn func()) (recovered any) {
	defer func() { recovered = recover() }()
	fn()
	return nil
}

type configTestLockCheckingLogger struct {
	*logTestCaptureLogger
	t *testing.T
	e *engine
}

func (l *configTestLockCheckingLogger) Error(msg string, kv ...any) {
	if !l.e.assemblyMu.TryLock() {
		l.t.Error("SetConfig failure ran while assemblyMu was held")
	} else {
		l.e.assemblyMu.Unlock()
	}
	l.logTestCaptureLogger.Error(msg, kv...)
}

func TestConfigDefaultsAndIndependentCopies(t *testing.T) {
	want := Config{
		Port:              "9801",
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
		useTLS:            false,
	}
	first := defaultConfig()
	second := defaultConfig()
	if first == nil || second == nil {
		t.Fatal("defaultConfig returned nil")
	}
	if *first != want || *second != want {
		t.Fatalf("defaultConfig() = %#v and %#v, want %#v", first, second, want)
	}
	if first == second {
		t.Fatal("defaultConfig calls share the same Config pointer")
	}
	first.Port = "changed"
	first.ReadTimeout = time.Nanosecond
	if *second != want {
		t.Fatalf("mutating one default changed another: %#v", second)
	}
}

func TestEngineSetConfigReplacesAndCopies(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	original := e.cfg
	originalValue := *original
	input := Config{
		Port:              "8080",
		CertFile:          "server.crt",
		KeyFile:           "server.key",
		ReadTimeout:       2 * time.Second,
		ReadHeaderTimeout: 0,
		WriteTimeout:      0,
		IdleTimeout:       0,
		useTLS:            false,
	}

	e.setConfig(&input)

	want := Config{
		Port:              "8080",
		CertFile:          "server.crt",
		KeyFile:           "server.key",
		ReadTimeout:       2 * time.Second,
		ReadHeaderTimeout: 0,
		WriteTimeout:      0,
		IdleTimeout:       0,
		useTLS:            true,
	}
	if e.cfg == original || e.cfg == &input {
		t.Fatal("SetConfig did not publish a private Config copy")
	}
	if *e.cfg != want {
		t.Fatalf("SetConfig snapshot = %#v, want %#v", e.cfg, want)
	}
	if *original != originalValue {
		t.Fatalf("SetConfig mutated the previous snapshot: %#v", original)
	}
	if input.useTLS {
		t.Fatal("SetConfig mutated the caller's derived useTLS field")
	}
	input.Port = "mutated-after-return"
	input.CertFile = "mutated.crt"
	input.ReadTimeout = time.Hour
	if *e.cfg != want {
		t.Fatalf("caller mutation changed the published snapshot: %#v", e.cfg)
	}
}

func TestEngineSetConfigDerivesTLS(t *testing.T) {
	tests := []struct {
		name       string
		input      Config
		wantUseTLS bool
	}{
		{
			name:       "empty paths ignore caller useTLS",
			input:      Config{Port: "8080", useTLS: true},
			wantUseTLS: false,
		},
		{
			name:       "paired paths enable TLS",
			input:      Config{Port: "8443", CertFile: "cert.pem", KeyFile: "key.pem", useTLS: false},
			wantUseTLS: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			e.setConfig(&tt.input)
			if e.cfg.useTLS != tt.wantUseTLS {
				t.Fatalf("useTLS = %t, want %t", e.cfg.useTLS, tt.wantUseTLS)
			}
		})
	}
}

func TestEngineSetConfigAllowsZeroTimeouts(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	input := Config{Port: "9090"}

	e.setConfig(&input)

	want := Config{Port: "9090"}
	if *e.cfg != want {
		t.Fatalf("zero-timeout Config = %#v, want %#v", e.cfg, want)
	}
}

func TestEngineSetConfigRejectsInvalidWithoutPublishing(t *testing.T) {
	tests := []struct {
		name   string
		input  *Config
		reason string
	}{
		{name: "nil config", reason: "gbl: SetConfig requires a non-nil Config"},
		{name: "empty port", input: &Config{}, reason: "gbl: SetConfig requires a non-empty Port"},
		{name: "negative read timeout", input: &Config{Port: "8080", ReadTimeout: -time.Nanosecond}, reason: "gbl: SetConfig ReadTimeout must not be negative"},
		{name: "negative read header timeout", input: &Config{Port: "8080", ReadHeaderTimeout: -time.Nanosecond}, reason: "gbl: SetConfig ReadHeaderTimeout must not be negative"},
		{name: "negative write timeout", input: &Config{Port: "8080", WriteTimeout: -time.Nanosecond}, reason: "gbl: SetConfig WriteTimeout must not be negative"},
		{name: "negative idle timeout", input: &Config{Port: "8080", IdleTimeout: -time.Nanosecond}, reason: "gbl: SetConfig IdleTimeout must not be negative"},
		{name: "certificate only", input: &Config{Port: "8443", CertFile: "cert.pem"}, reason: "gbl: CertFile and KeyFile must both be set or both be empty"},
		{name: "key only", input: &Config{Port: "8443", KeyFile: "key.pem"}, reason: "gbl: CertFile and KeyFile must both be set or both be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEngine()
			t.Cleanup(e.cancelStreams)
			capture := &logTestCaptureLogger{}
			logTestStoreLogger(e, &configTestLockCheckingLogger{logTestCaptureLogger: capture, t: t, e: e})
			before := e.cfg
			beforeValue := *before

			recovered := configTestPanicValue(func() { e.setConfig(tt.input) })
			if recovered != tt.reason {
				t.Fatalf("invalid SetConfig panic = %#v, want %q", recovered, tt.reason)
			}
			if !e.configSet.Load() {
				t.Fatal("invalid first SetConfig did not claim the single-use slot")
			}
			if e.cfg != before || *e.cfg != beforeValue {
				t.Fatalf("invalid SetConfig published a partial snapshot: %#v", e.cfg)
			}
			if len(capture.records) != 1 {
				t.Fatalf("invalid SetConfig logged %d records, want 1", len(capture.records))
			}
			record := capture.records[0]
			if record.level != "ERROR" || record.msg != "startup aborted" || len(record.kv) != 2 || record.kv[0] != "reason" || record.kv[1] != tt.reason {
				t.Fatalf("invalid SetConfig log record = %#v", record)
			}

			recovered = configTestPanicValue(func() { e.setConfig(&Config{Port: "9090"}) })
			if recovered != "gbl.SetConfig may only be called once" {
				t.Fatalf("valid SetConfig after invalid call panic = %#v", recovered)
			}
			if e.cfg != before || *e.cfg != beforeValue {
				t.Fatalf("rejected second SetConfig changed the snapshot: %#v", e.cfg)
			}
			if len(capture.records) != 2 {
				t.Fatalf("second SetConfig logged %d total records, want 2", len(capture.records))
			}
		})
	}
}

func TestEngineSetConfigClaimsSlotConcurrently(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logTestStoreLogger(e, testDiscardLogger{})
	type result struct {
		port      string
		recovered any
	}
	const callers = 16
	start := make(chan struct{})
	results := make(chan result, callers)
	for i := range callers {
		go func() {
			port := fmt.Sprintf("%d", 10000+i)
			<-start
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				e.setConfig(&Config{Port: port})
			}()
			results <- result{port: port, recovered: recovered}
		}()
	}
	close(start)

	winners := 0
	for range callers {
		select {
		case got := <-results:
			if got.recovered == nil {
				winners++
				if e.cfg.Port != got.port {
					t.Fatalf("winning SetConfig port = %q, want %q", e.cfg.Port, got.port)
				}
				continue
			}
			if got.recovered != "gbl.SetConfig may only be called once" {
				t.Fatalf("concurrent SetConfig panic = %#v", got.recovered)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent SetConfig calls did not finish")
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent SetConfig winners = %d, want 1", winners)
	}
	if !e.configSet.Load() {
		t.Fatal("concurrent SetConfig calls did not retain the claimed slot")
	}
}

func TestEngineSetConfigChecksFreezeBeforeClaim(t *testing.T) {
	e := newEngine()
	t.Cleanup(e.cancelStreams)
	logTestStoreLogger(e, testDiscardLogger{})
	e.runState.Store(runStateStarting)

	recovered := configTestPanicValue(func() { e.setConfig(nil) })
	const frozen = "gbl.SetConfig must be called before Run; the engine is read-only while serving"
	if recovered != frozen {
		t.Fatalf("frozen SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.configSet.Load() {
		t.Fatal("frozen SetConfig claimed the configuration slot")
	}

	e.runState.Store(runStateIdle)
	e.setConfig(&Config{Port: "8080"})
	before := e.cfg
	e.runState.Store(runStateRunning)
	recovered = configTestPanicValue(func() { e.setConfig(&Config{Port: "9090"}) })
	if recovered != frozen {
		t.Fatalf("second frozen SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.cfg != before || e.cfg.Port != "8080" {
		t.Fatalf("frozen SetConfig changed the configuration: %#v", e.cfg)
	}
}

func TestSetConfigUsesDefaultEngine(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	input := Config{Port: "7070", ReadHeaderTimeout: 3 * time.Second}

	SetConfig(&input)

	if e.cfg.Port != "7070" || e.cfg.ReadHeaderTimeout != 3*time.Second {
		t.Fatalf("SetConfig did not replace the default engine configuration: %#v", e.cfg)
	}
	if e.cfg.ReadTimeout != 0 || e.cfg.WriteTimeout != 0 || e.cfg.IdleTimeout != 0 {
		t.Fatalf("SetConfig retained untouched defaults instead of replacing the full snapshot: %#v", e.cfg)
	}
	if defaultEngine != e {
		t.Fatal("SetConfig did not use the default engine")
	}
}

func TestSetConfigIsFrozenAfterRunClaim(t *testing.T) {
	e := publicTestUseDefaultEngine(t)
	logTestStoreLogger(e, testDiscardLogger{})
	e.runState.Store(runStateRunning)
	before := e.cfg

	recovered := configTestPanicValue(func() { SetConfig(nil) })
	const frozen = "gbl.SetConfig must be called before Run; the engine is read-only while serving"
	if recovered != frozen {
		t.Fatalf("SetConfig panic = %#v, want %q", recovered, frozen)
	}
	if e.cfg != before {
		t.Fatal("rejected SetConfig changed the frozen configuration")
	}
	if e.configSet.Load() {
		t.Fatal("frozen SetConfig claimed the configuration slot")
	}
}
