// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

package runtime_test

import (
	"bytes"
	itrace "internal/trace"
	"io"
	"iter"
	"runtime"
	"runtime/trace"
	"sync"
	"testing"
	"time"
)

// blockedSlots starts n goroutines that block until release is closed and
// returns their continuation table slots.
func blockedSlots(n int, release chan struct{}) []int32 {
	slots := make(chan int32)
	for range n {
		go func() {
			slots <- runtime.WasmContSlot()
			<-release
		}()
	}
	s := make([]int32, n)
	for i := range s {
		s[i] = <-slots
	}
	return s
}

// TestWasmContSlotsDistinct checks that live goroutines have distinct slots
// within the table, and that none uses slot 0 (m0.g0's unused zero index).
func TestWasmContSlotsDistinct(t *testing.T) {
	if got := runtime.WasmContSlotOfM0G0(); got != 0 {
		t.Errorf("m0.g0 has slot %d, want 0", got)
	}
	release := make(chan struct{})
	defer close(release)
	slots := append(blockedSlots(100, release), runtime.WasmContSlot())
	size := runtime.WasmContTableSize()
	seen := make(map[int32]bool)
	for _, s := range slots {
		if s == 0 || s >= size {
			t.Errorf("slot %d: want in [1, %d)", s, size)
		}
		if seen[s] {
			t.Errorf("slot %d assigned to two live goroutines", s)
		}
		seen[s] = true
	}
}

// TestWasmContTableGrows blocks more goroutines than the table's current
// size, so that malg must grow the table, and checks that every slot fits.
func TestWasmContTableGrows(t *testing.T) {
	initSize := runtime.WasmContTableSize()
	if want := runtime.WasmContTableInitialSize(); initSize != want {
		// An earlier test or run (-count) grew the table; growing it
		// again would need initSize more live goroutines.
		t.Skipf("table already grown from %d to %d", want, initSize)
	}
	n := int(initSize) + 10
	release := make(chan struct{})
	defer close(release)
	slots := blockedSlots(n, release)
	size := runtime.WasmContTableSize()
	if size <= initSize {
		t.Fatalf("table size %d did not grow past %d", size, initSize)
	}
	for _, s := range slots {
		if s >= size {
			t.Fatalf("slot %d does not fit in the table (size %d)", s, size)
		}
	}
}

// TestWasmContSlotReuse checks that goroutines reuse the slots of exited
// ones, through the g's on the free lists, so that churn does not grow the
// continuation table.
func TestWasmContSlotReuse(t *testing.T) {
	churn := func(n int) {
		done := make(chan struct{})
		for range n {
			go func() { done <- struct{}{} }()
			<-done
		}
	}
	churn(100) // fill the free lists
	size := runtime.WasmContTableSize()
	churn(10000)
	if got := runtime.WasmContTableSize(); got != size {
		t.Errorf("table grew from %d to %d slots while goroutines were reused", size, got)
	}
}

// TestWasmContReuseAfterExitAndPanic checks that a recycled g and its
// continuation work across normal return, runtime.Goexit, and panic/recover.
func TestWasmContReuseAfterExitAndPanic(t *testing.T) {
	done := make(chan int32, 1)
	for i := range 200 {
		go func(i int) {
			defer func() {
				if r := recover(); r != nil {
					done <- runtime.WasmContSlot()
				}
			}()
			switch i % 3 {
			case 0:
				done <- runtime.WasmContSlot()
			case 1:
				defer func() {
					done <- runtime.WasmContSlot()
				}()
				runtime.Goexit()
			case 2:
				panic("unwind")
			}
		}(i)
		if slot := <-done; slot <= 0 {
			t.Fatalf("iteration %d: invalid slot %d", i, slot)
		}
	}
}

// useStackKB uses about n KB of stack, so that the goroutine's stack grows
// beyond its starting size.
//
//go:noinline
func useStackKB(n int) int {
	var buf [1024]byte
	if n == 0 {
		return int(buf[0])
	}
	return useStackKB(n-1) + int(buf[n%len(buf)])
}

// TestWasmGoexitReuse checks that g's exiting by return, runtime.Goexit
// (including a deferred panic recovered during Goexit), or coroutine stop
// (iter.Pull) are reused without growing the continuation table.
func TestWasmGoexitReuse(t *testing.T) {
	seq := func(yield func(int) bool) {
		for i := 0; yield(i); i++ {
		}
	}
	done := make(chan int32, 1)
	round := func() {
		for i := range 4 {
			go func() {
				switch i {
				case 0:
				case 1:
					defer func() { recover() }()
					defer func() { panic("in Goexit") }()
					runtime.Goexit()
				case 2:
					runtime.Goexit()
				case 3:
					next, stop := iter.Pull(iter.Seq[int](seq))
					next()
					stop()
				}
			}()
			go func() { done <- runtime.WasmContSlot() }()
			if slot := <-done; slot <= 0 {
				t.Fatalf("invalid slot %d", slot)
			}
		}
	}
	for range 100 {
		round()
	}
	size := runtime.WasmContTableSize()
	for range 1000 {
		round()
	}
	if got := runtime.WasmContTableSize(); got != size {
		t.Errorf("table grew from %d to %d slots while goroutines were reused", size, got)
	}
}

