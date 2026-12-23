package proc

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// MAZ-226 — structural tests that the ARM64 kernel saves and restores the
// FP/SIMD state (V0-V31, FPCR, FPSR) wherever it saves and restores the
// general registers.
//
// What they prove: in the built kernel, each of the three exception entries
// stores all 32 vector registers and reads both control registers into its
// frame before it calls anything, and each of the five ERETs is preceded by
// loads of all 32 vector registers and writes of both control registers with
// no call after them. And the frameaudit gate, run over both assembly files,
// finds every ThreadContext field in every marked region, the regions that
// must exist do exist, and taking one field's restore out makes it fail.
//
// What they do not prove: that the values are right. A store to the wrong
// slot, or a path that branches around the restore, passes here. The boot
// stage [fpregs] in maz/xfertest and the kernel's boot self-test
// (context_marshal_arm64.go) check values.
//
// Like the ERET guard test in this package, the first two read
// build/kmazarin.elf and fail when it is absent.

// insn is one instruction of the kernel: address, encoding, and the function
// it is in.
type insn struct {
	addr uint64
	enc  uint32
	fn   string
}

// rawInsnRe matches an instruction line of `go tool objdump`:
// <file>:<line> TAB 0x<addr> TAB <encoding> TAB <text>.
var rawInsnRe = regexp.MustCompile(`^\s+\S+\s+0x([0-9a-fA-F]+)\s+([0-9a-fA-F]{8})\s`)

// parseInsns reads `go tool objdump` output. Encodings are used, not the
// printed text, because objdump prints `?` for words it cannot decode.
func parseInsns(out string) []insn {
	var insns []insn
	fn := "?"
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		text := sc.Text()
		if m := labelLineRe.FindStringSubmatch(text); m != nil {
			fn = m[1]
			continue
		}
		m := rawInsnRe.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		addr, err1 := strconv.ParseUint(m[1], 16, 64)
		enc, err2 := strconv.ParseUint(m[2], 16, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		insns = append(insns, insn{addr: addr, enc: uint32(enc), fn: fn})
	}
	return insns
}

const (
	encERET = 0xd69f03e0
	// LDP/STP of two Q registers, signed offset, no writeback:
	// 10 101 1 010 L imm7 Rt2 Rn Rt.
	encPairQMask = 0xffc00000
	encLDPQ      = 0xad400000
	encSTPQ      = 0xad000000
	// MSR/MRS of FPCR (S3_3_C4_C4_0) and FPSR (S3_3_C4_C4_1); the low five
	// bits are the general register.
	encSysMask = 0xffffffe0
	encMSRFPCR = 0xd51b4400
	encMSRFPSR = 0xd51b4420
	encMRSFPCR = 0xd53b4400
	encMRSFPSR = 0xd53b4420

	// excFrameFPSize is the size of the FP/SIMD area of the exception frame:
	// excFrameFPSize in kmazarin/kmazarin/goroutine_preempt_arm64.go. An
	// exception entry is found by its `sub sp, sp, #excFrameFPSize`, the
	// instruction that makes room for that area; nothing else in the vector
	// table's code moves SP by that much.
	excFrameFPSize = 528
	// fpWindow is how many instructions the tests look at before an ERET and
	// after an entry. The restore before an ERET is followed by the resume
	// guard and the general-register restore, about 70 instructions in all.
	fpWindow = 150

	vectorTableFn = "main.ExceptionVectorTable"
)

func isCall(enc uint32) bool {
	return enc&0xfc000000 == 0x94000000 || // BL
		enc&0xfffffc1f == 0xd63f0000 // BLR
}

// fpSeen is what a run of instructions does to the FP/SIMD state.
type fpSeen struct {
	regs       uint32       // bit n: Vn stored or loaded by a pair instruction
	bases      map[int]bool // base registers of those instructions
	fpcr, fpsr bool
	first      int // index of the first such instruction, -1 for none
	last       int // index of the last
}

// scanFP collects the Q-pair instructions matching pairEnc and the system
// register instructions matching the two encodings in insns[lo:hi].
func scanFP(insns []insn, lo, hi int, pairEnc, fpcrEnc, fpsrEnc uint32) fpSeen {
	s := fpSeen{bases: map[int]bool{}, first: -1, last: -1}
	note := func(i int) {
		if s.first < 0 {
			s.first = i
		}
		s.last = i
	}
	for i := lo; i < hi; i++ {
		enc := insns[i].enc
		switch {
		case enc&encPairQMask == pairEnc:
			s.regs |= 1<<(enc&31) | 1<<(enc>>10&31)
			s.bases[int(enc>>5&31)] = true
			note(i)
		case enc&encSysMask == fpcrEnc:
			s.fpcr = true
			note(i)
		case enc&encSysMask == fpsrEnc:
			s.fpsr = true
			note(i)
		}
	}
	return s
}

