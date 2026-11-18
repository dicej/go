// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build wasm.stackswitch

package sync_test

func init() {
	// TODO(#81963): remove once dead goroutines' continuations are reused.
	// Until then, each of the test's goroutines gets a continuation of its
	// own, and the engines run out of memory.
	skipConcurrentCache = "each goroutine gets its own continuation under GOWASM=stackswitch"
}
