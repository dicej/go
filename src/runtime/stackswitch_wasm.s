// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

#include "go_asm.h"
#include "textflag.h"

// Accessors for the continuation table (see stackswitch_wasm.go). An I32Load
// with an FP operand pushes SP itself, but an I32Store does not: each result
// store takes its address from an explicit Get SP pushed beforehand.

// func wasmContTableSize() int32
TEXT ·wasmContTableSize(SB), NOSPLIT, $0-4
	Get SP
	TableSize $const_wasmContTable
	I32Store ret+0(FP)
	RET

// func wasmContTableGrow(delta int32) int32
TEXT ·wasmContTableGrow(SB), NOSPLIT, $0-12
	// The operand stack is shown after each instruction.
	Get SP				// SP: address of the result
	RefNull				// SP, null: value of the new slots
	I32Load delta+0(FP)		// SP, null, delta
	TableGrow $const_wasmContTable	// SP, previous size or -1
	I32Store ret+8(FP)
	RET

// wasm_scheduler_loop resumes goroutine continuations in a loop until
// PAUSE != 0 (checked after each resume), then clears PAUSE and returns
// (signature () -> ()). Callers enter with global g set to the non-g0
// goroutine to run next; g0 has no continuation (see stackswitch_wasm.go).
// When g0's code switches to another goroutine (gogo), the switching
// goroutine suspends and this loop resumes the goroutine now in g, so a
// handoff g1 -> g0 -> g2 is one suspend and one resume. Each $yield with
// PAUSE == 0 resumes the goroutine now in g; the yielded continuation is
// stored back into the slot of the goroutine just resumed.
TEXT wasm_scheduler_loop(SB), NOSPLIT, $0
loop:
	Loop
		// Push the slot twice: g may change before wasm_resume returns,
		// so the first copy stays on the stack for TableSet.
		I32Load (g_wasmCont+wasmContPerG_index)(g)
		I32Load (g_wasmCont+wasmContPerG_index)(g)
                Call wasm_resume(SB)
		TableSet $const_wasmContTable

		Get PAUSE
		I32Eqz
		BrIf loop
	End

	I32Const $0
	Set PAUSE

	Return

// FREE_SLOT pushes the address of wasmContFree[wasmContPooled].
#define FREE_SLOT \
	I32Const $runtime·wasmContFree(SB); \
	I32Load $0; \
	I32Const $runtime·wasmContPooled(SB); \
	I32Load $0; \
	I32Const $4; \
	I32Mul; \
	I32Add

// wasm_resume resumes the continuation in wasmContTable slot R0 (signature
// (slot i32) -> (ref null $cont)) and returns the continuation that
// suspends on $yield, which the caller stores back into the slot. If the
// slot is null, the goroutine has no continuation yet: wasm_resume takes
// one from the pool (see wasmContFree), or creates one that starts at
// wasm_goentry (ContNew) if the pool is empty. A pooled continuation is
// parked in RESUME_AFTER_G0 and unwinds to wasm_goentry. Otherwise
// wasm_resume clears the slot: resuming consumes the continuation, so the
// slot must not keep the reference. Either way, a slot is null while its
// goroutine runs.
//
// Resume has an (on $yield 0) handler, which branches to label 0, the
// function's block, so that the suspended continuation is the result.
TEXT wasm_resume(SB), NOSPLIT, $0
	// R1 (a ref null $cont local) = the continuation in slot R0.
	Get R0
        TableGet $const_wasmContTable
	Set R1
	Get R1
	RefIsNull
	If
		I32Const $runtime·wasmContPooled(SB)
		I32Load $0
		If
			// wasmContPooled--; R2 = wasmContFree[wasmContPooled].
			I32Const $runtime·wasmContPooled(SB)
			I32Const $runtime·wasmContPooled(SB)
			I32Load $0
			I32Const $1
			I32Sub
			I32Store $0
			FREE_SLOT
			I32Load $0
			Set R2

			// R1 = the continuation in slot R2, which becomes null.
			Get R2
                        TableGet $const_wasmContTable
			Set R1
			Get R2
			RefNull
			TableSet $const_wasmContTable
		Else
			FUNCINDEX $wasm_goentry(SB)//RefFunc wasm_goentry(SB)
                        I32Const $0//
                        THREADNEWINDIRECT//ContNew
                        RefI31
			Set R1
			I32Const $runtime·wasmContCreated(SB)
			I32Const $runtime·wasmContCreated(SB)
			I32Load $0
			I32Const $1
			I32Add
			I32Store $0
		End
	Else
		Get R0
		RefNull
		TableSet $const_wasmContTable
	End

        Get SCHEDULER//
        THREADINDEX//
        Set SCHEDULER//

        Get R1
        I31GetU
        THREADSUSPENDTHENRESUME//Resume
        Set SCHEDULER
        Get R1
        Return//

	// Continuations never return normally; they always suspend.
	//UNDEF

