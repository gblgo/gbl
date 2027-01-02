// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gblgo/gbl/internal/lifecycle"
)

// engineLogs bridges Boot logger selection to the engine without exposing the engine to adapters.
type engineLogs struct{ e *engine }

// init binds the bridge before adapter packages register their loggers.
func init() { lifecycle.Logging = engineLogs{defaultEngine} }

// Custom reports whether the application has claimed the logger with SetLogger.
func (l engineLogs) Custom() bool { return l.e.loggerCustom.Load() }

// Buffer runs during serial adapter registration. Plain applications retain their
// original Logger and pay no buffering or dispatch cost.
func (l engineLogs) Buffer() {
	if l.Custom() {
		return
	}
	if _, ok := l.e.logger.(*startupLogger); !ok {
		l.e.logger = &startupLogger{fallback: l.e.logger}
	}
}

// Publish applies the core panic guard before handing buffered events to the selected logger.
func (l engineLogs) Publish(target lifecycle.Logger, close func(context.Context) error) {
	if b, ok := l.e.logger.(*startupLogger); ok {
		if target != nil {
			target = decorateLogger(target)
		}
		b.publish(target, close)
	}
}

// pendingLog keeps the original operation and a snapshot of its arguments until selection.
type pendingLog struct {
	write  func(Logger, string, ...any)
	msg    string
	fields []any
}

// sink wraps the logger interface so readers can load it with a single atomic operation.
type sink struct{ Logger }

// startupLogger keeps a stable forwarding pointer while Prepare runs. Concurrent
// producers cannot observe a partially replayed queue or a half-installed sink.
type startupLogger struct {
	fallback       Logger
	live           atomic.Pointer[sink]
	mu             sync.Mutex
	pending        []pendingLog
	bytes, dropped int
	close          func(context.Context) error
	once           sync.Once
}

// Info queues or forward an informational event.
func (b *startupLogger) Info(msg string, kv ...any) { b.emit(Logger.Info, msg, kv, false) }

// Warn queues or forward a warning.
func (b *startupLogger) Warn(msg string, kv ...any) { b.emit(Logger.Warn, msg, kv, false) }

// Error queues or forward an error, including startup failures.
func (b *startupLogger) Error(msg string, kv ...any) { b.emit(Logger.Error, msg, kv, false) }

// Print preserves preformatted output without adding replay metadata.
func (b *startupLogger) Print(msg string, kv ...any) { b.emit(Logger.Print, msg, kv, true) }

// emit snapshots mutable values while the caller owns them. Never hold the queue
// lock across application String methods.
func (b *startupLogger) emit(write func(Logger, string, ...any), msg string, kv []any, raw bool) {
	if s := b.live.Load(); s != nil {
		write(s.Logger, msg, kv...)
		return
	}
	const maxBytes = 1 << 20
	const maxRecords = 1024
	size := len(msg) + 32*len(kv)
	var fields []any
	if size <= maxBytes {
		fields = make([]any, 0, len(kv)+2)
		if !raw {
			fields = append(fields, "eventTime", time.Now().UTC().Format(time.RFC3339Nano))
		}
		for i, v := range kv {
			// Source acquisition may fail before configured redaction exists.
			// Never retain credentials in the fallback queue.
			if i%2 == 1 {
				if key, ok := kv[i-1].(string); ok && lifecycle.SensitiveField(key) {
					v = "[REDACTED]"
				}
			}
			switch x := v.(type) {
			case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, time.Duration:
				fields = append(fields, x)
			default:
				value := fmt.Sprint(x)
				size += len(value)
				if size <= maxBytes {
					var retained any = strings.Clone(value)
					// The SDK bridge uses a named string for its component.
					// Preserve that tag across replay without retaining the
					// caller's backing string or arbitrary objects.
					if typ := reflect.TypeOf(v); i == 1 && kv[0] == "component" &&
						typ.Kind() == reflect.String && typ.PkgPath() != "" {
						retained = reflect.ValueOf(retained).Convert(typ).Interface()
					}
					fields = append(fields, retained)
				}
			}
			if size > maxBytes {
				break
			}
		}
	}
	b.mu.Lock()
	if s := b.live.Load(); s != nil {
		b.mu.Unlock()
		write(s.Logger, msg, kv...)
		return
	}
	if len(b.pending) >= maxRecords || b.bytes+size > maxBytes {
		b.dropped++
	} else {
		b.bytes += size
		b.pending = append(b.pending, pendingLog{write, strings.Clone(msg), fields})
	}
	b.mu.Unlock()
}

// publish drains the queue before publishing the live sink so new events cannot overtake it.
func (b *startupLogger) publish(target Logger, close func(context.Context) error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.live.Load() != nil {
		return
	}
	if target == nil {
		target = b.fallback
	}
	b.close = close
	for _, line := range b.pending {
		line.write(target, line.msg, line.fields...)
	}
	if b.dropped != 0 {
		target.Warn("startup log buffer limit reached", "dropped", b.dropped)
	}
	b.pending = nil
	b.live.Store(&sink{target})
}

// finishLogging defers cleanup if Shutdown times out. In that case the retry that
// actually finishes the drain is responsible for releasing the last sink.
func (e *engine) finishLogging() {
	b, ok := e.logger.(*startupLogger)
	if !ok || e.runState.Load() != runStateStopped {
		return
	}
	b.publish(nil, nil)
	if e.life != nil && e.server != nil && !e.shutdownDone.Load() {
		return
	}
	b.once.Do(func() {
		if b.close != nil {
			if err := callLifecycle("logger close", func() error { return b.close(context.Background()) }); err != nil {
				_, _ = fmt.Fprintln(os.Stderr, err)
			}
		}
	})
}
