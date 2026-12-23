// Package mazdl is the userspace loader for .maz plugins produced by
// mazlink's Phase-2 plugin mode. It is the Mazarin analogue of glibc's
// dlopen, specialized for the one case Go plugins actually need:
//
//  1. Read the plugin ELF from disk.
//  2. Map each PT_LOAD into the host's address space at the requested vaddr.
//  3. Apply R_*_RELATIVE relocations against the load base.
//  4. Walk .rela.dyn / .rela.plt UNDEF entries, look each symbol name up in
//     the host's exported dynsym table (populated by RegisterHost() at
//     startup), write the resolved address into the corresponding GOT/PLT
//     slot.
//  5. Run DT_INIT_ARRAY. mazlink emits exactly one entry, the
//     addmoduledata wrapper that registers the plugin's moduledata with
//     the host runtime (initarray.go). The plugin's package inits are
//     not in the array; Open runs them next (plugin_inittasks.go).
//  6. Return a Handle whose Sym(name) returns the absolute address of any
//     symbol the plugin DEFINED in its own dynsym.
//
// There is no cross-module lookup: Handle.Sym only returns this module's
// own defined symbols, and a plugin's imports resolve against the host's
// exports only, never against another plugin's.
//
// Phase 4 MVP limits:
//   - arm64 and amd64 (R_AARCH64_{RELATIVE,GLOB_DAT,JUMP_SLOT} /
//     R_X86_64_{RELATIVE,GLOB_DAT,JMP_SLOT,64}).
//   - Linux only (plain mmap via syscall; no SysMapELFSegment kernel
//     syscall yet — that lands when we integrate with the real shepherd).
//   - Plugin DT_NEEDED must be exactly "mazarin-host".
//   - Two plugins may export the same symbol name; each Handle resolves
//     its own.
//
// See design/MAZARIN-DLOPEN.md §6 for the full design.
package mazdl
