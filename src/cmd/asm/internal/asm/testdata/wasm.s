// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

#include "../../../../../runtime/textflag.h"

// The encodings are checked in order (see checkWasmEncodings). This function
// is named runtime.notInitialized because cmd/internal/obj/wasm special-cases
// that name: no PC_B parameter, no locals, and no local SP prologue, so its
// body is exactly the instructions below.
TEXT runtime·notInitialized(SB), NOSPLIT, $0-0 // TEXT runtime.notInitialized(SB), NOSPLIT, $0-0
	TableGet $1                                       // 2501
	TableSet $1                                       // 2601
	TableGrow $1                                      // fc0f01
	TableSize $1                                      // fc1001
	RefNull                                           // d002
	RefIsNull                                         // d1
	RefFunc runtime·notInitialized(SB) // RefFunc runtime.notInitialized(SB) // d2
	ContNew                                           // e002
	Suspend $0                                        // e200
	Resume                                            // e30201000000
	Block                                             // 0240
	TryTable $1                                       // 1f4001000100
	Throw $1                                          // 0801
	End                                               // 0b
	End                                               // 0b
