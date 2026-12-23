package mazdl

import (
	"debug/elf"
	"unsafe"
)

// readInitArray returns the plugin's DT_INIT_ARRAY entries as absolute
// addresses. mazlink emits one: the addmoduledata wrapper, which
// registers the plugin's moduledata with the host runtime.
//
// The entries are read from the mapped image, after applyRelative, not
// from the file. Each slot holds a plugin-local address in the file and
// mazlink emits an R_*_RELATIVE relocation for it (the R_ADDR case of
// adddynrel in mazlink-patches/cmd/link/internal/{arm64,amd64}/asm.go),
// so in memory it is already the address to call. Earlier code read the
// file bytes and guessed from the value's size whether to add the load
// base.
//
// The plugin is mapped so that file address v is at relocBase+v, and
// its image covers file addresses loLoad to hiLoad. An entry that does
// not point into the image means the table was not relocated; calling
// it would jump to a wild address, so it is an error.
func readInitArray(filename string, f *elf.File, relocBase, loLoad, hiLoad uintptr) ([]uintptr, error) {
	addrs, err := f.DynValue(elf.DT_INIT_ARRAY)
	if err != nil {
		return nil, errorf("Open", filename, "", "DT_INIT_ARRAY: %v", err)
	}
	sizes, err := f.DynValue(elf.DT_INIT_ARRAYSZ)
	if err != nil {
		return nil, errorf("Open", filename, "", "DT_INIT_ARRAYSZ: %v", err)
	}
	if len(addrs) != 1 || len(sizes) != 1 {
		return nil, errorf("Open", filename, "", "want one DT_INIT_ARRAY and one DT_INIT_ARRAYSZ, got %d and %d; a Go plugin registers its moduledata through the init array", len(addrs), len(sizes))
	}
	start, size := uintptr(addrs[0]), uintptr(sizes[0])
	const slot = unsafe.Sizeof(uintptr(0))
	if size == 0 || size%slot != 0 || start < loLoad || start+size < start || start+size > hiLoad {
		return nil, errorf("Open", filename, "", "DT_INIT_ARRAY [0x%x, +0x%x) is not a table inside the plugin image", start, size)
	}
	var funcs []uintptr
	for off := uintptr(0); off < size; off += slot {
		fn := *(*uintptr)(unsafe.Pointer(relocBase + start + off))
		if fn == 0 {
			continue
		}
		if fn < relocBase+loLoad || fn >= relocBase+hiLoad {
			return nil, errorf("Open", filename, "", "init_array entry %d is 0x%x, outside the plugin image [0x%x, 0x%x): the entry was not relocated", off/slot, fn, relocBase+loLoad, relocBase+hiLoad)
		}
		funcs = append(funcs, fn)
	}
	return funcs, nil
}

// runInitArray calls each DT_INIT_ARRAY entry.
//
// If any init function panics, the panic propagates up — mazdl does
// not attempt partial rollback. A failing init means the plugin is
// broken in a way the host can't recover from, so crashing the caller
// is the honest outcome.
func runInitArray(funcs []uintptr) {
	for _, fn := range funcs {
		callInitFunc(fn)
	}
}

// callInitFunc is the isolated call site so the Go compiler doesn't
// inline it into runInitArray. We construct a funcval pointing at the
// init-array entry and invoke it through a func() variable — the same
// pattern mazhost/load.go uses to call a plugin's MazarinMain.
//
//go:nosplit
func callInitFunc(fn uintptr) {
	fv := &funcval{fn: fn}
	f := *(*func())(unsafe.Pointer(&fv))
	f()
}

// funcval mirrors Go's internal funcval layout (cmd/compile/internal/
// abi.FuncPcABIInternal). A *funcval in Go's ABI is a pointer to a
// struct whose first word is the entry PC; the compiler dereferences
// that to produce a direct call.
type funcval struct {
	fn uintptr
}
