// frame_dsl_arm64.h — named-field access for the arm64 ThreadContext.
//
// Parallel to frame_dsl_amd64.h. The Go struct ThreadContext
// (thread_context_arm64.go) is the single source of truth for the layout; the
// compiler emits a symbolic offset for every field into go_asm.h
// (ThreadContext_X, ThreadContext_SP, ThreadContext_ELR, ThreadContext_SPSR,
// ThreadContext_FPSR, ThreadContext_FPCR, ThreadContext_V), so the assembly
// never names a numeric ctx offset. Reorder or extend the struct
// and these accesses follow automatically.
//
// arm64 keeps the GPRs in a single array field `X [31]uint64`, so the whole
// register file is ThreadContext_X + n*8 (one struct field). The restore paths
// copy the context with LDP/STP register pairs; FLD/FST below cover the
// single-register special-reg accesses (SP, ELR, SPSR, and the X28 g load).
//
// The cmd/frameaudit gate enforces that every ThreadContext field symbol is
// named by the Go saver and by each FRAME-SAVE/RESTORE asm region. SPSR is
// loaded adjacently via the ELR LDP pair (ThreadContext_ELR+8) in the
// ctx->frame restore blocks, so it carries frameaudit:exempt-asm there; it is
// still checked on the Go save side and by the value-flow boot selftest.

#include "go_asm.h"

#define FLD(base, field, reg)  MOVD field(base), reg
#define FST(base, field, reg)  MOVD reg, field(base)

// FP_SAVE stores the FP/SIMD state (V0-V31, FPSR, FPCR) to memory at `base`;
// FP_RESTORE loads it back (MAZ-226). fpsr, fpcr and v are the offsets of the
// two 8-byte slots and of the 512-byte vector area: the ThreadContext_* field
// symbols for a context, the EXC_FRAME_* constants for an exception frame.
// tmp is a general register the macro may overwrite.
//
// These two are the ONLY code in the kernel that moves this state, at every
// site: exception entry and exit, the ctx->frame copy below, the two direct
// ctx->registers ERET paths (el0_not_svc, YieldToReadyThread) and
// YieldToReadyThread's save. A slot cannot mean one register at one site and
// another elsewhere. Every offset must stay in the range of a Q-register pair
// (multiples of 16 up to 1008 from base), or the assembler takes R27 to build
// the address; the last pair is at +816 in the frame and +768 in the context.
#define FP_SAVE(base, fpsr, fpcr, v, tmp) \
	FSTPQ	(F0, F1), v+0(base); \
	FSTPQ	(F2, F3), v+32(base); \
	FSTPQ	(F4, F5), v+64(base); \
	FSTPQ	(F6, F7), v+96(base); \
	FSTPQ	(F8, F9), v+128(base); \
	FSTPQ	(F10, F11), v+160(base); \
	FSTPQ	(F12, F13), v+192(base); \
	FSTPQ	(F14, F15), v+224(base); \
	FSTPQ	(F16, F17), v+256(base); \
	FSTPQ	(F18, F19), v+288(base); \
	FSTPQ	(F20, F21), v+320(base); \
	FSTPQ	(F22, F23), v+352(base); \
	FSTPQ	(F24, F25), v+384(base); \
	FSTPQ	(F26, F27), v+416(base); \
	FSTPQ	(F28, F29), v+448(base); \
	FSTPQ	(F30, F31), v+480(base); \
	MRS	FPSR, tmp; \
	MOVD	tmp, fpsr(base); \
	MRS	FPCR, tmp; \
	MOVD	tmp, fpcr(base)

#define FP_RESTORE(base, fpsr, fpcr, v, tmp) \
	FLDPQ	v+0(base), (F0, F1); \
	FLDPQ	v+32(base), (F2, F3); \
	FLDPQ	v+64(base), (F4, F5); \
	FLDPQ	v+96(base), (F6, F7); \
	FLDPQ	v+128(base), (F8, F9); \
	FLDPQ	v+160(base), (F10, F11); \
	FLDPQ	v+192(base), (F12, F13); \
	FLDPQ	v+224(base), (F14, F15); \
	FLDPQ	v+256(base), (F16, F17); \
	FLDPQ	v+288(base), (F18, F19); \
	FLDPQ	v+320(base), (F20, F21); \
	FLDPQ	v+352(base), (F22, F23); \
	FLDPQ	v+384(base), (F24, F25); \
	FLDPQ	v+416(base), (F26, F27); \
	FLDPQ	v+448(base), (F28, F29); \
	FLDPQ	v+480(base), (F30, F31); \
	MOVD	fpsr(base), tmp; \
	MSR	tmp, FPSR; \
	MOVD	fpcr(base), tmp; \
	MSR	tmp, FPCR

// CTX_RESTORE_TO_FRAME copies the whole ThreadContext at `ctx` into the exception
// frame at RSP (EXC_FRAME_* offsets are defined by the includer). Defined ONCE
// and expanded at every ctx->frame restore site so they cannot drift — the arm64
// analogue of amd64's CTX_GPRS list. Uses R0/R1 as scratch. The WORD-encoded
// stores cover x18/x19/x28/x29 (no Plan9 register names in this context). SPSR
// (ThreadContext_ELR+8) rides the ELR LDP pair — frameaudit:exempt-asm there.
// The FP/SIMD state goes ctx -> registers -> frame through the one macro pair,
// so the copy uses the same slots as every other site; the registers it loads
// are loaded again from the frame before the ERET. The EXC_FRAME_* offsets
// come from the includer.
#define CTX_RESTORE_TO_FRAME(ctx) \
	LDP	ThreadContext_X+0(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X0(RSP); \
	LDP	ThreadContext_X+16(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X0+16(RSP); \
	LDP	ThreadContext_X+32(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X0+32(RSP); \
	LDP	ThreadContext_X+48(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X0+48(RSP); \
	LDP	ThreadContext_X+64(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8(RSP); \
	LDP	ThreadContext_X+80(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+16(RSP); \
	LDP	ThreadContext_X+96(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+32(RSP); \
	LDP	ThreadContext_X+112(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+48(RSP); \
	LDP	ThreadContext_X+128(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+64(RSP); \
	LDP	ThreadContext_X+144(ctx), (R0, R1); \
	WORD	$0xf9004be0; \
	WORD	$0xf9004fe1; \
	LDP	ThreadContext_X+160(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+96(RSP); \
	LDP	ThreadContext_X+176(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+112(RSP); \
	LDP	ThreadContext_X+192(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+128(RSP); \
	LDP	ThreadContext_X+208(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_X8+144(RSP); \
	MOVD	ThreadContext_X+224(ctx), R0; \
	WORD	$0xf90073e0; \
	LDP	ThreadContext_X+232(ctx), (R0, R1); \
	WORD	$0xf90077e0; \
	MOVD	R1, EXC_FRAME_X28+16(RSP); \
	MOVD	ThreadContext_SP(ctx), R0; \
	MOVD	R0, EXC_FRAME_SP_EL0(RSP); \
	LDP	ThreadContext_ELR(ctx), (R0, R1); \
	STP	(R0, R1), EXC_FRAME_ELR_SPSR(RSP); \
	FP_RESTORE(ctx, ThreadContext_FPSR, ThreadContext_FPCR, ThreadContext_V, R0); \
	FP_SAVE(RSP, EXC_FRAME_FPSR, EXC_FRAME_FPCR, EXC_FRAME_V, R0)
