package probe

import (
	"context"
	"runtime"
	"testing"
	"testing/synctest"
)

func TestTryRunReleasesSlotBeforeCompletion(t *testing.T) {
	slots := make(chan struct{}, 1)
	value, outcome := TryRun(t.Context(), slots, "aborted", func() string { return "value" })
	if outcome != Completed || value != "value" || len(slots) != 0 {
		t.Fatalf("normal callback: result=%q outcome=%v occupied=%d", value, outcome, len(slots))
	}
	value, outcome = TryRun(t.Context(), slots, "aborted", func() string {
		runtime.Goexit()
		return "unreachable"
	})
	if outcome != Completed || value != "aborted" || len(slots) != 0 {
		t.Fatalf("Goexit callback: result=%q outcome=%v occupied=%d", value, outcome, len(slots))
	}
}

func TestTryRunRetainsSlotAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started, finish := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-finish:
			default:
				close(finish)
			}
		}()
		stopped := make(chan Outcome, 1)
		go func() {
			_, outcome := TryRun(ctx, slots, 0, func() int {
				close(started)
				<-finish
				return 1
			})
			stopped <- outcome
		}()
		<-started
		cancel()
		if outcome := <-stopped; outcome != Canceled || len(slots) != 1 {
			t.Fatalf("abandoned callback: outcome=%v occupied=%d", outcome, len(slots))
		}
		value, outcome := TryRun(t.Context(), slots, 0, func() int { return 2 })
		if outcome != Busy || value != 0 {
			t.Fatalf("saturated call: result=%d outcome=%v", value, outcome)
		}
		close(finish)
		synctest.Wait()
		value, outcome = TryRun(t.Context(), slots, 0, func() int { return 3 })
		if outcome != Completed || value != 3 || len(slots) != 0 {
			t.Fatalf("reused slot: result=%d outcome=%v occupied=%d", value, outcome, len(slots))
		}
	})
}
