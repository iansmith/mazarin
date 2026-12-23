package proc

import (
	"bufio"
	"debug/elf"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// MAZ-197 Phase 0 — structural red test for the ARM64 asm pre-ERET resume
// guard.
//
// Honest scope: MAZ-196 gave the resume-guard predicate a host-testable
// pure-Go definition (proc.BadResumeARM64, pinned by resume_guard_test.go)
// and wired it into the Go-side scheduler resume path. The MAZ-179 probe
// record proved that path is NOT where the MAZ-193 poison actually reached
// ERET — it reached ERET via the raw asm exception-return paths, which never
// consult the Go-side guard. MAZ-197 closes that consumption-waist by adding
// an asm-level check immediately before every ERET in kmazarin, so a
// poisoned (ELR_EL1, SPSR_EL1) pair is rejected at the last instant it is
// still data (mirroring amd64's eret_rip_ok / bad_iretq_dump guard in
// exceptions_amd64.s).
//
// There is no poison-producer knob on master (the MAZ-193 producer bug is
// already fixed), so there is no way to drive a poisoned pair through a
// live ERET and observe the halt end-to-end — the failure mode this ticket
// defends against is a boot-time halt, not something a conventional test
// harness can trigger. What IS feasible, and what this test pins, is DoD
// item 2 itself: "a guard sequence referencing vectorBlobLo/vectorBlobHi
// precedes every ERET." This test builds the real ARM64 kmazarin.elf's
// disassembly (via `go tool objdump -gnu`), locates each of the five ERET
// instructions kmazarin executes (four inside the woven
// main.ExceptionVectorTable blob — sync_return, irq_return, the el0_not_svc
// inline ERET, el0_return — and one in main.YieldToReadyThread.abi0), and
// asserts that in the instructions immediately preceding each one, the code
// computes the addresses of BOTH main.vectorBlobLo and main.vectorBlobHi
// (the ADRP+LDR/STR/ADD idiom Go asm uses to reference a global) AND that a
// conditional branch is data-flow-linked to the loaded bounds — a
// cmp/subs/cmn/ccmp naming a register that received a blob value followed
// by a b.cond, or a cbz/cbnz/tbz/tbnz directly on such a register — so a
// guard that loads the bounds but never actually compares and branches on
// them does not get credit (the windows already contain unrelated
// conditional branches, so mere branch presence proves nothing). On current (unguarded) code
// this is false for all five sites — that is the red this phase
// establishes. It does not, and cannot, prove the SPSR mask comparison or
// the halt routing are wired correctly; that part of the DoD (no false halt
// on any legitimate resume) is signed off by the 10x180s soak called for in
// the ticket, not by this structural probe, and the true-positive property
// (the guard actually firing on a real poisoned pair) is unverified by
// anything in this DoD — there is no poison-producer knob to drive it.
//
// ERET census: kmazarin's ARM64 asm contains SIX ERET instructions. The
// sixth, ksyscall/launch_arm64.s jumpToUserspace, is deliberately excluded
// from this test (and from the guard): its SPSR is the hardcoded immediate
// 0 (fresh EL0t entry) and its ELR is the caller-supplied entry point —
// neither is restored from a saved ThreadContext/exception frame, so it
// cannot carry the poisoned-context corruption this ticket targets.
//
// Environment dependency, documented rather than hidden: this test reads
// the last-built build/kmazarin.elf. It does not build the kernel itself —
// that goes through the Taskfile's overlay steps, never a bare go build — so
// the root Taskfile's `test` task depends on the ARM64 kernel build
// (kmazarin:arm64). That task fingerprints every source that feeds the ELF,
// so under `task test` the ELF is present and current by construction; the
// test has no staleness check of its own (the one it had compared the mtimes
// of two source files out of hundreds, and would fail falsely after a
// checkout that changes mtimes but not content). When the ELF is absent the
// test FAILS; it must not skip, because a guard that skips checks nothing
// (MAZ-254: it had skipped on every run).
//
// The disassembly comes from `go tool objdump -gnu` and the symbol addresses
// from debug/elf, both part of the Go toolchain every checkout already
// needs. Until MAZ-254 the test called bin/target-objdump and bin/target-nm,
// untracked symlinks to an ARM toolchain outside the repository that only
// one main checkout had — which is why it skipped everywhere else.

const (
	vectorBlobLoSym = "main.vectorBlobLo"
	vectorBlobHiSym = "main.vectorBlobHi"
	// wantEretCount is the number of ERET instructions the investigation
	// found in kmazarin's ARM64 asm: sync_return (~exceptions_arm64.s:1414),
	// irq_return (~1970), the el0_not_svc inline ERET (~2327), el0_return
	// (~2617), and abi_stubs_arm64.s's YieldToReadyThread (~324).
	wantEretCount = 5
	// guardWindowInstrs bounds how far back before an ERET the test looks
	// for the vectorBlobLo/vectorBlobHi address computation. It is generous
	// (the amd64 eret_rip_ok mirror is ~15 instructions) and is further
	// bounded so it never crosses into a sibling ERET's own territory or
	// before the enclosing function's start — see findGuardRefsBeforeErets.
	guardWindowInstrs = 150
)

// repoRootFromPackageDir resolves the repository root from this package's
// directory (kmazarin/proc), verified by the presence of go.mod.
func repoRootFromPackageDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("resolved repo root %q does not look right (no go.mod found): %v", root, err)
	}
	return root
}

