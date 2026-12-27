// cleanup.go - Shepherd page cleanup on exit (Linux exit_mmap() equivalent)
//
// When the last thread of a shepherd exits, CleanupShepherdPages reclaims all
// physical pages owned by that shepherd. It walks the whole userspace half of
// the page table (L0→L3) bottom-up, releases every process-owned leaf page and
// then the page-table pages (L3, L2, L1 tables and the L0 root). The page table
// is the record of what the process has mapped, so no VA list is needed.
//
// Release goes through PageDescriptor refcounting: releasePageByPA decrements
// RefCount and returns the page to the buddy allocator only when it reaches
// zero, so shared pages are handled correctly.
//
// Design reference: design/MEMORY_OVERHAUL.md Stage 4

package kmem

import (
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/proc"
	"unsafe"
)

// CleanupShepherdPages frees all physical pages belonging to the given shepherd.
// l0PA is the physical address of the shepherd's L0 page table. The caller has
// already done the TLB shootdown for the shepherd's ASID.
//
// PD_FILE_BACKED pages are not released: they are dual-mapped with a handler
// shepherd that still has a live PTE, and handleFlushReply releases them once
// the handler finishes flushing.
func CleanupShepherdPages(shepherdID proc.ShepherdId, l0PA uintptr) {
	if l0PA == 0 {
		return // No page table allocated (e.g., shepherd that never ran)
	}

	// CRITICAL: On x86_64, the current CR3 may still point to the
	// dying shepherd's page table (syscall entry doesn't change CR3). The walk
	// frees the shepherd's L0/PDPT pages — if CR3 still points to them, any TLB
	// miss after the free would walk through freed/reused pages → triple fault.
	// Switch to the kernel's own page table before freeing anything.
	// (ARM64 is immune: TTBR0 is user-only, kernel runs on TTBR1.)
	savedL0PA := readCurrentL0PA()
	kernelL0PA := GetKernelL0PA()
	if savedL0PA != kernelL0PA {
		SwitchTTBR0WithASID(kernelL0PA, 0)
	}

	walkAndFreePageTablePages(l0PA)
}

// releasePTPage frees a page-table page. It first clears PD_PINNED, because a
// process page table built on the kernel worker has its PT pages typed
// PageKernelPT (pfContextShepherdID==0) and therefore auto-pinned by
// SetPageDescriptor. This is safe only for page-table pages reached by walking
// a *process* L0: on ARM64 those are entirely process-private (TTBR0 is
// user-only), and on x86_64 the walk skips kernel-shared L1 entries
// (platformIsSharedKernelL1). Leaf frames are released via releasePageByPA,
// which still honors PD_PINNED, so pinned leaves (framebuffer, constraint
// shared block) stay protected.
func releasePTPage(pa uintptr) bool {
	if desc := GetPageDescriptor(pa); desc != nil {
		ClearPageDescriptorFlags(desc, PD_PINNED)
	}
	return releasePageByPA(pa)
}

// ReleaseKernelHeapFrame frees the frame of a kernel heap page that has just been
// unmapped by ReleaseKernelPage. Like all kernel frames it is pinned, and
// ReleasePageByPA would keep it for good. A frame of any other type stays.
// Returns true if the frame was freed.
func ReleaseKernelHeapFrame(pa uintptr) bool {
	desc := GetPageDescriptor(pa)
	if desc == nil || desc.Type != PageKernelHeap {
		return false
	}
	ClearPageDescriptorFlags(desc, PD_PINNED)
	return releasePageByPA(pa)
}

// ReleasePageByPA decrements the refcount for the physical page at pa and
// frees it back to the buddy allocator when refcount reaches zero.
// Returns true if the page was freed.
// Safe to call for PAs outside the pool (returns false).
func ReleasePageByPA(pa uintptr) bool {
	return releasePageByPA(pa)
}

