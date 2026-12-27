// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package requestscope

import (
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"testing"
)

func TestRestore(t *testing.T) {
	empty := Wrap(func() {
		if Current() != nil {
			t.Error("empty task inherited worker headers")
		}
	})
	outer := http.Header{"Id": {"outer"}}
	Run(outer, func() {
		empty()
		func() {
			defer func() {
				if recover() != "stop" {
					t.Error("panic not propagated")
				}
			}()
			Run(http.Header{"Id": {"inner"}}, func() {
				if Current().Get("Id") != "inner" {
					t.Error("missing nested binding")
				}
				panic("stop")
			})
		}()
		if Current().Get("Id") != "outer" {
			t.Error("outer binding not restored")
		}
	})
	if Current() != nil {
		t.Error("binding retained")
	}
}

func TestExitCleanup(t *testing.T) {
	done := make(chan struct{})
	var id uint64
	var s *shard
	go func() {
		defer close(done)
		s, id = current()
		Run(http.Header{"Id": {"exit"}}, runtime.Goexit)
	}()
	<-done
	s.RLock()
	defer s.RUnlock()
	if _, ok := s.active[id]; ok {
		t.Error("binding retained after Goexit")
	}
}

func TestConcurrentHandoff(t *testing.T) {
	const count = 128
	var jobs [count]func()
	var ready, parents, children sync.WaitGroup
	ready.Add(count)
	for i := range count {
		parents.Go(func() {
			want := strconv.Itoa(i)
			Run(http.Header{"Id": {want}}, func() {
				ready.Done()
				ready.Wait()
				runtime.Gosched()
				jobs[i] = Wrap(func() {
					if got := Current().Get("Id"); got != want {
						t.Errorf("got %q, want %q", got, want)
					}
				})
			})
		})
	}
	parents.Wait()
	for _, job := range jobs {
		children.Go(func() {
			job()
			if Current() != nil {
				t.Error("child retained headers")
			}
		})
	}
	children.Wait()
}

func TestReusedWorker(t *testing.T) {
	if Wrap(nil) != nil || WrapErr(nil) != nil {
		t.Fatal("nil tasks must stay nil")
	}
	failure := errors.New("task error")
	var jobs []func() error
	for _, id := range []string{"first", "", "second"} {
		var h http.Header
		if id != "" {
			h = http.Header{"Id": {id}}
		}
		Run(h, func() {
			jobs = append(jobs, WrapErr(func() error {
				if got := Current().Get("Id"); got != id {
					t.Errorf("got %q, want %q", got, id)
				}
				return failure
			}))
		})
	}
	// Every submitter has left its scope. A background task must also mask
	// an existing binding if the pool invokes the callback synchronously.
	Run(http.Header{"Id": {"worker"}}, func() {
		for _, job := range jobs {
			if job() != failure || Current().Get("Id") != "worker" {
				t.Fatal("task changed its result or leaked its binding")
			}
		}
	})
	if Current() != nil {
		t.Fatal("worker left headers behind")
	}
}

func BenchmarkRunCurrent(b *testing.B) {
	h := http.Header{"Id": {"1"}}
	Run(h, func() {})
	b.ReportAllocs()
	for b.Loop() {
		Run(h, func() { _ = Current() })
	}
}

func BenchmarkCloneRunCurrent(b *testing.B) {
	h := http.Header{
		"Accept": {"application/json"}, "User-Agent": {"example"},
		"X-Trace-Id": {"trace"}, "X-Tag": {"one", "two"},
	}
	b.ReportAllocs()
	for b.Loop() {
		Run(h.Clone(), func() { _ = Current() })
	}
}