// wasm_goentry is the root function of every goroutine continuation
// (signature () -> ()). It never returns: a continuation is never finished.
//
// That goes against what Wasm stack switching expects: a continuation should
// eventually return, and an engine may not free one that stays suspended,
// even after the last reference to it is dropped. (Wasmtime 50 frees no
// continuation stacks at all; V8 collects an unreferenced suspended
// continuation.) Instead of finishing a dead goroutine's continuation, the
// runtime reuses it for a later goroutine, so the number of continuations is
// bounded without help from the engine. TODO(#81963): finish continuations
// once goroutine exit no longer unwinds by returning 1, for example by
// throwing out of gogo or with resume_throw.
//
// A Go PC holds the function index PC_F in bits 16..47 and the block index
// PC_B in the low 16 bits. On entry, and each time it restarts at entry,
// wasm_goentry expects:
//   - g set to the goroutine that owns this continuation (not g0),
//   - SP set to the stack pointer at which g.sched.pc runs (for a new
//     goroutine, runtime.goexit+PCQuantum is at 0(SP)),
//   - CTXT set to g.sched.ctxt, and
//   - g.sched.pc != 0 with PC_B == 0 (a function entry).
// It calls wasmBadG if g is g0 and wasmBadEntry if g.sched.pc is not a
// function entry.
//
// It calls the function at PC_F with CallIndirect $0 (type 0 is
// wasm.GoFuncTypeIndex). If the function returns normally (0) to
// the wrapper of the active //go:wasmexport call, the export call is done
// (see wasm_export_call). If it returns normally to
// runtime.goexit+PCQuantum, the goroutine is done: wasm_goentry calls
// runtime.goexit at its entry (PC_B 0), not at runtime.goexit+PCQuantum,
// which is past goexit's leading NOP, mid-function. goexit ends the
// goroutine as on other architectures, through goexit1 and mcall(goexit0),
// and abandons its frames there (see RESUME_AFTER_G0).
//
// If the function returns non-zero (an unwind), or after runtime.goexit
// returns, wasm_goentry suspends on $yield if PAUSE != 0. Then it restarts
// at g.sched.pc, at its entry: for a goroutine that reuses this
// continuation, or one that resumes from the host. Any other normal return
// calls wasmBadReturn. A recovered panic never unwinds to here: the unwind
// stops at the recovering frame (see RESUME_AFTER_G0), or the recovery waits
// for the host to return to the recovering frame's continuation (see
// wasmHostLevel). If a recovered panic's unwind reaches here, wasmBadUnwind
// aborts. Continuations never return normally: they suspend for reuse (see
// wasmContFree and wasmContSpare) or are abandoned via $exit.
TEXT wasm_goentry(SB), NOSPLIT, $0
entry:
	Loop
		// g0 has no continuation.
		Get g
		I64Load g_m(g)
		I32WrapI64
		I64Load $m_g0
		I64Eq
		If
			CALLNORESUME runtime·wasmBadG(SB)
		End

		// A goroutine starts (or resumes from the host) only at a function
		// entry: its PC_B is 0, and its PC is non-zero.
		I64Load g_sched+gobuf_pc(g)
		I64Eqz
		I64Load g_sched+gobuf_pc(g)
		I64Const $0xffff
		I64And
		I64Eqz
		I32Eqz
		I32Or
		If
			CALLNORESUME runtime·wasmBadEntry(SB)
		End

	done:
		Block
			// Push entry PC_B (0, checked above) and PC_F of g.sched.pc.
			I32Const $0 // PC_B
			I64Load g_sched+gobuf_pc(g)
			I64Const $16
			I64ShrU
			I32WrapI64 // PC_F

			// Type 0 is wasm.GoFuncTypeIndex, (PC_B i32) -> (i32).
			CallIndirect $0
			I32Eqz
			If
				// A normal return. RET added 8 to SP: the return PC is
				// at -8(SP).
				Get SP
				I32Const $8
				I32Sub
				I64Load $0
				Set R1//Set R0

				// If it returns to the wrapper of the active
				// //go:wasmexport call (wasm_export_call), the call is
				// complete: mark it done and suspend with PAUSE set, so
				// that the nested wasm_scheduler_loop returns to the
				// wrapper. The next resume restarts at g.sched.pc.
				Get R1//Get R0
				I64Const $16
				I64ShrU
				I32WrapI64 // PC_F
				I32Const $runtime·wasmExportStop(SB)
				I32Load $0
				I32Eq
				If
					// Export calls must return in LIFO order: the
					// wrapper's SP, as an offset below g.stack.hi (the
					// stack may have moved), identifies the call.
					I64Load (g_stack+stack_hi)(g)
					I32WrapI64
					Get SP
					I32Const $8
					I32Sub
					I32Sub
					I32Const $runtime·wasmExportSP(SB)
					I32Load $0
					I32Ne
					If
						CALLNORESUME runtime·wasmBadExportReturn(SB)
					End
					I32Const $runtime·wasmExportStop(SB)
					I32Const $-1
					I32Store $0
					I32Const $1
					Set PAUSE
                                        Get SCHEDULER//
                                        THREADSUSPENDTHENRESUME//Suspend $const_wasmYieldTag
					Br entry
				End

				// If the goroutine's function returned to
				// runtime.goexit+PCQuantum, the goroutine is done.
				Get R1//Get R0
				I64Const $runtime·goexit(SB)
				I64Const $1 // PCQuantum
				I64Add
				I64Eq
				BrIf done

				// Nothing else returns normally to here: a goroutine
				// only restarts at a function entry.
				CALLNORESUME runtime·wasmBadReturn(SB)
			End

			// A recovered panic must not unwind to the continuation's
			// root function (see wasmUnwindOff).
			I32Const $runtime·wasmUnwindOff(SB)
			I32Load $0
			If
				CALLNORESUME runtime·wasmBadUnwind(SB)
			End

			// On an unwind, PAUSE is set when pausing to the host.
			Get PAUSE
			If
				// Yield to wasm_scheduler_loop when pausing to the host.
                                Get SCHEDULER//
                                THREADSUSPENDTHENRESUME//Suspend $const_wasmYieldTag
			End

			// Otherwise another goroutine reuses this continuation.
			Br entry
		End

		// The goroutine is done. goexit returns 1 when this continuation
		// is reused for a new goroutine (which starts at entry) or when
		// the scheduler pauses to the host.
		I32Const $0 // entry PC_B
		Call runtime·goexit(SB)
		Drop
		Get PAUSE
		If
			Get SCHEDULER//
                        THREADSUSPENDTHENRESUME//Suspend $const_wasmYieldTag
		End
		Br entry
	End
	UNDEF

