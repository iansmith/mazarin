package proc

import (
	"go/ast"
	"testing"
)

// MAZ-246. Only the UART's soft IRQ ring has a producer. A registration for
// any other interrupt succeeds, and its owner then waits for an event that
// never comes. Registration must decide by the UART's interrupt number alone
// and fail for everything else.
func TestOnlyTheUartCanHaveASoftIRQSlot(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	fd := k.funcs["RegisterSoftIRQSlotKsyscall"]
	if fd == nil {
		t.Fatalf("RegisterSoftIRQSlotKsyscall not found")
	}
	seen := map[string]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			seen[id.Name] = true
		}
		return true
	})
	if !seen["uartIRQNum"] {
		t.Errorf("RegisterSoftIRQSlotKsyscall does not look at uartIRQNum")
	}
	// Each of these names an interrupt source whose ring nothing fills.
	for _, other := range []string{"AllDevices", "TimerVirtualIRQ", "BlockVirtualIRQ"} {
		if seen[other] {
			t.Errorf("RegisterSoftIRQSlotKsyscall accepts an interrupt from %s", other)
		}
	}
}
