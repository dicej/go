// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package wasm

import (
	"bytes"
	"internal/testenv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const wasmExportSrc = `package main

import "runtime"

func main() {}

//go:noinline
func grow(n int) int {
	var buf [256]byte
	if n == 0 {
		return int(buf[0])
	}
	return grow(n-1) + int(buf[1])
}

//go:wasmexport add
func add(a int32, b int64) int64 {
	ch := make(chan int64)
	go func() { ch <- b }()
	runtime.GC()
	grow(1000)
	return int64(a) + <-ch
}
`

// TestWasmExportStackSwitchWasmtime builds a wasip1 library with
// GOWASM=stackswitch and calls a //go:wasmexport function from wasmtime, if
// a version supporting stack switching is in $PATH. The function switches
// goroutines, runs the GC, and grows its stack, which it can do only in a
// continuation (wasm_export_call).
func TestWasmExportStackSwitchWasmtime(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	wasmtime, err := exec.LookPath("wasmtime")
	if err != nil {
		t.Skip("wasmtime not found in $PATH")
	}
	help, _ := testenv.Command(t, wasmtime, "run", "-W", "help").CombinedOutput()
	for _, p := range []string{"stack-switching", "function-references", "gc"} {
		if !bytes.Contains(help, []byte(" "+p+"[=y|n]")) {
			t.Skipf("%s does not support -W %s", wasmtime, p)
		}
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(wasmExportSrc), 0o666); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(dir, "lib.wasm")
	cmd := testenv.Command(t, testenv.GoToolPath(t), "build", "-buildmode=c-shared", "-o", lib, src)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOWASM=stackswitch")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	cmd = testenv.Command(t, wasmtime, "run",
		"-W", "max-wasm-stack=8388608",
		"-W", "stack-switching=y,function-references=y,gc=y",
		"--invoke", "add", lib, "1", "2")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("wasmtime: %v\nstdout: %s\nstderr: %s", err, out, stderr.Bytes())
	}
	if got := strings.TrimSpace(string(out)); got != "3" {
		t.Errorf("add(1, 2) = %q, want 3\nstderr: %s", got, stderr.Bytes())
	}
}