// wasm_unwind_stop is called by the unwind handler of the recovering frame,
// where a recovered panic's unwinding stops, with the PC the handler resumes
// the frame at in R0. It ends the unwinding (wasmUnwindOff), and checks that
// R0 is the PC runtime.recovery resumes at (wasmUnwindTarget), or throws.
// The handler then runs the function's exit sequence (see
// cmd/internal/obj/wasm.appendUnwindHandler).
TEXT wasm_unwind_stop(SB), NOSPLIT, $0
	I32Const $runtime·wasmUnwindOff(SB)
	I32Const $0
	I32Store $0

	I32Const $runtime·wasmUnwindTarget(SB)
	I64Load $0
	Get R0
	I64Ne
	If
		CALLNORESUME runtime·wasmBadUnwindStop(SB)
	End

	Return

// gogo switches execution from g0 to the goroutine described by buf.
// It runs on the Wasm stack of the goroutine that switched to g0 (see
// mcall). Returning 1 unwinds g0's frames back to that switch, where
// RESUME_AFTER_G0 continues in place, unwinds to wasm_goentry (a recovered
// panic or a reused continuation), or suspends so that wasm_scheduler_loop
// resumes g. At startup, it unwinds to rt0_go's caller instead, which enters
// the loop.
TEXT runtime·gogo(SB), NOSPLIT, $0-8
	MOVD buf+0(FP), R0
	MOVD gobuf_g(R0), R1
	MOVD 0(R1), R2	// make sure g != nil

	MOVD R1, g
	MOVD gobuf_sp(R0), SP
	MOVD gobuf_ctxt(R0), CTXT
	// Clear gobuf fields to avoid retaining pointers across GC.
	MOVD $0, gobuf_sp(R0)
	MOVD $0, gobuf_ctxt(R0)

	I32Const $1
	Return

