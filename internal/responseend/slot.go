// Package responseend carries a host-owned terminal observation without rooting the response in a handler.
package responseend

import "sync/atomic"

// Key is the non-zero-sized identity token of one HTTP host.
type Key struct{ _ byte }

type entry struct {
	key   *Key
	state any
}

// Slot carries at most one completion, consumed only by its original host.
type Slot struct{ entry atomic.Pointer[entry] }

func (s *Slot) Bind(key *Key, state any) {
	if key != nil {
		s.entry.CompareAndSwap(nil, &entry{key, state})
	}
}

func (s *Slot) Take(key *Key) any {
	e := s.entry.Load()
	if e == nil || e.key != key || !s.entry.CompareAndSwap(e, nil) {
		return nil
	}
	return e.state
}
