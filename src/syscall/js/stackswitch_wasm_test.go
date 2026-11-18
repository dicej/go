// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build js && wasm && wasm.stackswitch

package js_test

func init() {
	// TODO(#81963): remove once //go:wasmexport functions run in a
	// continuation. Until then, the goroutine switch in testExport traps
	// with "unhandled suspend".
	skipWasmExport = "//go:wasmexport functions can't switch goroutines yet under GOWASM=stackswitch"
}