// POOL_PUSH pools the continuation of gp, a dead g, which is about to
// suspend: it swaps gp's slot with wasmContFree[wasmContPooled] and
// increments wasmContPooled. wasm_scheduler_loop then stores the
// continuation in gp's old slot, now in the pool, and gp gets a null slot.
#define POOL_PUSH(gp) \
	Get gp; \
	I32WrapI64; \
	FREE_SLOT; \
	I32Load $0; \
	FREE_SLOT; \
	I32Load (g_wasmCont+wasmContPerG_index)(gp); \
	I32Store $0; \
	I32Store $(g_wasmCont+wasmContPerG_index); \
	I32Const $runtime·wasmContPooled(SB); \
	I32Const $runtime·wasmContPooled(SB); \
	I32Load $0; \
	I32Const $1; \
	I32Add; \
	I32Store $0

// RESUME_AFTER_G0 finishes a switch to g0 whose code ended in gogo, which
// unwound back here. owner is the g that this Wasm stack belongs to, and pc
// and goid are the PC it saved in owner.sched and its goid before switching.
//
// PAUSE cannot reach RESUME_AFTER_G0: runtime.exit throws $exit, and
// runtime.pause runs only on non-g0 goroutines. If PAUSE is set anyway, it
// throws via wasmBadPause. If gogo switched to another goroutine, it
// suspends this stack, which wasm_scheduler_loop stores in owner's slot; the
// loop then resumes g, and resumes this stack when owner runs again. If
// owner is dead, it first pools this stack (POOL_PUSH), so that any
// goroutine may reuse it. It pools it only if owner is still dead
// (goexit0's scheduling may already have reused owner for a new goroutine,
// which then resumes this stack itself) and the pool has room (it holds one
// continuation per g, and this stack then stays in owner's slot).
//
// A goroutine dies here, in mcall(goexit0) (from runtime.goexit or
// runtime.Goexit) or in mcall(coroswitch_m) (a coroutine's exit): as on
// other architectures, its frames are abandoned, not unwound. A goroutine
// that later reuses this stack, on owner or another g, resumes it with a new
// goid, and it returns 1 to unwind the dead frames to wasm_goentry, which
// starts the new goroutine at g.sched.pc, its entry. Nothing re-enters the
// dead frames: their unwind handlers return 1, since wasmUnwindOff is 0
// (wasmBadUnwindOff checks it).
//
// If owner.sched.pc changed (a recovered panic), gogo has already set SP to
// the recovering frame's SP. RESUME_AFTER_G0 saves SP, switches temporarily
// to g0's stack to call wasmPrepareUnwind, restores g, and sets SP to
// wasmUnwindSP. If the recovering frame is on this continuation,
// wasmUnwindSP is the recovering frame's SP and it returns 1 to unwind the
// frames above it (see wasmUnwindOff); callers' Wasm frames stay live. If
// the recovering frame is on an outer continuation, below a host call into
// Go, wasmUnwindSP is the host level's boundary SP and it throws the $exit
// tag instead, returning to the host with the recovery pending (see
// wasmHostLevel). Otherwise it falls through, and the caller continues where
// owner switched.
//
// owner is a *g held in a Wasm local across the call on g0 and across
// Suspend, where the garbage collector, which scans only linear memory,
// can't see it. That is safe because a g is never freed: allgs keeps every
// g reachable.
//
// After a recovered panic, it clobbers R7 and R8.
#define RESUME_AFTER_G0(owner, pc, goid) \
	Get PAUSE; \
	If; \
		CALLNORESUME runtime·wasmBadPause(SB); \
	End; \
	Get g; \
	Get owner; \
	I64Ne; \
	If; \
		I32Load g_atomicstatus(owner); \
		I32Const $const__Gdead; \
		I32Eq; \
		I32Const $runtime·wasmContPooled(SB); \
		I32Load $0; \
		I32Const $runtime·wasmContFree+8(SB); \
		I32Load $0; \
		I32LtU; \
		I32And; \
		If; \
			POOL_PUSH(owner); \
		End; \
                Get SCHEDULER; \
                THREADSUSPENDTHENRESUME; \
	End; \
	Get goid; \
	I64Load g_goid(g); \
	I64Ne; \
	If; \
		I32Const $runtime·wasmUnwindOff(SB); \
		I32Load $0; \
		If; \
			CALLNORESUME runtime·wasmBadUnwindOff(SB); \
		End; \
		I32Const $1; \
		Return; \
	End; \
	Get pc; \
	I64Load g_sched+gobuf_pc(g); \
	I64Ne; \
	If; \
		MOVD SP, R7; \
		MOVD g_m(g), R8; \
		MOVD m_g0(R8), R8; \
		I64Load (g_sched+gobuf_sp)(R8); \
		I64Const $24; \
		I64Sub; \
		I32WrapI64; \
		Set SP; \
		MOVD R8, g; \
		MOVD owner, 0(SP); \
		MOVD R7, 8(SP); \
		MOVD g_sched+gobuf_pc(owner), 16(SP); \
		CALLNORESUME runtime·wasmPrepareUnwind(SB); \
		MOVD owner, g; \
		I32Const $runtime·wasmUnwindSP(SB); \
		I32Load $0; \
		Set SP; \
		I32Const $runtime·wasmUnwindAction(SB); \
		I32Load $0; \
		I32Const $const_wasmPendingThrowExit; \
		I32Eq; \
		If; \
			Throw $const_wasmExitTag; \
		End; \
		I32Const $1; \
		Return; \
	End