// missing says what of the full state s does not cover, or "".
func (s fpSeen) missing() string {
	var miss []string
	for n := 0; n < 32; n++ {
		if s.regs&(1<<n) == 0 {
			miss = append(miss, fmt.Sprintf("V%d", n))
		}
	}
	if !s.fpcr {
		miss = append(miss, "FPCR")
	}
	if !s.fpsr {
		miss = append(miss, "FPSR")
	}
	return strings.Join(miss, " ")
}

// kernelInsnsCache holds the disassembly for the tests after the first; the
// kernel is 7 MB and the tests of this file do not run in parallel.
var kernelInsnsCache []insn

func kernelInsns(t *testing.T) []insn {
	t.Helper()
	if kernelInsnsCache != nil {
		return kernelInsnsCache
	}
	root := repoRootFromPackageDir(t)
	elfPath := filepath.Join(root, "build", "kmazarin.elf")
	if _, err := os.Stat(elfPath); err != nil {
		t.Fatalf("MAZ-226: %s is not present (%v). Run the tests with `$GO tool task test`, which builds the ARM64 kernel first", elfPath, err)
	}
	out, err := exec.Command("go", "tool", "objdump", elfPath).Output()
	if err != nil {
		t.Fatalf("go tool objdump %s: %v", elfPath, err)
	}
	kernelInsnsCache = parseInsns(string(out))
	return kernelInsnsCache
}

// TestEveryEretRestoresFPState: before each ERET, all of V0-V31 are loaded
// from one base register, FPCR and FPSR are written, and nothing is called
// between the first of those instructions and the ERET.
func TestEveryEretRestoresFPState(t *testing.T) {
	insns := kernelInsns(t)
	var erets []int
	for i, in := range insns {
		if in.enc == encERET {
			erets = append(erets, i)
		}
	}
	if len(erets) != wantEretCount {
		t.Fatalf("MAZ-226: found %d ERETs in the kernel, want %d (see eret_resume_guard_test.go for the census)", len(erets), wantEretCount)
	}
	for n, e := range erets {
		lo := max(e-fpWindow, 0)
		if n > 0 {
			lo = max(lo, erets[n-1]+1)
		}
		for lo < e && insns[lo].fn != insns[e].fn {
			lo++
		}
		s := scanFP(insns, lo, e, encLDPQ, encMSRFPCR, encMSRFPSR)
		where := fmt.Sprintf("ERET at %#x (in %s)", insns[e].addr, insns[e].fn)
		if miss := s.missing(); miss != "" {
			t.Errorf("MAZ-226: %s: the %d instructions before it do not restore: %s", where, e-lo, miss)
			continue
		}
		if len(s.bases) != 1 {
			t.Errorf("MAZ-226: %s: the vector registers are loaded from %d different base registers, want one saved area", where, len(s.bases))
		}
		for i := s.first; i < e; i++ {
			if isCall(insns[i].enc) {
				t.Errorf("MAZ-226: %s: a call at %#x comes after the FP/SIMD restore began at %#x; the callee may change the registers again", where, insns[i].addr, insns[s.first].addr)
				break
			}
		}
	}
}

// TestEveryExceptionEntrySavesFPState: after each `sub sp, sp, #excFrameFPSize`
// in the vector table's code, all of V0-V31 are stored relative to SP and
// FPCR and FPSR are read, before anything is called.
func TestEveryExceptionEntrySavesFPState(t *testing.T) {
	insns := kernelInsns(t)
	// SUB SP, SP, #imm12: 1 1 0 100010 0 imm12 11111 11111.
	subFrame := uint32(0xd10003ff | excFrameFPSize<<10)
	var entries []int
	for i, in := range insns {
		if in.enc == subFrame && in.fn == vectorTableFn {
			entries = append(entries, i)
		}
	}
	// sync_exception_handler, irq_exception_handler, el0_sync_handler.
	// el0_irq_handler branches to irq_exception_handler.
	const wantEntries = 3
	if len(entries) != wantEntries {
		t.Fatalf("MAZ-226: found %d exception entries (`sub sp, sp, #%d` in %s), want %d", len(entries), excFrameFPSize, vectorTableFn, wantEntries)
	}
	for _, e := range entries {
		hi := min(e+fpWindow, len(insns))
		s := scanFP(insns, e, hi, encSTPQ, encMRSFPCR, encMRSFPSR)
		where := fmt.Sprintf("exception entry at %#x", insns[e].addr)
		if miss := s.missing(); miss != "" {
			t.Errorf("MAZ-226: %s: the %d instructions after it do not save: %s", where, hi-e, miss)
			continue
		}
		if len(s.bases) != 1 || !s.bases[31] {
			t.Errorf("MAZ-226: %s: the vector registers are not all stored relative to SP (base registers %v)", where, s.bases)
		}
		for i := e; i < s.last; i++ {
			if isCall(insns[i].enc) {
				t.Errorf("MAZ-226: %s: a call at %#x comes before the FP/SIMD save ended at %#x; the callee may have changed the registers already", where, insns[i].addr, insns[s.last].addr)
				break
			}
		}
	}
}

