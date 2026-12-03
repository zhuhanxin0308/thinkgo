package responseend_test

import (
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/responseend"
)

func TestSlotPreservesOriginalOwnerAndCompletion(t *testing.T) {
	var slot responseend.Slot
	owner, other := new(responseend.Key), new(responseend.Key)
	if got := slot.Take(owner); got != nil {
		t.Fatalf("zero-value slot returned %v", got)
	}
	slot.Bind(nil, "unowned")
	slot.Bind(owner, "original")
	slot.Bind(owner, "duplicate")
	slot.Bind(other, "replacement")
	if got := slot.Take(nil); got != nil {
		t.Fatalf("nil key received %v", got)
	}
	if got := slot.Take(other); got != nil {
		t.Fatalf("non-owning host received %v", got)
	}
	if got := slot.Take(owner); got != "original" {
		t.Fatalf("owner received %v, want original completion", got)
	}
	if got := slot.Take(owner); got != nil {
		t.Fatalf("consumed completion returned again: %v", got)
	}

	slot.Bind(other, 17)
	if got := slot.Take(owner); got != nil {
		t.Fatalf("previous owner received a later completion: %v", got)
	}
	if got := slot.Take(other); got != 17 {
		t.Fatalf("new owner received %#v, want newly bound int", got)
	}
}

func TestSlotConcurrentTakeHasOneWinner(t *testing.T) {
	var slot responseend.Slot
	owner := new(responseend.Key)
	completion := &struct{ status int }{status: 204}
	slot.Bind(owner, completion)

	const observers = 32
	start := make(chan struct{})
	results := make(chan any, observers)
	for range observers {
		go func() {
			<-start
			results <- slot.Take(owner)
		}()
	}
	close(start)

	winners := 0
	for range observers {
		got := <-results
		switch got {
		case completion:
			winners++
		case nil:
		default:
			t.Fatalf("unexpected terminal observation: %#v", got)
		}
	}
	if winners != 1 {
		t.Fatalf("one completion should have exactly one consumer, got %d", winners)
	}
}