// func mcall(fn func(*g))
// Switch to m.g0's stack, call fn(g).
// Fn must never return. It should gogo(&g.sched)
// to keep running g.
//
// fn runs on g0's Go stack but on this goroutine's Wasm stack; see
// RESUME_AFTER_G0.
TEXT runtime·mcall(SB), NOSPLIT, $0-8
	MOVD fn+0(FP), CTXT
	// R2 = m.g0
	MOVD g_m(g), R1
	MOVD m_g0(R1), R2

	// Save the caller's PC and SP in g.sched, keeping caller's PC in R0.
	MOVD 0(SP), R0
	MOVD R0, g_sched+gobuf_pc(g)        // caller's PC
	MOVD $fn+0(FP), g_sched+gobuf_sp(g) // caller's SP

	// Calling mcall from g0 is a fatal runtime error.
	Get g
	Get R2
	I64Eq
	If
		JMP runtime·badmcall(SB)
	End

	// R3 = the g this Wasm stack belongs to, R4 = its goroutine's goid.
	MOVD g, R3
	MOVD g_goid(g), R4

	// Switch SP to g0's stack and push a synthetic mstart return address
	// plus the gp argument for fn(gp).
	I64Load (g_sched+gobuf_sp)(R2)
	I64Const $16
	I64Sub
	I32WrapI64
	Set SP
	NOP	SP	// tell vet SP changed - stop checking offsets
	MOVD $runtime·mstart(SB), 0(SP)
	MOVD g, 8(SP)
	MOVD R2, g

	// Call fn. It returns 1 once gogo switches to the next goroutine.
	I32Const $0 // entry PC_B
	Get CTXT
	I32WrapI64
	I32Load $2 // PC_F
	CallIndirect $0
	I32Eqz
	If
		CALLNORESUME runtime·badmcall2(SB)
		CALLNORESUME runtime·abort(SB)
	End

	RESUME_AFTER_G0(R3, R0, R4)
	I32Const $0
	Return

// systemstack and morestack_noctxt are shared with the default port in
// asm_wasm.s. systemstack needs no change: fn never switches goroutines, so
// it runs on g0's Go stack but on this goroutine's Wasm stack.

