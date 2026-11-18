// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

// Continuation table for WebAssembly stack switching (GOWASM=stackswitch).
//
// With stack switching, a g's WebAssembly execution stack is a continuation,
// a reference of type (ref null $cont). Reference values are opaque and
// cannot be stored in linear memory, so they cannot live in a g. Instead the
// linker declares a continuation table, wasm table wasmContTable, and every
// g owns one slot of it, recorded in g.wasmCont.index. A slot holds the g's
// suspended continuation, or null if it has none: the g has not started yet,
// or wasm_resume has taken the continuation out to resume it.
//
// When a goroutine exits, its frames are abandoned and its continuation
// stays suspended. It goes to a pool of continuations (wasmContFree), and
// the next goroutine that has none, on any g, takes it from there; it
// unwinds the dead frames to wasm_goentry, which starts the new goroutine
// on the same Wasm stack. So the number of continuations ever created stays
// close to the peak number of goroutines that have begun executing and not
// yet exited, not the number of g's, which can be far larger (a program may
// start many goroutines before any of them runs). That matters because each
// continuation holds an engine stack, which costs far more than a
// goroutine's starting Go stack, and engines can hold only so many.
// Wasmtime does not yet free the stack of a continuation that has returned.
// Continuations are never finished; like the g's, they live as long as the
// program.
//
// m0.g0 has no continuation: its code runs on the Wasm stack of the
// goroutine that switched to it. m0.g0 is allocated statically rather than by
// malg, so its index is 0 and slot 0 is unused. malg gives every other g a
// slot of its own, starting at 1, and adds a spare slot to wasmContFree.
// Pooling a dead g's continuation swaps the g's slot with a spare one, so a
// g keeps its slot only while it holds its continuation. Like the g's
// themselves, slots are never freed, so the table grows to twice the number
// of g's ever allocated.
//
// wasm runs a single thread, so the allocation state below needs no locking.

package runtime

import "internal/abi"

const (
	// wasmContTable is the index of the continuation table among the
	// module's wasm tables. It must match cmd/link/internal/wasm's
	// writeTableSec, which declares it with an initial size of
	// contTableInitialSize. Assembly refers to it as $const_wasmContTable.
	wasmContTable = 1

	// wasmYieldTag is the Wasm tag index for $yield, which Suspend and
	// Resume use to switch continuations. It must match
	// cmd/internal/obj/wasm.YieldTagIndex. Assembly refers to it as
	// $const_wasmYieldTag.
	wasmYieldTag = 0

	// wasmExitTag is the Wasm tag index for $exit, which Throw and TryTable
	// use to unwind to wasm_host_loop (or wasm_export_run during startup)
	// and return to the host. It must match cmd/internal/obj/wasm.ExitTagIndex.
	// Assembly refers to it as $const_wasmExitTag.
	wasmExitTag = 1
)

// wasmContPerG is the per-g state of WebAssembly stack switching.
type wasmContPerG struct {
	// index is the g's slot in the continuation table, assigned by malg.
	// It is 0, an unused slot, for m0.g0.
	index int32
}

var (
	// wasmContFree holds the slots that no g owns, one per g. The first
	// wasmContPooled hold the suspended continuations of dead goroutines
	// (the pool); the others are null. RESUME_AFTER_G0 pools a dead g's
	// continuation by swapping the g's slot with wasmContFree[wasmContPooled]
	// and incrementing wasmContPooled. wasm_resume, for a goroutine with a
	// null slot, decrements wasmContPooled and moves the continuation in
	// wasmContFree[wasmContPooled] into the goroutine's slot.
	wasmContFree   []int32
	wasmContPooled int32

	// wasmContCreated counts the continuations wasm_resume has created.
	wasmContCreated int32
)

var (
	wasmContLast     int32 // the highest slot assigned by wasmContAlloc so far
	wasmContSize     int32 // the continuation table's size, as last read or grown
	wasmContInitSize int32 // the table's size as the linker declared it
)

// wasmContAlloc gives gp, which malg just allocated, the next unused slot of
// the continuation table, and adds another to wasmContFree.
func wasmContAlloc(gp *g) {
	if wasmContSpare == 0 {
		// Reserve the host levels' spare slots before the first g's.
		wasmContSpare = wasmContLast + 1
		wasmContLast += wasmMaxHostLevels
	}
	gp.wasmCont.index = wasmContNext()
	wasmContFree = append(wasmContFree, wasmContNext())
}

// wasmContNext returns the next unused slot of the continuation table,
// growing the table if the slot does not fit.
func wasmContNext() int32 {
	slot := wasmContLast + 1
	if slot >= wasmContSize {
		wasmContGrow(slot)
	}
	wasmContLast = slot
	return slot
}

