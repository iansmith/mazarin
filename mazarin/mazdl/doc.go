// Package mazdl is the userspace loader for .maz plugins produced by
// mazlink's Phase-2 plugin mode. It is the Mazarin analogue of glibc's
// dlopen, specialized for the one case Go plugins actually need:
//
//  1. Parse the plugin ELF (Open reads a file, OpenBytes takes the bytes).
//  2. Reserve one anonymous range and copy each PT_LOAD into it.
//  3. Apply R_*_RELATIVE relocations against the load base.
//  4. Check the plugin's ABI stamp against the host's (abi.go).
//  5. Walk .rela.dyn / .rela.plt, look each UNDEF symbol name up in the
//     host's exports and write the address into the GOT/PLT slot. The
//     host's exports are loaded once by RegisterHost: on Mazarin from the
//     symbol table the kernel read, on Linux from the executable's .dynsym.
//  6. Set segment permissions (Linux only; mprotect is a no-op on Mazarin).
//  7. Run DT_INIT_ARRAY. mazlink emits exactly one entry, the
//     addmoduledata wrapper that registers the plugin's moduledata with
//     the host runtime (initarray.go). The plugin's package inits are
//     not in the array; Open runs them next (plugin_inittasks.go).
//  8. Return a Handle whose Sym(name) returns the absolute address of any
//     symbol the plugin DEFINED in its own dynsym.
//
// There is no cross-module lookup: Handle.Sym only returns this module's
// own defined symbols, and a plugin's imports resolve against the host's
// exports only, never against another plugin's. Two plugins may export the
// same symbol name; each Handle resolves its own.
//
// Limits:
//   - arm64 and amd64 (R_AARCH64_{RELATIVE,GLOB_DAT,JUMP_SLOT,ABS64} /
//     R_X86_64_{RELATIVE,GLOB_DAT,JMP_SLOT,64}).
//   - Plugin DT_NEEDED must be exactly "mazarin-host".
//   - A module is never unloaded, and a failed Open is not rolled back.
package mazdl