// morestack is called from function f's prologue when more stack space is
// required.
//
// newstack runs on g0's Go stack but on this goroutine's Wasm stack; see
// RESUME_AFTER_G0. morestack returns 0 to f's prologue only once f's stack
// check would pass, so the prologue needs no loop to re-run the check. If
// newstack resumes f without growing its stack (it handled a preemption
// request instead), morestack runs again for f, as f's prologue would on
// other architectures (CALL morestack; JMP start).
TEXT runtime·morestack(SB), NOSPLIT, $0-0
again:
	Loop
		// R1 = g.m, R2 = m.g0
		MOVD g_m(g), R1
		MOVD m_g0(R1), R2

		// Save f's context in g.sched, keeping f's PC in R0.
		NOP	SP	// tell vet SP changed - stop checking offsets
		MOVD 0(SP), R0
		MOVD R0, g_sched+gobuf_pc(g)
		MOVD $8(SP), g_sched+gobuf_sp(g) // f's SP
		MOVD CTXT, g_sched+gobuf_ctxt(g)

		// Cannot grow scheduler stack (m.g0).
		Get g
		Get R2
		I64Eq
		If
			CALLNORESUME runtime·badmorestackg0(SB)
			CALLNORESUME runtime·abort(SB)
		End

		// Cannot grow signal stack (m.gsignal).
		Get g
		I64Load m_gsignal(R1)
		I64Eq
		If
			CALLNORESUME runtime·badmorestackgsignal(SB)
			CALLNORESUME runtime·abort(SB)
		End

		// Record f's caller in m.morebuf.
		MOVD 8(SP), m_morebuf+gobuf_pc(R1)
		MOVD $16(SP), m_morebuf+gobuf_sp(R1) // f's caller's SP
		MOVD g, m_morebuf+gobuf_g(R1)

		// R3 = the g this Wasm stack belongs to, R4 = its goroutine's goid.
		MOVD g, R3
		MOVD g_goid(g), R4

		// Switch SP to g0's stack and push a synthetic morestack return address.
		I64Load (g_sched+gobuf_sp)(R2)
		I64Const $8
		I64Sub
		I32WrapI64
		Set SP
		MOVD $runtime·morestack(SB), 0(SP)
		MOVD R2, g

		// R5 = how far above g.stackguard0 f's SP must be (wasmFrameNeed).
		Get SP
		I32Const $16
		I32Sub
		Set SP
		MOVD R0, 0(SP)
		CALLNORESUME runtime·wasmFrameNeed(SB)
		MOVD 8(SP), R5
		Get SP
		I32Const $16
		I32Add
		Set SP

		// Call newstack. It returns 1 once gogo switches to the next goroutine.
		I32Const $0 // entry PC_B
		Call runtime·newstack(SB)
		I32Eqz
		If
			CALLNORESUME runtime·abort(SB) // newstack must not return
		End

		RESUME_AFTER_G0(R3, R0, R4)

		// Return if f's stack check passes: SP > g.stackguard0 + R5.
		// Compare without adding to stackguard0, which may be
		// stackPreempt, near the top of the address space.
		Get SP
		I64ExtendI32U
		I64Load g_stackguard0(g)
		I64GtU
		Get SP
		I64ExtendI32U
		I64Load g_stackguard0(g)
		I64Sub
		Get R5
		I64GtU
		I32And
		If
			I32Const $0
			Return
		End

		// Run morestack again for f: restore f's return address below its SP.
		Get SP
		I32Const $8
		I32Sub
		Set SP
		MOVD R0, 0(SP)
		Br again
	End
	UNDEF

// SPARE_SLOT pushes the slot of host level d's spare continuation, where d
// is the i64 in reg (see wasmContSpare).
#define SPARE_SLOT(reg) \
	I32Const $runtime·wasmContSpare(SB); \
	I32Load $0; \
	Get reg; \
	I32WrapI64; \
	I32Add

