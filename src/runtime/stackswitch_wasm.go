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

import (
	"internal/abi"
	"internal/runtime/sys"
)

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
// with a return address other than runtime.goexit+PCQuantum or an active
// //go:wasmexport wrapper.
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

// wasmBadUnwind calls throw when a recovered panic's unwind reaches the
// continuation's root function (wasm_goentry).
func wasmBadUnwind() {
	throw("wasm: recovered panic unwound past its continuation")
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
// Every Go frame between the switch to g0 and the recovering frame has a live
// Wasm frame on the continuation that unwinds. Frames below a host call into
// Go are on an outer continuation: wasmPrepareUnwind leaves a recovery into
// one of them pending, and the unwinding starts on that continuation when the
// host returns (see wasmPendingAtImport). A goroutine's Wasm frames are
// otherwise only discarded when it pauses, at its entry function, which has
// no Go frames below it. So the unwinding always stops at the recovering
// frame; if it reached wasm_goentry, wasm_goentry would throw (wasmBadUnwind).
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

// Host levels and pending unwinds.
//
// Go runs //go:wasmimport functions (including gojs imports such as
// syscall/js.valueCall) on the calling goroutine's continuation, and the
// host may call back into Go before returning: a js.FuncOf callback
// (wasm_export_resume) or a //go:wasmexport function (wasm_export_call). Each
// such call runs a nested scheduler loop (wasm_host_loop) on a new host
// level, on top of the native frames of the host and of the continuation that
// called the import. A goroutine that called an import keeps running in
// callbacks on its own Go stack (above the import's frame in call order, at
// lower stack addresses), but on a separate continuation.
//
// When a panic in a callback is recovered by a frame below the import, that
// frame is on an outer continuation: no unwinding can reach it, because the
// host's frames are in between. Instead the recovery is left pending: the
// callback's continuation is abandoned (by throwing $exit to its host level's
// wasm_host_loop, which returns to the host as if the callback had
// returned), and when the host returns from the import into the outer
// continuation, the import wrapper sees the pending recovery
// (wasmUnwindPending) and unwinds from there, where the recovering frame is
// live.
//
// The pending action is recorded in the host level whose import the host
// returns to: unwind on the level that holds the recovering frame, and
// abandon the levels between it and the callback. A level the host enters
// later (it calls back into Go again before returning, for example from a
// JavaScript finally block) starts with no action, so its imports continue
// normally, and a recovery in it leaves the outer levels' actions alone,
// unless it unwinds past them too.
//
// The host sees an abandoned call return normally: a js.FuncOf callback
// returns undefined, and a //go:wasmexport function returns zero. JavaScript
// code may still call back into Go before returning to the import, even
// though the Go frames that registered the callback have run their deferred
// calls. The abandoned continuation is not reused, so each abandonment
// leaves one continuation behind.

// A wasmHostLevel records a host call into Go.
type wasmHostLevel struct {
	gp    guintptr // the goroutine running when the host called in
	spOff uintptr  // gp.stack.hi minus the SP the host expects back
	event bool     // a js.FuncOf callback, whose handleEvent pushed an event

	// action is what a pending recovery does when the host returns to
	// this level's import, which actionG called: wasmPendingUnwind to
	// unwind to the recovering frame, which runtime.recovery resumes at
	// pc, with SP at actionG.stack.hi-frameOff, or wasmPendingThrowExit
	// to abandon this level too. It is 0 if no recovery is pending here.
	action   int32
	actionG  guintptr
	pc       uintptr
	frameOff uintptr
}

// Kinds of host calls into Go, stored in wasmHostKind.
const (
	wasmHostStart    = 0 // the program's start
	wasmHostCallback = 1 // a js.FuncOf callback
	wasmHostExport   = 2 // a //go:wasmexport function
)

var (
	// wasmHostLevels[0:wasmHostDepth] is the stack of active host calls;
	// level 0 is the outermost active call (wasm_export_run,
	// _rt0_wasm_wasip1, an async wasm_export_resume, or a top-level
	// //go:wasmexport call).
	wasmHostLevels [wasmMaxHostLevels]wasmHostLevel

	// wasmHostKind is the kind of host call wasm_host_loop is entering. A
	// caller other than the program's start stores it before calling
	// wasm_host_loop, and wasmHostEnter resets it.
	wasmHostKind int32

	// wasmUnwindPending is the number of host levels with a pending
	// action. The import wrappers check it when the host returns.
	wasmUnwindPending int32

	// wasmUnwindAction tells the code that called wasmPrepareUnwind or
	// wasmPendingAtImport what to do, with SP set to wasmUnwindSP: return 1
	// to unwind to the recovering frame (wasmPendingUnwind), or throw
	// $exit (wasmPendingThrowExit), to abandon the callback's continuation
	// and return to the host. 0 means continue normally: no recovery is
	// pending at the import's level. Assembly reads wasmUnwindSP with an
	// I32Load, the low half on little-endian Wasm: linear memory addresses
	// fit in 32 bits.
	wasmUnwindAction int32
	wasmUnwindSP     uintptr
)

// Must match cmd/internal/obj/wasm/wasmobj.go and stackswitch_wasm.s.
const (
	wasmPendingUnwind    = 1
	wasmPendingThrowExit = 2
)

//go:wasmimport $root [thread-index]
func threadIndex() int32

// wasmHostEnter records a new host level. It is called by wasm_host_loop,
// with the SP at the host's call as its caller's SP.
//
//go:nosplit
func wasmHostEnter() {
	d := wasmHostDepth
	if d >= wasmMaxHostLevels {
		throw("wasm: host calls into Go nested too deeply")
	}
	gp := getg()
	l := &wasmHostLevels[d]
	if l.action != 0 {
		// A previous level d ended without returning to its import.
		wasmUnwindPending--
	}
	*l = wasmHostLevel{}
	l.gp.set(gp)
	if gp.stack.hi != 0 {
		l.spOff = gp.stack.hi - sys.GetCallerSP()
		if wasmHostKind == wasmHostExport {
			// The wrapper of a //go:wasmexport function pushed its
			// return address before calling wasm_export_call. The host
			// expects SP back above it, where the exported function's RET
			// would have left it.
			l.spOff -= 8
		}
	}
	l.event = wasmHostKind == wasmHostCallback
	wasmHostKind = wasmHostStart
	wasmHostDepth = d + 1
}

// wasmHostBoundary returns the SP at host level d's call into Go, if gp made
// it, or 0.
//
//go:nosplit
func wasmHostBoundary(gp *g, d int32) uintptr {
	l := &wasmHostLevels[d]
	if d == 0 || l.gp.ptr() != gp || l.spOff == 0 {
		return 0
	}
	return gp.stack.hi - l.spOff
}

// wasmSetPending records a pending action for when the host returns to host
// level d's import, which gp called.
func wasmSetPending(d int32, gp *g, action int32) {
	l := &wasmHostLevels[d]
	if l.action == 0 {
		wasmUnwindPending++
	}
	l.action = action
	l.actionG.set(gp)
}

// wasmAbandonLevel prepares to abandon the innermost host level, which gp
// entered and which ran a callback that a pending recovery unwinds: it pops
// the callback's event, and sets SP to the SP the host expects back.
//
//go:nosplit
func wasmAbandonLevel(gp *g) {
	d := wasmHostDepth - 1
	l := &wasmHostLevels[d]
	b := wasmHostBoundary(gp, d)
	if b == 0 {
		throw("wasm: cannot abandon a host call into Go made by another goroutine")
	}
	if l.event {
		wasmAbandonEvent(gp)
	}
	wasmUnwindSP = b
	wasmUnwindAction = wasmPendingThrowExit
}

// wasmPendingAtImport is called from the wrapper of a host import, when the
// host returns from it while a recovery is pending at some level. If one is
// pending at this import's level, it consumes it: it sets up the unwinding to
// the recovering frame, which is on this level's continuation, or abandons
// this level too. Otherwise the import continues normally.
//
// It must not be preempted while a recovery is pending, so it is nosplit.
//
//go:nosplit
func wasmPendingAtImport() {
	l := &wasmHostLevels[wasmHostDepth-1]
	action := l.action
	if action == 0 {
		wasmUnwindAction = 0
		return
	}
	// Consume the action first: a throw below prints through imports,
	// whose wrappers would see it again.
	l.action = 0
	wasmUnwindPending--
	gp := getg()
	if gp != l.actionG.ptr() {
		throw("wasm: another goroutine returned from a host call while a recovery across host calls was pending")
	}
	if action == wasmPendingThrowExit {
		wasmAbandonLevel(gp)
		return
	}
	wasmUnwindOff = uint32(l.frameOff)
	wasmUnwindTarget = l.pc
	wasmUnwindSP = gp.stack.hi - l.frameOff
	wasmUnwindAction = wasmPendingUnwind
}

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

// wasmPrepareUnwind sets wasmUnwindOff, wasmUnwindTarget, wasmUnwindSP, and
// wasmUnwindAction for an unwind that resumes gp at targetPC in its frame at
// targetSP after runtime.recovery.
//
// If the recovering frame is on an outer continuation, below a host call
// into Go, it leaves the recovery pending instead (see wasmHostLevel), and
// has RESUME_AFTER_G0 abandon the current continuation by throwing $exit.
// That requires gp to have entered every host level it abandons: if another
// goroutine entered one, the throw would return from that goroutine's host
// call, so it is a fatal error.
//
// It runs on g0's stack (see RESUME_AFTER_G0), called from assembly.
func wasmPrepareUnwind(gp *g, targetSP, targetPC uintptr) {
	// Find the level whose import's continuation holds the recovering
	// frame: walk down the levels while the frame is below gp's host call
	// into the level, which gp's continuation running on it made.
	d := wasmHostDepth - 1
	level := d
	for {
		k := level // gp's innermost host level at or below level
		for k > 0 && wasmHostLevels[k].gp.ptr() != gp {
			k--
		}
		if b := wasmHostBoundary(gp, k); b == 0 || targetSP <= b {
			break
		}
		if k != level {
			throw("wasm: cannot recover a panic across a host call while another goroutine's host call into Go is active")
		}
		level--
	}
	if level == d {
		wasmUnwindOff = uint32(gp.stack.hi - targetSP)
		wasmUnwindTarget = targetPC
		wasmUnwindAction = wasmPendingUnwind
		wasmUnwindSP = targetSP
		return
	}
	// The recovering frame is on an outer continuation: unwind to it when
	// the host returns to level's import, and abandon the levels in
	// between. This replaces any recovery pending at those levels, whose
	// frames this one unwinds.
	for k := level + 1; k < d; k++ {
		wasmSetPending(k, gp, wasmPendingThrowExit)
	}
	wasmSetPending(level, gp, wasmPendingUnwind)
	l := &wasmHostLevels[level]
	l.pc = targetPC
	l.frameOff = gp.stack.hi - targetSP
	wasmAbandonLevel(gp)
}
