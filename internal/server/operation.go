package server

import (
	"context"
	"sync"
	"time"
)

// Bound admission even for callers (e.g. PATCH/DELETE) without a deadline.
const maxOperationWait = 2 * time.Minute

type operationGates struct {
	mu       sync.Mutex
	byID     map[string]*operationGate
	readers  map[string]int
	deleting map[string]bool
}

type operationGate struct {
	token chan struct{}
	users int // holder and waiters; drop the entry when the last user leaves
}

// AcquireOperation pins a registration against configuration changes and deletion
// on this repository instance (shared by Service and the workload runtime).
// Acquire before reading the target or taking a workload gate/DB connection.
// Cancellation bounds admission only: the holder must defer release until its
// local result is recorded. Ordinary reads and SSH observation callbacks don't enter.
func (r *Repository) AcquireOperation(ctx context.Context, id string) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, maxOperationWait)
	defer cancel()

	g := &r.operations
	g.mu.Lock()
	if g.deleting[id] {
		g.mu.Unlock()
		return nil, deletionBusy()
	}
	e := g.byID[id]
	if e == nil {
		if g.byID == nil {
			g.byID = make(map[string]*operationGate)
		}
		e = &operationGate{token: make(chan struct{}, 1)}
		g.byID[id] = e
	}
	e.users++
	g.mu.Unlock()
	drop := func() {
		g.mu.Lock()
		e.users--
		if e.users == 0 {
			delete(g.byID, id)
		}
		g.mu.Unlock()
	}
	select {
	case <-wait.Done():
		drop()
		return nil, wait.Err()
	case e.token <- struct{}{}:
		release := func() { <-e.token; drop() }
		// A token and cancellation can become ready together.
		if err := wait.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}