// wasm_host_loop runs wasm_scheduler_loop for a call from the host, on a new
// host level d (see wasmHostLevel and wasmContSpare), whose kind its caller
// has stored in wasmHostKind. Level 0 is the program's start, or a js event
// after Go returned to the event loop. It returns to the host when the loop
// returns, when runtime.exit throws $exit at level 0, or when a pending
// recovery abandons the level's continuation (which also throws $exit with
// wasmUnwindAction == wasmPendingThrowExit). PAUSE is clear on return. When
// nested (d >= 1) and runtime.exit threw $exit, it cleans up the level and
// rethrows $exit so the outermost loop catches it and stops the program
// instead of returning into outer Go frames (unless a JS try/catch such as
// syscall/js.valueCall intercepts the WebAssembly.Exception).
//
// At a level d >= 1, the host called back into Go synchronously, while g
// runs on an outer continuation, so g's slot is null. The nested loop runs g
// on a continuation of its own, which it leaves parked in g's slot when the
// callback ends (an export's return, or a js.FuncOf callback's pause), and
// which restarts at g.sched.pc when resumed. wasm_host_loop moves it into
// level d's spare slot then, and back into g's slot for the next callback
// at that level. So g's slot is null again while g runs, and synchronous
// callbacks reuse one continuation per level instead of leaving one behind
// each.
TEXT wasm_host_loop(SB), NOSPLIT, $0
	CALLNORESUME runtime·wasmHostEnter(SB)

	// R1 = d, the new level.
	I32Const $runtime·wasmHostDepth(SB)
	I32Load $0
	I32Const $1
	I32Sub
	I64ExtendI32U
	Set R1

	// R0 = g's slot.
	I32Load (g_wasmCont+wasmContPerG_index)(g)
	I64ExtendI32U
	Set R0

	Get R1
	I64Eqz
	I32Eqz
	If
		// table[g's slot] = table[spare]; table[spare] = null.
		Get R0
		I32WrapI64
		SPARE_SLOT(R1)
		TableGet $const_wasmContTable
		TableSet $const_wasmContTable
		SPARE_SLOT(R1)
		RefNull
		TableSet $const_wasmContTable
	End

	// R2 stays 1 if $exit is caught, 0 on normal return.
	I32Const $1
	Set R2
	Block
		TryTable $const_wasmExitTag // catch $exit, branching to the end of Block
			Call wasm_scheduler_loop(SB)
			I32Const $0
			Set R2
		End
	End
	I32Const $0
	Set PAUSE

	// A nested loop returns when the callback ends, on the g that the host
	// called in on, whose continuation is then in its slot (R0). If another
	// goroutine paused instead (its slot differs: a live g keeps its slot),
	// R0's continuation is parked in the middle of the callback: it must
	// not become the level's spare one. After $exit, which any goroutine
	// may throw, the level ends anyway.
	Get R1
	I64Eqz
	I32Eqz
	I32Load (g_wasmCont+wasmContPerG_index)(g)
	Get R0
	I32WrapI64
	I32Ne
	I32And
	Get R2
	I32Eqz
	I32And
	If
		CALLNORESUME runtime·wasmHostBadReturn(SB)
	End

	Get R1
	I64Eqz
	I32Eqz
	If
		// table[spare] = table[g's slot]; table[g's slot] = null. After
		// an exit or an abandonment, the callback's continuation may be
		// gone (null).
		SPARE_SLOT(R1)
		Get R0
		I32WrapI64
		TableGet $const_wasmContTable
		TableSet $const_wasmContTable
		Get R0
		I32WrapI64
		RefNull
		TableSet $const_wasmContTable
	End

	// wasmHostDepth = d.
	I32Const $runtime·wasmHostDepth(SB)
	Get R1
	I32WrapI64
	I32Store $0

	// If $exit was caught, check whether a pending recovery abandoned this
	// level (wasmUnwindAction == wasmPendingThrowExit): clear it and return
	// to the host. Otherwise runtime.exit threw $exit; if nested (d >= 1),
	// rethrow it so the outermost loop catches it and stops the program.
	Get R2
	If
		I32Const $runtime·wasmUnwindAction(SB)
		I32Load $0
		I32Const $const_wasmPendingThrowExit
		I32Eq
		If
			I32Const $runtime·wasmUnwindAction(SB)
			I32Const $0
			I32Store $0
		Else
			Get R1
			I64Eqz
			I32Eqz
			If
				Throw $const_wasmExitTag
			End
		End
	End
	Return