// releasePageByPA is the internal implementation of ReleasePageByPA.
// Also used by walkAndFreePageTablePages for PT page cleanup.
func releasePageByPA(pa uintptr) bool {
	desc := GetPageDescriptor(pa)
	if desc == nil {
		return false // Not in pool (diplomat-mapped, MMIO, or out of range)
	}
	// MAZ-15: the whole check→decrement→clear sequence runs under
	// pageDescLock. This path runs PREEMPTIBLE on thread 0 (deferred shepherd
	// cleanup); without the lock, a syscall's RefCount++ on the same
	// descriptor could interleave into the middle of the plain int16 RMW and
	// be lost — freeing a page that is still mapped elsewhere. The lock is
	// dropped before BuddyFreeTyped (lock order: never buddy inside
	// pageDescLock).
	pageDescLock.Lock()
	if desc.RefCount <= 0 {
		pageDescLock.Unlock()
		// Bug B family diagnostic: caller asked us to release a page whose
		// RefCount is already 0 (or negative, meaning a prior decrement
		// underflowed). Either: (a) something released this page already
		// without removing the caller's PTE, (b) a race where two threads
		// both saw RefCount=1 and both decremented past 0. Either is a
		// real bug we want to catch. Log loudly with type/owner/flags so
		// we can correlate against the share-and-release flow.
		// Criticalf (not Errf): this runs UNDER schedulerLock during shepherd
		// cleanup. Errf routes through the soft-IRQ console ring, which yields to
		// the scheduler (SaveThread0AndYield → schedulerLock.Lock) and deadlocks
		// re-entrantly. Criticalf polls the UART directly — no yield, no re-lock.
		klog.Criticalf("[kmem:UNDERFLOW]", " pa=%x refCount=%d type=%d owner=%d flags=%x\n",
			uint64(pa), int(desc.RefCount), int(desc.Type), int(desc.Owner), uint64(desc.Flags))
		return false // Already freed or untracked
	}
	if desc.Flags&PD_PINNED != 0 {
		pageDescLock.Unlock()
		return false // Pinned system pages (e.g. constraint shared block) are never freed
	}

	// Safety guard: file-backed pages are dual-mapped. The handler's PTE must be
	// removed first (done by handleFlushReply, which clears PD_FILE_BACKED before
	// calling ReleasePageByPA). Any other caller releasing a FILE_BACKED page has
	// a stale handler PTE → corruption. Block the free and log the site.
	if desc.Flags&PD_FILE_BACKED != 0 {
		pageDescLock.Unlock()
		klog.Criticalf("[kmem]", " BLOCKED: premature release of FILE_BACKED page pa=%x owner=%d\n",
			uint64(pa), int(desc.Owner))
		return false
	}

	desc.RefCount--
	if desc.RefCount > 0 {
		pageDescLock.Unlock()
		return false // Still referenced (shared IPC page, etc.)
	}

	// RefCount reached zero — capture type/order, clear the descriptor inline
	// while pageDescLock is still held, then release the lock before the buddy
	// free.
	pageType := desc.Type
	order := int(desc.Order)
	desc.PA = 0
	desc.Type = 0
	desc.Owner = 0
	desc.RefCount = 0
	desc.Order = 0
	desc.Flags = 0
	pageDescLock.Unlock()

	BuddyFreeTyped(pa, order, pageType)
	return true
}

