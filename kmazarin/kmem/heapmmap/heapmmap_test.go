// Package heapmmap tests the mmap of the kernel's own Go runtime. It is its own
// package because kmem does not build for the host.
package heapmmap

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// mmapProgram drives the kernel's mmap the way the Go runtime grows its heap
// (sysReserveAligned, sysAlloc and persistentalloc in the runtime): an arena,
// some runtime tables, then the next arena at the address behind the first.
const mmapProgram = `package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"unsafe"
)

const (
	kmazarinHeapStart, kmazarinHeapEnd = 0xffff000100000000, 0xffff100000000000

	arena    = 64 << 20
	none     = 0    // PROT_NONE
	rw       = 3    // PROT_READ | PROT_WRITE
	private  = 0x22 // MAP_ANON | MAP_PRIVATE
	fixed    = private | 0x10
	enomem   = 12
)

func kmazarinUART(byte) {}

type area struct{ start, end uintptr }

var used []area

func take(what string, p unsafe.Pointer, n uintptr) uintptr {
	a := area{uintptr(p), uintptr(p) + n}
	for _, u := range used {
		if a.start < u.end && u.start < a.end {
			fmt.Printf("%s [%#x, %#x) overlaps [%#x, %#x), which is in use\n", what, a.start, a.end, u.start, u.end)
			os.Exit(1)
		}
	}
	used = append(used, a)
	return a.start
}

func main() {
	hint := uintptr(0)
	for i := range 20 {
		var v uintptr
		if hint != 0 {
			p, err := mmap(unsafe.Pointer(hint), arena, none, private, -1, 0)
			if err == 0 && uintptr(p) == hint {
				v = take(fmt.Sprint("arena ", i, " at the hint"), p, arena)
			}
		}
		if v == 0 {
			p, err := mmap(nil, 2*arena, none, private, -1, 0)
			if err != 0 {
				fmt.Println("reserving arena", i, "failed:", err)
				os.Exit(1)
			}
			v = take(fmt.Sprint("arena ", i), unsafe.Pointer((uintptr(p)+arena-1)&^(arena-1)), arena)
		}
		if p, err := mmap(unsafe.Pointer(v), arena, rw, fixed, -1, 0); err != 0 || uintptr(p) != v {
			fmt.Printf("mapping reserved arena %#x returned %#x, error %d\n", v, uintptr(p), err)
			os.Exit(1)
		}
		hint = v + arena
		for _, n := range []uintptr{32 << 20, 256 << 10} { // arena table, metadata
			p, err := mmap(nil, n, rw, private, -1, 0)
			if err != 0 {
				fmt.Println("allocating a table failed:", err)
				os.Exit(1)
			}
			take("table", p, n)
		}
	}
	// The runtime's first hints lie outside the kernel's heap.
	if _, err := mmap(unsafe.Pointer(uintptr(0xc000000000)), arena, none, private, -1, 0); err != enomem {
		fmt.Println("a hint outside the heap returned error", err)
		os.Exit(1)
	}
}
`

// TestRuntimeMmapReservationsAreFree runs the mmap of the kernel's own Go
// runtime (runtime-patches/cgo_mmap.go) as an ordinary program. No two
// reservations may share an address: the second heap arena used to lie over
// the runtime's arena table (MAZ-285).
func TestRuntimeMmapReservationsAreFree(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../../../runtime-patches/cgo_mmap.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// mmap and what it uses; the rest of the file needs the real runtime.
	// kmazarinUART is replaced by the program's own.
	want := []string{"_kmazarinPageSize", "kmazarinBumpPointer", "kmazarinBumpInitialized", "kmazarinMmapBumpCount", "mmap", "kmazarinPrintHex40"}
	source := bytes.NewBufferString(mmapProgram)
	found := 0
	for _, d := range file.Decls {
		name := ""
		switch d := d.(type) {
		case *ast.FuncDecl:
			name = d.Name.Name
		case *ast.GenDecl:
			if v, ok := d.Specs[0].(*ast.ValueSpec); ok {
				name = v.Names[0].Name
			}
		}
		if !slices.Contains(want, name) {
			continue
		}
		found++
		source.WriteString("\n")
		if err := printer.Fprint(source, fset, d); err != nil {
			t.Fatal(err)
		}
		source.WriteString("\n")
	}
	if found != len(want) {
		t.Fatalf("found %d of %v in cgo_mmap.go", found, want)
	}
	prog := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(prog, source.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	goTool := os.Getenv("GO")
	if goTool == "" {
		goTool = "go"
	}
	cmd := exec.Command(goTool, "run", prog)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