// wasmContGrow grows the continuation table so that it has slot n. It at
// least doubles the table and does not depend on the table's initial
// size, which the linker sets.
func wasmContGrow(n int32) {
	size := wasmContTableSize()
	if wasmContInitSize == 0 {
		wasmContInitSize = size
	}
	if n >= size {
		delta := max(size, n+1-size)
		if wasmContTableGrow(delta) < 0 {
			throw("runtime: cannot grow WebAssembly continuation table")
		}
		size += delta
	}
	wasmContSize = size
}

// Implemented in stackswitch_wasm.s.

// wasmContTableSize returns the size of the continuation table (table.size).
func wasmContTableSize() int32

// wasmContTableGrow appends delta null slots to the continuation table and
// returns its previous size, or -1 if it cannot grow (table.grow).
func wasmContTableGrow(delta int32) int32

// wasmFrameNeed returns how far above g.stackguard0 the SP of the function at
// pc must be for the function's stack check to pass: it passes if SP >
// stackguard0 + wasmFrameNeed(pc). That matches the prologue that
// cmd/internal/obj/wasm emits, which allocates the frame before the check
// and allows a frame of up to abi.StackSmall bytes below the guard.
// morestack uses it to return to the function only once the check passes.
func wasmFrameNeed(pc uintptr) uintptr {
	f := findfunc(pc)
	if !f.valid() {
		throw("wasm: morestack called from an unknown function")
	}
	// The frame is the function's only SP adjustment.
	frame := uintptr(funcMaxSPDelta(f))
	if frame <= abi.StackSmall {
		return 0
	}
	return frame - abi.StackSmall
}

// Host calls into Go.
//
// The host may call back into Go while Go runs a host import (a gojs import
// such as syscall/js.valueCall, or a //go:wasmimport function): a js.FuncOf
// callback (wasm_export_resume) or a //go:wasmexport function
// (wasm_export_call). Each such call runs a nested wasm_host_loop on a new
// host level, on top of the native frames of the host and of the
// continuation that called the import.

// wasmMaxHostLevels bounds the nesting of host calls into Go.
const wasmMaxHostLevels = 64

var (
	// wasmHostDepth is the number of host calls into Go in progress.
	wasmHostDepth int32

	// wasmContSpare is the first of wasmMaxHostLevels continuation table
	// slots that no g owns. wasm_host_loop keeps the continuation of a
	// synchronous callback at level d (d >= 1) in slot wasmContSpare+d
	// between callbacks, so that the next callback at that level reuses
	// it, and the slot of the g that called the host stays null while the
	// g runs.
	wasmContSpare int32
)

// wasmExportStop is the PC_F (function index) of the //go:wasmexport wrapper
// whose call wasm_export_call is running, or -1 if none (or if it just
// returned), and wasmExportSP is g.stack.hi minus the wrapper's SP at the
// call, which stays the same if the stack moves. wasm_goentry
// ends the export call when the exported function returns to that wrapper.
var (
	wasmExportStop int32 = -1
	wasmExportSP   int32
)

// Called from stackswitch_wasm.s.

// wasmBadReturn calls throw when a function returns normally to wasm_goentry
// with a return address other than runtime.goexit+PCQuantum, unless a
// recovered panic restarted the goroutine mid-function and the return
// address is a resume point after a call.
func wasmBadReturn() {
	throw("wasm: unexpected return to wasm_goentry")
}

// wasmBadEntry calls throw when wasm_goentry sees a zero g.sched.pc or a
// non-zero PC_B (not a function entry).
func wasmBadEntry() {
	throw("wasm: goroutine start PC is not a function entry")
}

// wasmBadG calls throw when wasm_goentry runs with g == g.m.g0, which has no
// continuation.
func wasmBadG() {
	throw("wasm: wasm_goentry running on g0")
}

// wasmHostBadReturn calls throw when a nested host call into Go ends on a
// goroutine other than the one the host called in on: that goroutine paused
// instead of the callback ending, for example because a //go:wasmexport
// function blocked with no event to wait for.
func wasmHostBadReturn() {
	throw("wasm: host call into Go ended on another goroutine")
}

// wasmBadHostCall calls throw when the host calls into Go while g is g0,
// for example from a host import called on the system stack. Go code
// called by the host runs on g, which g0 cannot be.
//
//go:nosplit
func wasmBadHostCall() {
	throw("wasm: host called into Go while running on g0")
}

// wasmBadPause calls throw when runtime.pause runs on g0. Under
// GOWASM=stackswitch, runtime.exit throws $exit instead of setting PAUSE,
// and runtime.pause runs only on non-g0 goroutines.
//
//go:nosplit
func wasmBadPause() {
	throw("wasm: pause called on g0")
}