// walkAndFreePageTablePages walks the userspace half of the L0→L3 page table
// hierarchy bottom-up, releasing every process-owned leaf page and then the
// intermediate page-table pages (L3, L2, L1 tables and the L0 root). Shared or
// mapped-in frames (framebuffer, constraint block) are skipped silently: they
// have RefCount<=0 or PD_PINNED, and routing them through releasePageByPA would
// spam the UNDERFLOW detector.
//
// Returns the total number of PT pages freed.
func walkAndFreePageTablePages(l0PA uintptr) int {
	freed := 0

	l0VA := paToVA(l0PA)
	if l0VA == 0 {
		return 0
	}

	// Walk only the userspace half:
	//   ARM64:        all 512 L0 entries (TTBR0 is entirely userspace)
	//   x86_64: only 256 entries (upper half [256-511] is kernel)
	maxEntry := platformUserL0MaxEntry()

	for i := 0; i < maxEntry; i++ {
		l0e := *(*uint64)(unsafe.Pointer(l0VA + uintptr(i)*8))
		if !pteIsValid(l0e) {
			continue
		}

		l1PA := pteExtractPA(l0e)
		l1VA := paToVA(l1PA)
		if l1VA == 0 {
			continue
		}

		for j := 0; j < 512; j++ {
			l1e := *(*uint64)(unsafe.Pointer(l1VA + uintptr(j)*8))
			if !pteIsValid(l1e) {
				continue
			}
			if isBlockEntry(l1e, 1) {
				continue // 1GB block mapping (should not appear in userspace)
			}
			// On x86_64, L0[0]'s L1 table has an entry shared with the
			// kernel (PDPT[1]). It points to kernel PD/PT pages used by ALL
			// shepherds. Freeing them destroys kernel mappings and causes
			// triple faults.
			if i == 0 && platformIsSharedKernelL1(j) {
				continue
			}

			l2PA := pteExtractPA(l1e)
			l2VA := paToVA(l2PA)
			if l2VA == 0 {
				continue
			}

			for k := 0; k < 512; k++ {
				l2e := *(*uint64)(unsafe.Pointer(l2VA + uintptr(k)*8))
				if !pteIsValid(l2e) {
					continue
				}
				if isBlockEntry(l2e, 2) {
					continue // 2MB block mapping (kernel huge page, skip)
				}

				l3PA := pteExtractPA(l2e)
				l3VA := paToVA(l3PA)
				if l3VA != 0 {
					for l := 0; l < 512; l++ {
						l3ep := (*uint64)(unsafe.Pointer(l3VA + uintptr(l)*8))
						l3e := *l3ep
						if pteIsValid(l3e) {
							leafPA := pteExtractPA(l3e)
							desc := GetPageDescriptor(leafPA)
							if desc != nil && (desc.Flags&PD_FILE_BACKED) != 0 {
								continue // Handler still holds PTE; defer to handleFlushReply
							}
							// Free only process-owned leaves (see the function doc).
							if desc == nil || desc.RefCount <= 0 || (desc.Flags&PD_PINNED) != 0 {
								continue
							}
							// [MAZ-195] Unmap BEFORE release: never free a page
							// while any address space — even this dying one —
							// still holds a valid PTE to it. Skipped entries
							// (FILE_BACKED, shared/pinned) stay intact: their
							// pages are not released here, and handleFlushReply
							// owns the FILE_BACKED lifecycle. TLB is already
							// covered by the per-ASID shootdown before cleanup;
							// the dsbSY per table below makes the zero-stores
							// visible before the table itself is released.
							*l3ep = 0
							releasePageByPA(leafPA)
						}
					}
					dsbSY()
				}

				// Free the L3 page table page itself.
				if zeroParentAndRelease(l2VA, k, l3PA) {
					freed++
				}
			}
			dsbSY()
			// Free the L2 page table page itself.
			if zeroParentAndRelease(l1VA, j, l2PA) {
				freed++
			}
		}
		dsbSY()
		// Free the L1 page table page itself. LOAD-BEARING precondition:
		// the caller must have switched TTBR0/CR3 off this table first
		// (both callers do). On x86_64 zeroing a live L0 entry here would
		// otherwise be an instant triple fault on the next TLB miss; a future
		// caller that skips the switch is the hazard.
		if zeroParentAndRelease(l0VA, i, l1PA) {
			freed++
		}
	}
	dsbSY()
	// Free the L0 root page itself (no parent entry to clear).
	if releasePTPage(l0PA) {
		freed++
	}

	return freed
}

// zeroParentAndRelease clears the parent PTE at parentVA[idx] and then
// releases the child page-table page it pointed to, reporting whether the
// page was freed. [MAZ-195] The zero comes first so no freed table page is
// ever reachable through a live PTE — the same invariant as the leaf
// zeroing in the walk above, and it applies even when releasePTPage
// declines to free (the parent table is itself torn down moments later).
// Callers batch visibility with one dsbSY per table.
func zeroParentAndRelease(parentVA uintptr, idx int, childPA uintptr) bool {
	*(*uint64)(unsafe.Pointer(parentVA + uintptr(idx)*8)) = 0
	return releasePTPage(childPA)
}
