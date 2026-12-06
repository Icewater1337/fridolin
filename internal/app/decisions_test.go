package app

import (
	"sync"
	"sync/atomic"
	"testing"
)

// A vote that comes in while the stop waits for an earlier one starts
// nothing, so the WaitGroup never grows from zero while Stop waits on it
// (with a bare WaitGroup, main's CI saw "race detected during execution of
// test" in every test running then).
func TestDecisionsStartNoneOnceTheStopBegan(t *testing.T) {
	t.Parallel()
	for range 200 {
		var d decisions
		var running, after atomic.Int32
		var stopped atomic.Bool
		release := make(chan struct{})
		d.Go(func() { running.Add(1); <-release })
		var votes sync.WaitGroup
		for range 4 {
			votes.Go(func() {
				d.Go(func() {
					if stopped.Load() {
						after.Add(1)
					}
				})
			})
		}
		go close(release)
		d.Stop()
		stopped.Store(true)
		votes.Wait()
		if d.Go(func() {}) {
			t.Fatal("Go started a decision after Stop")
		}
		if n := after.Load(); n != 0 {
			t.Fatalf("%d decisions ran after Stop returned", n)
		}
	}
}
