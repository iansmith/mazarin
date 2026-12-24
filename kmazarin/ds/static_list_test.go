package ds

import (
	"reflect"
	"testing"
)

// slotElem has the kinds of field main.Thread has: scalars of several sizes, a
// slice and a register array.
type slotElem struct {
	id      int32
	flag    bool
	pending uint64
	buf     []byte
	regs    [40]uint64
	last    uint8
}

func (e *slotElem) Id() int32 { return e.id }

// oddElem has no alignment and a size that is not a multiple of 8.
type oddElem struct{ b [11]byte }

func (e *oddElem) Id() int32 { return int32(e.b[0]) }

func dirtySlotElem() slotElem {
	e := slotElem{id: 7, flag: true, pending: ^uint64(0), buf: []byte("left over"), last: 9}
	for i := range e.regs {
		e.regs[i] = uint64(i) + 1
	}
	return e
}

func newSlotList(capacity, reserved int) *StaticList[*slotElem, slotElem] {
	l := &StaticList[*slotElem, slotElem]{Data: make([]slotElem, capacity), InUse: make([]bool, capacity)}
	l.InitReserved(reserved)
	return l
}

// MAZ-228: an element starts zero, whatever the last owner of its slot left,
// and whatever is written to the slot between its release and its next use.
func TestAllocateReturnsAZeroElement(t *testing.T) {
	l := newSlotList(4, 1)
	idx, e := l.Allocate()
	*e = dirtySlotElem()
	l.Release(idx)
	e.pending = 5 // a late write by the old owner

	again, e2 := l.Allocate()
	if again != idx {
		t.Fatalf("Allocate gave slot %d, want the released slot %d", again, idx)
	}
	if !reflect.DeepEqual(*e2, slotElem{}) {
		t.Errorf("Allocate returned an element with old state: %+v", *e2)
	}

	*e2 = dirtySlotElem()
	l.Pluck(again)
	if _, e3 := l.Allocate(); !reflect.DeepEqual(*e3, slotElem{}) {
		t.Errorf("Allocate after Pluck returned an element with old state: %+v", *e3)
	}
}

// Handing out one slot must not touch the slots beside it.
func TestAllocateClearsOnlyItsSlot(t *testing.T) {
	l := &StaticList[*oddElem, oddElem]{Data: make([]oddElem, 3), InUse: make([]bool, 3)}
	full := oddElem{}
	for i := range full.b {
		full.b[i] = 0xff
	}
	for i := range l.Data {
		l.Data[i] = full
	}
	l.InUse[0] = true
	if idx, e := l.Allocate(); idx != 1 || *e != (oddElem{}) {
		t.Errorf("Allocate = slot %d %v, want slot 1, zero", idx, *e)
	}
	if l.Data[0] != full || l.Data[2] != full {
		t.Errorf("Allocate changed a neighbour: %v", l.Data)
	}
}

// A reserved slot is handed out by ReservedSet, and starts zero like the
// others. A second ReservedSet must leave the owner's state alone.
func TestReservedSetGivesAZeroElementOnce(t *testing.T) {
	l := newSlotList(4, 2)
	e := l.ReservedGet(1)
	*e = dirtySlotElem()
	l.ReservedSet(1)
	if !reflect.DeepEqual(*e, slotElem{}) {
		t.Errorf("ReservedSet left old state: %+v", *e)
	}
	want := dirtySlotElem()
	*e = want
	l.ReservedSet(1)
	if !reflect.DeepEqual(*e, want) {
		t.Errorf("ReservedSet on a slot in use changed it: %+v", *e)
	}
}