// arm64 frameaudit inputs, relative to the repository root.
const (
	fpAuditStruct = "kmazarin/kmazarin/thread_context_arm64.go"
	fpAuditGo     = "kmazarin/kmazarin/save_context_arm64.go"
	fpAuditDSL    = "kmazarin/kmazarin/frame_dsl_arm64.h"
	fpAuditExc    = "kmazarin/kmazarin/exceptions_arm64.s"
	fpAuditStubs  = "kmazarin/kmazarin/abi_stubs_arm64.s"
)

// runFrameaudit runs cmd/frameaudit the way kmazarin/Taskfile.yml does for
// arm64, over the given assembly files.
func runFrameaudit(root string, asm ...string) (string, error) {
	cmd := exec.Command("go", "tool", "frameaudit",
		"-struct", filepath.Join(root, fpAuditStruct), "-prefix", "ThreadContext",
		"-go", filepath.Join(root, fpAuditGo),
		"-asm", strings.Join(asm, ","),
		"-dsl", filepath.Join(root, fpAuditDSL), "-list", "CTX_RESTORE_TO_FRAME")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestFrameauditCoversFPStateAtEverySite runs the frameaudit gate over both
// ARM64 assembly files that move a ThreadContext, as the kernel build does,
// and checks what the build does not: that every region that must exist is
// marked, and that a region with a missing field fails.
func TestFrameauditCoversFPStateAtEverySite(t *testing.T) {
	root := repoRootFromPackageDir(t)
	exc := filepath.Join(root, fpAuditExc)
	stubs := filepath.Join(root, fpAuditStubs)

	// frameaudit checks the regions it finds. A region that is not marked
	// is not checked, so the ones that must exist are listed here.
	wantRegions := map[string][]string{
		exc: {
			"FRAME-RESTORE-BEGIN ctx-to-frame-svc",
			"FRAME-RESTORE-BEGIN ctx-to-frame-switch",
			"FRAME-RESTORE-BEGIN ctx-to-frame-el0",
			"FRAME-RESTORE-BEGIN ctx-to-regs-eret",
		},
		stubs: {
			"FRAME-SAVE-BEGIN yield-to-ready",
			"FRAME-RESTORE-BEGIN yield-to-ready",
		},
	}
	for file, markers := range wantRegions {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("MAZ-226: %v", err)
		}
		for _, m := range markers {
			if !strings.Contains(string(src), "// "+m+"\n") {
				t.Errorf("MAZ-226: %s has no region %q, so frameaudit does not check that site", file, m)
			}
		}
	}

	if out, err := runFrameaudit(root, exc, stubs); err != nil {
		t.Errorf("MAZ-226: frameaudit over both files failed: %v\n%s", err, out)
	}

	// The gate must notice a missing field. Take the FP/SIMD restore out of
	// YieldToReadyThread's restore region in a copy and audit the copy.
	src, err := os.ReadFile(stubs)
	if err != nil {
		t.Fatalf("MAZ-226: %v", err)
	}
	const begin = "// FRAME-RESTORE-BEGIN yield-to-ready\n"
	head, region, ok := strings.Cut(string(src), begin)
	if !ok {
		return // reported above
	}
	var cut []string
	removed := 0
	for _, line := range strings.Split(region, "\n") {
		if removed == 0 && strings.Contains(line, "FP_RESTORE(") {
			removed++
			continue
		}
		cut = append(cut, line)
	}
	if removed != 1 {
		t.Fatalf("MAZ-226: no FP_RESTORE( line in the yield-to-ready restore region of %s", stubs)
	}
	doctored := filepath.Join(t.TempDir(), "abi_stubs_arm64.s")
	if err := os.WriteFile(doctored, []byte(head+begin+strings.Join(cut, "\n")), 0o644); err != nil {
		t.Fatalf("MAZ-226: %v", err)
	}
	out, err := runFrameaudit(root, exc, doctored)
	if err == nil {
		t.Fatalf("MAZ-226: frameaudit passed a YieldToReadyThread that does not restore the FP/SIMD state:\n%s", out)
	}
	for _, field := range []string{"ThreadContext_V", "ThreadContext_FPCR", "ThreadContext_FPSR"} {
		if !strings.Contains(out, `"yield-to-ready" missing `+field) {
			t.Errorf("MAZ-226: frameaudit did not report %s missing from the doctored region:\n%s", field, out)
		}
	}
}