// wasm_export_call runs the Go function at pc (R0) for the wrapper of a
// //go:wasmexport function, generated by cmd/internal/obj/wasm. The wrapper
// has stored the function's arguments and its own return address at SP, as
// for a call.
//
// The Go function may switch goroutines (suspending the Wasm stack), so it
// cannot run on the host's stack. It runs in a continuation via g's slot
// under a nested wasm_host_loop, as wasm_export_resume runs
// runtime.handleEvent: if the host called in while g is running, g's slot
// is null, and the level's spare continuation, a pooled one, or a new one
// runs it (see wasm_resume). wasm_goentry ends the nested loop when the
// function returns to the wrapper: it checks that the wrapper's PC_F and SP
// (as an offset below g.stack.hi) match wasmExportStop and wasmExportSP,
// sets wasmExportStop to -1, and suspends with PAUSE set. Nested export
// calls save and restore both, and must return in LIFO order. An export call
// that ends without returning to the wrapper (a top-level exit, or on js the
// scheduler pausing because every goroutine is blocked) traps: it has no
// result to return. A nested exit rethrows $exit past wasm_export_call to
// the outermost host loop. A pending recovery that abandons the export's
// level returns to the host instead.
//
// Overwriting g.sched.pc is safe: g is running (the host called in during
// one of its calls to the host) or parked by a PAUSE suspend in
// wasm_goentry, which restarts at g.sched.pc anyway.
TEXT wasm_export_call(SB), NOSPLIT, $0
	// Calling into Go while g is g0 would clobber g0's sched.pc.
	Get g
	I64Load g_m(g)
	I32WrapI64
	I64Load $m_g0
	I64Eq
	If
		CALLNORESUME runtime·wasmBadHostCall(SB)
	End

	// R1, R2 = the previous wasmExportStop and wasmExportSP.
	I32Const $runtime·wasmExportStop(SB)
	I32Load $0
	Set R1
	I32Const $runtime·wasmExportSP(SB)
	I32Load $0
	Set R2

	// wasmExportStop = PC_F of the wrapper, from the return address at
	// 0(SP); wasmExportSP = g.stack.hi - SP.
	I32Const $runtime·wasmExportStop(SB)
	Get SP
	I32Load $2
	I32Store $0
	I32Const $runtime·wasmExportSP(SB)
	I64Load (g_stack+stack_hi)(g)
	I32WrapI64
	Get SP
	I32Sub
	I32Store $0

	MOVD R0, g_sched+gobuf_pc(g)
	I32Const $runtime·wasmHostKind(SB)
	I32Const $const_wasmHostExport
	I32Store $0
	Call wasm_host_loop(SB)

	// wasm_goentry sets wasmExportStop to -1 when the function returns.
	// Otherwise the call ended without a result. The program may have
	// exited, so trap rather than call throw, unless a pending recovery
	// abandoned this level (see wasmHostLevel): then return to the host as
	// if the function had returned.
	I32Const $runtime·wasmExportStop(SB)
	I32Load $0
	I32Const $-1
	I32Ne
	I32Const $runtime·wasmUnwindPending(SB)
	I32Load $0
	I32Eqz
	I32And
	If
		UNDEF
	End

	I32Const $runtime·wasmExportStop(SB)
	Get R1
	I32Store $0
	I32Const $runtime·wasmExportSP(SB)
	Get R2
	I32Store $0
	Return

// params:
// R0: old pointer
// R1: old size
// R2: alignment
// R3: new size
//
// locals:
// R4: cabi realloc offset
// R5: new offset
TEXT cabi_realloc(SB), NOSPLIT, $0
        I32Const $runtime·cabiReallocOffset(SB)
        I32Load $0
        Set R4

        // Align offset
        Get R2
        I32Const 1
        I32Sub
        Set R2
        Get R2
        Get R4
        I32Add
        Get R2
        I32Const -1
        I32Xor
        I32And
        Set R4

        // Compute new offset
        Get R4
        Get R3
        I32Add
        Set R5

        // Check that new offset is in bounds
        Get R5
        I32Const $runtime·cabiReallocStart(SB)
        I32Load $0
        I32Const $const_cabiReallocLength
        I32Add
        I32GtU
        If
                UNDEF
        End

        // Store new offset
        I32Const $runtime·cabiReallocOffset(SB)
        Get R5
        I32Store $0

        Get R4
        Return