// asmLine is one parsed line of objdump output: either an instruction
// (addr/mnemonic/operands set, isLabel false) or the start of a function
// (label set, isLabel true).
type asmLine struct {
	addr     uint64
	mnemonic string
	operands string
	isLabel  bool
	label    string
}

var (
	// `go tool objdump -gnu` prints one instruction per line as
	//   <file>:<line> TAB 0x<addr> TAB <encoding> TAB <Go syntax> // <GNU syntax>
	// and one `TEXT <symbol>(SB) <file>` line at the start of each function.
	// An encoding it cannot decode prints `?` and no GNU part.
	instrLineRe = regexp.MustCompile(`^\s+\S+\s+0x([0-9a-fA-F]+)\s+[0-9a-fA-F]+\s+(.*)$`)
	labelLineRe = regexp.MustCompile(`^TEXT\s+(\S+)\(SB\)`)
	// ADRP's target prints relative to the instruction's own page
	// (`adrp x27, .+0x5b9000`), as a 64-bit two's-complement hex number.
	adrpRe = regexp.MustCompile(`^(x[0-9]+|sp)\s*,\s*\.\+0x([0-9a-fA-F]+)`)
	// Immediates accept both decimal and hex: this objdump prints LDR/STR
	// offsets in decimal but ADD immediates in hex (#0xf28), so a
	// decimal-only pattern silently mis-parses ADRP+ADD address
	// materialization as offset 0 — a false negative with no error.
	baseOffRe = regexp.MustCompile(`\[(x[0-9]+|sp)\s*,\s*#(-?(?:0x[0-9a-fA-F]+|\d+))\]`)
	addImmRe  = regexp.MustCompile(`^(x[0-9]+|sp)\s*,\s*(x[0-9]+|sp)\s*,\s*#(-?(?:0x[0-9a-fA-F]+|\d+))`)
)

// resolveSymbolAddr reads the ELF's symbol table and returns the address of
// the named symbol, or 0 if not found.
func resolveSymbolAddr(t *testing.T, elfPath, symbol string) uint64 {
	t.Helper()
	f, err := elf.Open(elfPath)
	if err != nil {
		t.Fatalf("opening %s: %v", elfPath, err)
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatalf("reading the symbol table of %s: %v", elfPath, err)
	}
	for _, sym := range syms {
		if sym.Name == symbol {
			return sym.Value
		}
	}
	return 0
}

// parseDisassembly turns `go tool objdump -gnu` output into the
// instruction/label stream, in file order. Mnemonic and operands are the GNU
// ones (`ldr` / `x3, [x27,#304]`).
func parseDisassembly(out string) ([]asmLine, error) {
	var lines []asmLine
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		text := sc.Text()
		if m := labelLineRe.FindStringSubmatch(text); m != nil {
			lines = append(lines, asmLine{isLabel: true, label: m[1]})
			continue
		}
		m := instrLineRe.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		addr, err := strconv.ParseUint(m[1], 16, 64)
		if err != nil {
			continue
		}
		// No GNU part means objdump could not decode the word. Keep the
		// line, so instruction counts and windows stay true, under a
		// mnemonic nothing matches.
		mnemonic, operands := "?", ""
		if _, gnu, ok := strings.Cut(m[2], "// "); ok {
			mnemonic, operands, _ = strings.Cut(strings.TrimSpace(gnu), " ")
		}
		lines = append(lines, asmLine{addr: addr, mnemonic: mnemonic, operands: strings.TrimSpace(operands)})
	}
	return lines, sc.Err()
}