// wasmHostTooDeep calls throw when host calls into Go nest more than
// wasmMaxHostLevels deep.
func wasmHostTooDeep() {
	throw("wasm: host calls into Go nested too deeply")
}

// wasmBadExportReturn calls throw when a //go:wasmexport function returns to
// the wrapper of the active export call at another SP: an outer export call
// returned before an inner one.
func wasmBadExportReturn() {
	throw("wasm: out-of-order //go:wasmexport return")
}

// wasmBadUnwindStop calls throw when a recovered panic's unwinding stops in
// a frame that doesn't resume at the PC runtime.recovery recorded
// (wasmUnwindTarget).
//
//go:nosplit
func wasmBadUnwindStop() {
	throw("wasm: recovered panic unwound to the wrong frame")
}

// wasmBadUnwindOff calls throw when wasmUnwindOff is non-zero while dead
// frames unwind after a goroutine switch (see RESUME_AFTER_G0).
//
//go:nosplit
func wasmBadUnwindOff() {
	throw("wasm: goroutine switch during a recovered panic's unwinding")
}

// wasmUnwindOff is non-zero while a recovered panic unwinds the Wasm frames
// above the recovering frame: it is the recovering frame's offset below the
// top of its goroutine's stack (g.stack.hi minus the frame's SP), which does
// not change if the stack moves. RESUME_AFTER_G0 sets it (wasmPrepareUnwind)
// and returns 1, as gogo does, and each frame above the recovering one
// returns 1 in turn. Functions calling runtime.deferreturn (and
// runtime.Goexit) record their own offset after the prologue, and their
// unwind handler compares the two when a call returns 1 (see
// cmd/internal/obj/wasm.appendUnwindHandler): the recovering frame clears
// wasmUnwindOff via wasm_unwind_stop and runs its exit sequence
// (deferreturn, or wasmGoexitResume for runtime.Goexit). Unwinding
// costs no stack walk, and returning 1 is what a goroutine switch did before
// GOWASM=stackswitch, so every call already checks for it.
//
// The recovering frame may have no live Wasm frame on the continuation that
// unwinds: JavaScript may have called back into Go above it, so that it is on
// an outer continuation, below the host's frames. The unwinding then reaches
// wasm_goentry, which clears wasmUnwindOff and restarts the goroutine at
// g.sched.pc, the recovering frame's deferreturn, as the port without stack
// switching does. As on that port, the interrupted JavaScript call, and the
// Wasm frames of the outer continuation from the recovering frame up to the
// import, stay live: if JavaScript returned into that call, Go frames that
// have already run would run again, on a Go stack that may have been reused.
//
// wasmUnwindOff is 0 at all other times. Unwinds that are not a recovery (of
// dead frames after a goroutine switch, see RESUME_AFTER_G0, or to pause to
// the host) rely on it: an unwind handler returns 1 unless its FRAMEOFF is
// wasmUnwindOff, so a frame whose FRAMEOFF matched would run its exit
// sequence instead.
//
// It is 32 bits, as FRAMEOFF is: linear memory addresses fit in 32 bits.
var wasmUnwindOff uint32

// wasmUnwindTarget is the PC that runtime.recovery resumes at. It is valid
// only while wasmUnwindOff is non-zero; wasm_unwind_stop masks off PC_B to
// check that unwinding stopped in the expected function.
var wasmUnwindTarget uintptr

// wasmGoexitResume continues runtime.Goexit after one of the deferred calls
// it runs recovered a panic. runtime.recovery leaves Goexit's _panic in
// getg()._panic, and resumes Goexit where its _panic.start returns, at the loop
// that runs the deferred calls. Under GOWASM=stackswitch, the unwind handler
// of Goexit calls wasmGoexitResume instead of re-entering Goexit's body (see
// cmd/internal/obj/wasm.appendUnwindHandler): it runs the rest of that loop
// (goexitRunDefers), which ends the goroutine. It never returns.
func wasmGoexitResume() {
	p := getg()._panic
	if p == nil || !p.goexit {
		throw("wasm: Goexit resumed without its panic")
	}
	goexitRunDefers(p)
}

// wasmPrepareUnwind sets wasmUnwindOff and wasmUnwindTarget for an unwinding
// that resumes gp at targetPC in its frame at targetSP, after
// runtime.recovery.
//
// It runs on g0's stack (see RESUME_AFTER_G0), called from assembly.
func wasmPrepareUnwind(gp *g, targetSP, targetPC uintptr) {
	wasmUnwindOff = uint32(gp.stack.hi - targetSP)
	wasmUnwindTarget = targetPC
}
