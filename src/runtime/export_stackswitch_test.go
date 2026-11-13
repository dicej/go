// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm && wasm.stackswitch

package runtime

// WasmContSlot returns the calling goroutine's continuation table slot.
func WasmContSlot() int32 { return getg().wasmCont.index }

// WasmContSlotOfM0G0 returns m0.g0's continuation table slot, which is
// unused: m0.g0 has no continuation.
func WasmContSlotOfM0G0() int32 { return m0.g0.wasmCont.index }

// WasmContTableSize returns the continuation table's size.
func WasmContTableSize() int32 { return wasmContTableSize() }

// WasmContTableInitialSize returns the continuation table's size as the
// linker declared it.
func WasmContTableInitialSize() int32 { return wasmContInitSize }

// WasmContPooled returns the number of continuations in the pool.
func WasmContPooled() int32 { return wasmContPooled }

// WasmContCreated returns the number of continuations created so far.
func WasmContCreated() int32 { return wasmContCreated }

// WasmUnwindOff returns the recovering frame's offset while a recovered
// panic unwinds, or 0.
func WasmUnwindOff() uint32 { return wasmUnwindOff }

// WasmUnwindPending returns the number of host levels with a pending
// recovery action.
func WasmUnwindPending() int32 { return wasmUnwindPending }

// WasmHostDepth returns the number of host calls into Go in progress.
func WasmHostDepth() int32 { return wasmHostDepth }
