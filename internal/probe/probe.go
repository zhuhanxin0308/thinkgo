// Package probe provides bounded execution shared by health and deploy checks.
package probe

import "context"

// Outcome reports whether a check completed or its result could not be observed.
type Outcome uint8

const (
	Completed Outcome = iota
	Busy
	Canceled
)

// TryRun takes a slot without blocking and waits for the result or cancellation.
// The caller checks for cancellation before calling and defines its own panic policy.
// A running check retains its slot after cancellation until it exits. If it exits
// without returning (runtime.Goexit), the caller receives aborted instead.
func TryRun[T any](ctx context.Context, slots chan struct{}, aborted T, check func() T) (T, Outcome) {
	var zero T
	select {
	case slots <- struct{}{}:
	default:
		return zero, Busy
	}

	results := make(chan T, 1)
	go func() {
		result := aborted
		defer func() {
			<-slots
			results <- result
		}()
		result = check()
	}()
	select {
	case result := <-results:
		return result, Completed
	case <-ctx.Done():
		return zero, Canceled
	}
}