// disassemble runs `go tool objdump -gnu` over the ELF and returns the
// parsed instruction/label stream in file order. `go test` puts the
// toolchain's own bin directory first on PATH, so "go" here is the go that
// runs this test.
func disassemble(t *testing.T, elfPath string) []asmLine {
	t.Helper()
	out, err := exec.Command("go", "tool", "objdump", "-gnu", elfPath).Output()
	if err != nil {
		t.Fatalf("go tool objdump -gnu %s: %v", elfPath, err)
	}
	lines, err := parseDisassembly(string(out))
	if err != nil {
		t.Fatalf("scanning objdump output: %v", err)
	}
	return lines
}

// eretSite is one located ERET instruction with its index in the parsed
// instruction stream and the name of its enclosing function (from the
// nearest preceding label), for diagnostics.
type eretSite struct {
	idx  int
	addr uint64
	fn   string
}

// findErets returns every ERET instruction in the parsed stream, in file
// (address) order, tagged with its enclosing function.
func findErets(lines []asmLine) []eretSite {
	var erets []eretSite
	curFn := "?"
	for i, l := range lines {
		if l.isLabel {
			curFn = l.label
			continue
		}
		if strings.EqualFold(l.mnemonic, "eret") {
			erets = append(erets, eretSite{idx: i, addr: l.addr, fn: curFn})
		}
	}
	return erets
}

// guardRefs records whether, within a site's search window, the code
// computed the address of vectorBlobLo and/or vectorBlobHi, and whether a
// conditional branch is data-flow-linked to the loaded bounds: a
// cmp/subs/cmn/ccmp naming a register that received a blob value, followed
// by a conditional branch — or a cbz/cbnz/tbz/tbnz directly on such a
// register. A branch with no register link to the bounds gets no credit
// (round-2 adversary: every one of the five windows already contains
// unrelated conditional branches today, so mere branch presence is
// satisfiable by dead loads).
type guardRefs struct {
	sawLo         bool
	sawHi         bool
	branchAfter   bool
	firstRefIndex int // stream index of the first blob reference, -1 if none
}

// condBranchRe matches the ARM64 conditional-branch family a guard's
// compare must end in: b.<cond>, cbz/cbnz, tbz/tbnz.
var (
	condBranchRe = regexp.MustCompile(`^(b\.[a-z]{2}|cbz|cbnz|tbz|tbnz)$`)
	// firstRegRe pulls the destination/first-operand register off an
	// instruction's operand string (`x9, [x27, #3880]` → x9).
	firstRegRe = regexp.MustCompile(`^(x[0-9]+|w[0-9]+|xzr|sp)\b`)
	// regTokenRe enumerates every register named anywhere in an operand
	// string, for the cmp-mentions-a-blob-register check.
	regTokenRe = regexp.MustCompile(`\b(x[0-9]+|w[0-9]+)\b`)
)

// normReg folds a W-register name onto its X register so a 32-bit view of a
// blob-holding register still matches.
func normReg(r string) string {
	if strings.HasPrefix(r, "w") {
		return "x" + r[1:]
	}
	return r
}

// nonWritingMnemonicRe matches mnemonics whose first operand is NOT a
// written general register: stores, compares/tests, branches, system-writes
// and hints. Everything else (ldr*/ldp/mov*/add/sub/and/orr/bic/mrs/adrp/…)
// is treated as writing its first operand.
var nonWritingMnemonicRe = regexp.MustCompile(`^(st\w*|cmp|cmn|ccmp|tst|b|bl|br|blr|ret|msr|eret|nop|dsb|dmb|isb|wfi|wfe|sev\w*|hint|prfm|yield)$`)

// writtenRegs returns the normalized register(s) an instruction overwrites
// (its first operand; for ldp, its first two), or nil when the instruction
// writes no general register.
func writtenRegs(mn, operands string) []string {
	if nonWritingMnemonicRe.MatchString(mn) {
		return nil
	}
	n := 1
	if mn == "ldp" {
		n = 2
	}
	var regs []string
	for _, r := range regTokenRe.FindAllString(operands, n) {
		regs = append(regs, normReg(r))
	}
	return regs
}