// TestWasmLockedExit checks that a goroutine can exit after calling
// runtime.LockOSThread and that later goroutines still run. (On wasm,
// dolockOSThread is a no-op and gdestroy returns before
// gogo(&mp.g0.sched).)
func TestWasmLockedExit(t *testing.T) {
	done := make(chan bool)
	go func() {
		runtime.LockOSThread()
		done <- true
	}()
	<-done
	for range 100 {
		go func() { done <- true }()
		<-done
	}
}

// waitGoroutines yields until at most n goroutines exist, failing t if
// they don't exit within a minute.
func waitGoroutines(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for runtime.NumGoroutine() > n {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines still running, want at most %d", runtime.NumGoroutine(), n)
		}
		runtime.Gosched()
	}
}

// TestWasmStackGrowth checks that goroutines can grow their stacks many
// times over (morestack returns only once the stack check passes), across
// goroutine switches and garbage collections, which may shrink the stacks.
func TestWasmStackGrowth(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				useStackKB(16 * (i%4 + 1))
				runtime.Gosched()
			}
		}()
	}
	for range 10 {
		runtime.GC()
		runtime.Gosched()
	}
	wg.Wait()
}

// TestWasmTraceGoEnd checks that goroutines that exit by returning are traced
// as ending: they exit through runtime.goexit and goexit1, as on other
// architectures, so the trace stays valid.
func TestWasmTraceGoEnd(t *testing.T) {
	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		t.Fatal(err)
	}
	const n = 10
	base := runtime.NumGoroutine()
	done := make(chan bool)
	for range n {
		go func() { done <- true }()
	}
	for range n {
		<-done
	}
	waitGoroutines(t, base)
	trace.Stop()

	r, err := itrace.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	ended := 0
	for {
		ev, err := r.ReadEvent()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("invalid trace: %v", err)
		}
		if ev.Kind() != itrace.EventStateTransition {
			continue
		}
		st := ev.StateTransition()
		if st.Resource.Kind != itrace.ResourceGoroutine {
			continue
		}
		if from, to := st.Goroutine(); from != itrace.GoNotExist && to == itrace.GoNotExist {
			ended++
		}
	}
	if ended < n {
		t.Errorf("%d goroutines traced as ending, want at least %d", ended, n)
	}
}

// TestWasmContPool checks that goroutines that start without a continuation
// take a dead goroutine's continuation from the pool instead of creating
// one: when many goroutines are started before any of them runs, as
// internal/sync's TestConcurrentCache does, or when the goroutines that
// exited ran on other g's.
func TestWasmContPool(t *testing.T) {
	base := runtime.NumGoroutine()

	// Many goroutines started at once, which run one after another.
	created := runtime.WasmContCreated()
	const n = 20000
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go wg.Done()
	}
	wg.Wait()
	waitGoroutines(t, base)
	if d := runtime.WasmContCreated() - created; d > n/100 {
		t.Errorf("%d goroutines created %d continuations, want at most %d", n, d, n/100)
	}

	// Many goroutines blocked at once, then as many again, partly on other
	// g's.
	const m = 500
	release := make(chan struct{})
	blockedSlots(m, release)
	close(release)
	waitGoroutines(t, base)
	if p := runtime.WasmContPooled(); p < m*9/10 {
		t.Errorf("%d continuations in the pool after %d goroutines exited, want at least %d", p, m, m*9/10)
	}
	created = runtime.WasmContCreated()
	release = make(chan struct{})
	blockedSlots(m, release)
	close(release)
	waitGoroutines(t, base)
	if d := runtime.WasmContCreated() - created; d > m/10 {
		t.Errorf("%d goroutines created %d continuations with the pool full, want at most %d", m, d, m/10)
	}

	// The pooled continuations work across stack growth, panics,
	// runtime.Goexit and garbage collections, which free the Go stacks of
	// dead g's but not their continuations.
	runtime.GC()
	done := make(chan bool)
	for range 100 {
		go func() {
			useStackKB(16)
			done <- true
		}()
		<-done
	}
	TestWasmContReuseAfterExitAndPanic(t)
}

// TestWasmContChurn starts many goroutines with deep stacks, with garbage
// collections in between, which free the Go stacks of dead g's, so that
// pooled continuations are reused repeatedly by goroutines on fresh stacks.
func TestWasmContChurn(t *testing.T) {
	for range 20 {
		var wg sync.WaitGroup
		for range 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				useStackKB(32)
			}()
		}
		wg.Wait()
		runtime.GC()
	}
}
