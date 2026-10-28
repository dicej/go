// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

package runtime_test

import (
	"runtime"
	"testing"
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