// findGuardRefsBeforeErets checks, for each ERET site, whether the
// instructions immediately preceding it (bounded by guardWindowInstrs, the
// enclosing function's start, and the previous ERET site — so guard credit
// never crosses from one site to another) compute the address of
// vectorBlobLo and/or vectorBlobHi via the ADRP+LDR/STR/ADD idiom.
func findGuardRefsBeforeErets(lines []asmLine, erets []eretSite, blobLo, blobHi uint64) map[uint64]guardRefs {
	result := make(map[uint64]guardRefs, len(erets))
	for n, e := range erets {
		// Bound the backward window: not past the previous ERET's own
		// instruction, not past guardWindowInstrs back, and never before
		// the start of the file.
		lowerBound := 0
		if e.idx-guardWindowInstrs > lowerBound {
			lowerBound = e.idx - guardWindowInstrs
		}
		if n > 0 && erets[n-1].idx+1 > lowerBound {
			lowerBound = erets[n-1].idx + 1
		}
		// Also never cross the enclosing function's own start label.
		for i := e.idx - 1; i >= lowerBound; i-- {
			if lines[i].isLabel {
				if i+1 > lowerBound {
					lowerBound = i + 1
				}
				break
			}
		}

		regPage := map[string]uint64{}
		// blobRegs tracks registers currently holding a blob value (or
		// blob address). A register is evicted on any later write to it
		// that is not itself a blob load — the bulk GPR restores around
		// these ERETs reuse scratch registers freely, and stale membership
		// is a false-green vector (round-3 adversary finding 1). cmpArmed
		// is re-decided by EVERY compare from its own operands — NZCV is a
		// single global flag set, so an unrelated compare between the
		// tracked one and the branch disarms credit (finding 2) — and is
		// consumed/reset by the next conditional branch.
		blobRegs := map[string]bool{}
		cmpArmed := false
		refs := guardRefs{firstRefIndex: -1}
		blobWrite := "" // dest register this instruction proved blob-holding
		noteRef := func(i int, destReg string) {
			if refs.firstRefIndex < 0 {
				refs.firstRefIndex = i
			}
			if destReg != "" {
				blobWrite = normReg(destReg)
				blobRegs[blobWrite] = true
			}
		}
		for i := lowerBound; i < e.idx; i++ {
			l := lines[i]
			if l.isLabel {
				continue
			}
			mn := strings.ToLower(l.mnemonic)
			if condBranchRe.MatchString(mn) {
				switch mn {
				case "cbz", "cbnz", "tbz", "tbnz":
					// Compare-and-branch in one: credit only if it tests a
					// blob-holding register directly.
					if m := firstRegRe.FindStringSubmatch(l.operands); m != nil && blobRegs[normReg(m[1])] {
						refs.branchAfter = true
					}
				default: // b.<cond> — credit only a compare-armed branch.
					if cmpArmed {
						refs.branchAfter = true
					}
				}
				cmpArmed = false
				continue
			}
			switch mn {
			case "cmp", "subs", "cmn", "ccmp", "tst":
				// Every compare re-decides cmpArmed from its own operands:
				// the last compare before a branch owns NZCV.
				cmpArmed = false
				for _, r := range regTokenRe.FindAllString(l.operands, -1) {
					if blobRegs[normReg(r)] {
						cmpArmed = true
					}
				}
			}
			blobWrite = ""
			switch mn {
			case "adrp":
				if m := adrpRe.FindStringSubmatch(l.operands); m != nil {
					rel, err := strconv.ParseUint(m[2], 16, 64)
					if err == nil {
						// Unsigned wraparound does the signed add.
						regPage[m[1]] = l.addr&^0xfff + rel
					}
				}
			case "ldr", "str", "ldrb", "strb", "ldrh", "strh":
				if m := baseOffRe.FindStringSubmatch(l.operands); m != nil {
					base, off := m[1], m[2]
					if page, ok := regPage[base]; ok {
						offVal, err := strconv.ParseInt(off, 0, 64)
						if err == nil {
							addr := uint64(int64(page) + offVal)
							dest := ""
							if strings.HasPrefix(mn, "ldr") {
								if dm := firstRegRe.FindStringSubmatch(l.operands); dm != nil {
									dest = dm[1]
								}
							}
							if addr == blobLo {
								refs.sawLo = true
								noteRef(i, dest)
							}
							if addr == blobHi {
								refs.sawHi = true
								noteRef(i, dest)
							}
						}
					}
				}
			case "add":
				if m := addImmRe.FindStringSubmatch(l.operands); m != nil {
					src, off := m[2], m[3]
					if page, ok := regPage[src]; ok {
						offVal, err := strconv.ParseInt(off, 0, 64)
						if err == nil {
							addr := uint64(int64(page) + offVal)
							if addr == blobLo {
								refs.sawLo = true
								noteRef(i, m[1])
							}
							if addr == blobHi {
								refs.sawHi = true
								noteRef(i, m[1])
							}
							// Propagate so a chained ADRP+ADD+LDR (address
							// materialized in a second register) is still
							// tracked.
							regPage[m[1]] = addr
						}
					}
				}
			}
			// Eviction: any write to a tracked register that this
			// instruction did not itself prove blob-holding removes it —
			// once overwritten, the register no longer carries the bounds.
			for _, reg := range writtenRegs(mn, l.operands) {
				if reg != blobWrite && blobRegs[reg] {
					delete(blobRegs, reg)
				}
			}
		}
		result[e.addr] = refs
	}
	return result
}

