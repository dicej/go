// Copyright 2018 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

#include "go_asm.h"
#include "textflag.h"

// _rt0_wasm_js is not used itself. It only exists to mark the exported functions as alive.
TEXT _rt0_wasm_js(SB),NOSPLIT,$0
	I64Const $wasm_export_run(SB)
	Drop
	I64Const $wasm_export_resume(SB)
	Drop
	I64Const $wasm_export_getsp(SB)
	Drop

#ifdef GOWASM_stackswitch
// wasm_export_run gets called from JavaScript. It initializes the Go runtime and executes Go code until it needs
// to wait for an event. It does NOT follow the Go ABI. It has two WebAssembly parameters:
// R0: argc (i32)
// R1: argv (i32)
TEXT wasm_export_run(SB),NOSPLIT,$0
	MOVD $runtime·wasmStack+(m0Stack__size-16)(SB), SP

	Get SP
	Get R0 // argc
	I64ExtendI32U
	I64Store $0

	Get SP
	Get R1 // argv
	I64ExtendI32U
	I64Store $8

	Block
		TryTable $const_wasmExitTag // catch $exit during startup (rt0_go)
			I32Const $0 // entry PC_B
			Call runtime·rt0_go(SB)
			Drop
			Call wasm_host_loop(SB) // wasmHostKind is wasmHostStart
		End
	End

	Return

// wasm_export_resume gets called from JavaScript. It resumes the execution of Go code until it needs to wait for
// an event.
//
// It runs handleEvent on g, from g's slot, under wasm_host_loop. If g
// paused, its continuation is parked in wasm_goentry, which restarts at
// g.sched.pc. If JavaScript called back into Go synchronously while g
// runs, g's slot is null, and the callback runs in the level's spare
// continuation, a pooled one, or a new one (see wasm_host_loop).
// Overwriting g.sched.pc is safe in both cases: nothing still needs the PC
// it held. (It would not be safe for a goroutine parked in mcall or
// morestack: RESUME_AFTER_G0 would take the change for a recovered panic.)
TEXT wasm_export_resume(SB),NOSPLIT,$0
	// Calling into Go while g is g0 would clobber g0's sched.pc.
	Get g
	I64Load g_m(g)
	I32WrapI64
	I64Load $m_g0
	I64Eq
	If
		CALLNORESUME runtime·wasmBadHostCall(SB)
	End

	MOVD $runtime·handleEvent(SB), g_sched+gobuf_pc(g)
	I32Const $runtime·wasmHostKind(SB)
	I32Const $const_wasmHostCallback
	I32Store $0
	Call wasm_host_loop(SB)

	Return
#else
// wasm_export_run gets called from JavaScript. It initializes the Go runtime and executes Go code until it needs
// to wait for an event. It does NOT follow the Go ABI. It has two WebAssembly parameters:
// R0: argc (i32)
// R1: argv (i32)
TEXT wasm_export_run(SB),NOSPLIT,$0
	MOVD $runtime·wasmStack+(m0Stack__size-16)(SB), SP

	Get SP
	Get R0 // argc
	I64ExtendI32U
	I64Store $0

	Get SP
	Get R1 // argv
	I64ExtendI32U
	I64Store $8

	I32Const $0 // entry PC_B
	Call runtime·rt0_go(SB)
	Drop
	Call wasm_pc_f_loop(SB)

	Return

// wasm_export_resume gets called from JavaScript. It resumes the execution of Go code until it needs to wait for
// an event.
TEXT wasm_export_resume(SB),NOSPLIT,$0
	I32Const $0
	Call runtime·handleEvent(SB)
	Drop
	Call wasm_pc_f_loop(SB)

	Return
#endif

// wasm_export_getsp gets called from JavaScript to retrieve the SP.
TEXT wasm_export_getsp(SB),NOSPLIT,$0
	Get SP
	Return

#ifdef GOWASM_stackswitch
// runtime·exit returns to the host under GOWASM=stackswitch by calling
// runtime.wasmExit and throwing $exit (caught by wasm_host_loop or
// wasm_export_run) instead of returning 1 (RETUNWIND) through every frame.
TEXT runtime·exit(SB), NOSPLIT, $0-4
	I32Const $0
	Call runtime·wasmExit(SB)
	Throw $const_wasmExitTag
#else
TEXT runtime·exit(SB), NOSPLIT, $0-4
	I32Const $0
	Call runtime·wasmExit(SB)
	I32Const $1
	Set PAUSE
	RETUNWIND
#endif
