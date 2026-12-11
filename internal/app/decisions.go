package app

import "sync"

// decisions are the goroutines that act on an owner's vote (an errand's
// first message) or tell the owner what waits for one (a repository's
// question to a node). Stop waits for them before the store closes; one
// asked for once the stop began starts none, since a WaitGroup must not grow
// from zero while Stop waits on it.
type decisions struct {
	mu      sync.Mutex
	stopped bool
	wg      sync.WaitGroup
}

// Go runs f on a goroutine Stop waits for. It reports false, running
// nothing, once Stop began.
func (d *decisions) Go(f func()) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return false
	}
	d.wg.Go(f)
	return true
}

// Stop refuses new decisions and waits for those running.
func (d *decisions) Stop() {
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	d.wg.Wait()
}