// TestEretSitesGuardedByVectorBlobBounds pins DoD item 2 of MAZ-197: every
// ERET in kmazarin's ARM64 asm must be preceded by a guard sequence that
// references both vectorBlobLo and vectorBlobHi (the published bounds of
// the exception-vector handler blob), so a poisoned (ELR, SPSR) pair can be
// rejected before it reaches hardware. See the package-level doc comment
// above for what this test does and does not prove.
func TestEretSitesGuardedByVectorBlobBounds(t *testing.T) {
	root := repoRootFromPackageDir(t)
	elfPath := filepath.Join(root, "build", "kmazarin.elf")

	// Fail, never skip: see the comment at the top of this file.
	if _, err := os.Stat(elfPath); err != nil {
		t.Fatalf("MAZ-197: %s is not present (%v) — the guard cannot run. Run the tests with `$GO tool task test`, which builds the ARM64 kernel first", elfPath, err)
	}

	blobLo := resolveSymbolAddr(t, elfPath, vectorBlobLoSym)
	blobHi := resolveSymbolAddr(t, elfPath, vectorBlobHiSym)
	if blobLo == 0 || blobHi == 0 || blobHi <= blobLo {
		t.Fatalf("MAZ-197: could not resolve %s/%s addresses from %s (lo=%#x hi=%#x) — has resume_guard_arm64.go moved or been renamed?", vectorBlobLoSym, vectorBlobHiSym, elfPath, blobLo, blobHi)
	}

	lines := disassemble(t, elfPath)
	erets := findErets(lines)
	if len(erets) != wantEretCount {
		var got []string
		for _, e := range erets {
			got = append(got, fmt.Sprintf("%#x in %s", e.addr, e.fn))
		}
		t.Fatalf("MAZ-197: expected exactly %d ERET instructions in kmazarin.elf (sync_return, irq_return, el0_not_svc, el0_return, YieldToReadyThread) — found %d: %v", wantEretCount, len(erets), got)
	}

	refsByAddr := findGuardRefsBeforeErets(lines, erets, blobLo, blobHi)

	for _, e := range erets {
		refs := refsByAddr[e.addr]
		if !refs.sawLo || !refs.sawHi {
			t.Errorf("MAZ-197: ERET at %#x (in %s) is not preceded by a guard sequence referencing both %s (%#x, seen=%v) and %s (%#x, seen=%v) — the asm pre-ERET resume guard is missing at this site",
				e.addr, e.fn, vectorBlobLoSym, blobLo, refs.sawLo, vectorBlobHiSym, blobHi, refs.sawHi)
			continue
		}
		if !refs.branchAfter {
			t.Errorf("MAZ-197: ERET at %#x (in %s) loads %s/%s but no conditional branch is data-flow-linked to them (cmp/subs/cmn/ccmp on a bounds-holding register followed by b.cond, or cbz/cbnz/tbz/tbnz directly on one) — the bounds are materialized but never compared and acted on; a guard that cannot fire is not a guard",
				e.addr, e.fn, vectorBlobLoSym, vectorBlobHiSym)
		}
	}
}

