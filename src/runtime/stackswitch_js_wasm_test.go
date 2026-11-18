// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

package runtime_test

import (
	"runtime"
	"syscall/js"
	"testing"
)

// wasmContInUse returns the number of continuations not in the pool, which
// includes any left behind by host calls into Go.
func wasmContInUse() int32 { return runtime.WasmContCreated() - runtime.WasmContPooled() }

// wasmCallJS calls f through JavaScript, so that f runs in a synchronous
// callback on a new host level.
func wasmCallJS(f func()) {
	cb := js.FuncOf(func(js.Value, []js.Value) any {
		f()
		return nil
	})
	defer cb.Release()
	js.Global().Get("Reflect").Call("apply", cb, js.Null(), js.Global().Get("Array").New())
}

// TestWasmCallbackContinuations checks that synchronous js.FuncOf callbacks
// reuse a continuation instead of leaving one behind each time.
func TestWasmCallbackContinuations(t *testing.T) {
	base := runtime.NumGoroutine()
	ch := make(chan int)
	wasmCallJS(func() {}) // create the level's spare continuation
	waitGoroutines(t, base)
	before := wasmContInUse()
	for i := range 200 {
		wasmCallJS(func() {})
		go func() { ch <- i }() // switch goroutines, suspending this one
		<-ch
	}
	waitGoroutines(t, base)
	if d := wasmContInUse() - before; d > 0 {
		t.Errorf("continuations in use grew by %d over 200 callbacks, want 0", d)
	}
}
