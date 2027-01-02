// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package requestscope

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"testing"
)

func TestWrappedTasksDetachRequest(t *testing.T) {
	type traceKey struct{}
	trace := context.WithValue(context.Background(), traceKey{}, "trace")
	live, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := Snapshot{Headers: http.Header{"Id": {"origin"}}, Trace: trace}
	want := errors.New("task result")
	var task func()
	var taskErr func() error
	check := func() {
		if Current().Get("Id") != "origin" || TraceContext() != trace || Context().Done() != nil {
			t.Error("task lost its captured metadata or inherited live cancellation")
		}
	}
	original.RunRequest(func() context.Context { return live }, func() {
		task = Wrap(check)
		taskErr = WrapErr(func() error { check(); return want })
	})
	cancel()
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			Run(http.Header{"Id": {"worker"}}, func() {
				task()
				if err := taskErr(); err != want {
					t.Error(err)
				}
				if Current().Get("Id") != "worker" || TraceContext() != nil {
					t.Error("worker scope not restored")
				}
			})
			if Current() != nil || TraceContext() != nil {
				t.Error("scope leaked")
			}
		})
	}
	workers.Wait()
	if Wrap(nil) != nil || WrapErr(nil) != nil {
		t.Error("wrapped a nil callback")
	}
}

func TestScopeIsolation(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			id := strconv.Itoa(i)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := Snapshot{Headers: http.Header{"Id": {id}}}
			for range 100 {
				h.RunRequest(func() context.Context { return ctx }, func() {
					runtime.Gosched()
					if Current().Get("Id") != id || Context() != ctx {
						t.Error("crossed requests")
						return
					}
					func() {
						defer func() {
							if recover() == nil {
								t.Error("panic not propagated")
							}
						}()
						Snapshot{}.Run(func() {
							if Current() != nil || Context() == ctx {
								t.Error("outer scope not masked")
							}
							panic("leave nested scope")
						})
					}()
					if Current().Get("Id") != id || Context() != ctx {
						t.Error("outer scope not restored")
					}
				})
				if Current() != nil || Context() == ctx {
					t.Error("stale scope")
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkScope(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Snapshot{}.RunRequest(func() context.Context { return ctx }, func() {
		for b.Loop() {
			if Context() != ctx {
				b.Fatal("wrong scope")
			}
		}
	})
}