// TestGuardParserOnKnownDisassembly runs the parser and the guard-credit
// logic over a fixed piece of `go tool objdump -gnu` output, so they are
// checked without a kernel ELF and a change in what they accept shows up
// here first. The sample is YieldToReadyThread's guard as built on
// 2026-12-23, cut short: both bounds loaded through ADRP+LDR, compared, and
// a b.cc taken on the result. vectorBlobLo is at 0x45ed0128 and vectorBlobHi
// at 0x45ed0130 in it.
func TestGuardParserOnKnownDisassembly(t *testing.T) {
	const blobLo, blobHi = 0x45ed0128, 0x45ed0130
	const head = `TEXT main.YieldToReadyThread.abi0(SB) /src/kmazarin/kmazarin/abi_stubs_arm64.s
  abi_stubs_arm64.s:297	0x45917768		f100149f		CMP $5, R4                           // cmp x4, #0x5
  abi_stubs_arm64.s:298	0x4591776c		b0002ddb		ADRP 6000640(PC), R27                // adrp x27, .+0x5b9000
  abi_stubs_arm64.s:298	0x45917770		f9409b63		MOVD 304(R27), R3                    // ldr x3, [x27,#304]
  abi_stubs_arm64.s:299	0x45917774		fa401864		CCMP NE, R3, $0, $4                  // ccmp x3, #0x0, #0x4, ne
  abi_stubs_arm64.s:300	0x45917778		b0002ddb		ADRP 6000640(PC), R27                // adrp x27, .+0x5b9000
  abi_stubs_arm64.s:300	0x4591777c		f9409762		MOVD 296(R27), R2                    // ldr x2, [x27,#296]
  abi_stubs_arm64.s:301	0x45917780		fa421000		CCMP NE, R0, R2, $0                  // ccmp x0, x2, #0x0, ne
  abi_stubs_arm64.s:302	0x45917784		fa432002		CCMP HS, R0, R3, $2                  // ccmp x0, x3, #0x2, cs
`
	const branch = `  abi_stubs_arm64.s:303	0x45917788		54000423		BCC 33(PC)                           // b.cc .+0x84
`
	const tail = `  abi_stubs_arm64.s:315	0x4591779c		d508751f		?
  abi_stubs_arm64.s:349	0x459177f8		d5033f9f		DSB $15                              // dsb sy
  abi_stubs_arm64.s:351	0x45917800		d69f03e0		ERET                                 // eret
`
	check := func(name, disasm string, wantLo, wantHi, wantBranch bool) {
		t.Helper()
		lines, err := parseDisassembly(disasm)
		if err != nil {
			t.Fatalf("%s: parseDisassembly: %v", name, err)
		}
		erets := findErets(lines)
		if len(erets) != 1 || erets[0].addr != 0x45917800 || erets[0].fn != "main.YieldToReadyThread.abi0" {
			t.Fatalf("%s: found ERETs %+v, want one at 0x45917800 in main.YieldToReadyThread.abi0", name, erets)
		}
		refs := findGuardRefsBeforeErets(lines, erets, blobLo, blobHi)[erets[0].addr]
		if refs.sawLo != wantLo || refs.sawHi != wantHi || refs.branchAfter != wantBranch {
			t.Errorf("%s: sawLo=%v sawHi=%v branchAfter=%v, want %v %v %v", name, refs.sawLo, refs.sawHi, refs.branchAfter, wantLo, wantHi, wantBranch)
		}
	}
	check("guarded", head+branch+tail, true, true, true)
	// The bounds are loaded and compared, but nothing branches on the result.
	check("no branch", head+tail, true, true, false)
	// The same code with the bounds elsewhere: the loads are not blob loads,
	// so the compare-and-branch earns nothing.
	lines, err := parseDisassembly(head + branch + tail)
	if err != nil {
		t.Fatalf("parseDisassembly: %v", err)
	}
	erets := findErets(lines)
	refs := findGuardRefsBeforeErets(lines, erets, blobLo+0x1000, blobHi+0x1000)[erets[0].addr]
	if refs.sawLo || refs.sawHi || refs.branchAfter {
		t.Errorf("bounds elsewhere: sawLo=%v sawHi=%v branchAfter=%v, want all false", refs.sawLo, refs.sawHi, refs.branchAfter)
	}
	// An undecodable word stays in the stream as one instruction.
	if n := len(lines); n != 13 {
		t.Errorf("parsed %d lines from the sample, want 13 (1 label + 12 instructions)", n)
	}
}
