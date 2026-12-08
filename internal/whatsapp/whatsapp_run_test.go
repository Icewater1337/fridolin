package whatsapp

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunConnectLoopRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		var attempts []time.Duration
		RunConnectLoop(ctx, func() error {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 8 {
				return nil
			}
			return errors.New("network unavailable")
		})
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second, 75 * time.Second, 155 * time.Second, 275 * time.Second, 395 * time.Second}
		if !reflect.DeepEqual(attempts, want) {
			t.Fatalf("connect attempts = %v, want %v", attempts, want)
		}
	})
}

func TestRunConnectLoopCancellation(t *testing.T) {
	t.Run("before first attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		RunConnectLoop(ctx, func() error { t.Fatal("connected after cancellation"); return nil })
	})
	t.Run("during retry wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts := 0
			done := make(chan struct{})
			go func() {
				defer close(done)
				RunConnectLoop(ctx, func() error { attempts++; return errors.New("network unavailable") })
			}()
			synctest.Wait()
			cancel()
			<-done
			if attempts != 1 {
				t.Fatalf("connect attempts = %d, want 1", attempts)
			}
		})
	})
}

// A scheduled reconnect whose dial fails tries again (#968): it used to
// call Connect once and leave the bridge offline until restarted.
func TestConnectAfterRetriesFailedConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		wa := &Client{ctx: ctx, cancel: cancel, reconnect: func() error {
			attempts++
			if attempts == 1 {
				return errors.New("dial tcp: no route to host")
			}
			return nil
		}}
		wa.connectAfter(time.Millisecond)
		time.Sleep(time.Hour)
		synctest.Wait()
		if attempts != 2 {
			t.Fatalf("connect attempts = %d, want 2", attempts)
		}
	})
}

// A deliberate disconnect, or a newer schedule, ends the retries: no
// reconnect after a disconnect, and never two loops at once.
func TestConnectAfterRetriesStop(t *testing.T) {
	fail := errors.New("dial tcp: no route to host")
	t.Run("disconnect", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			attempts := 0
			wa := &Client{ctx: ctx, cancel: cancel, reconnect: func() error { attempts++; return fail }}
			wa.connectAfter(time.Millisecond)
			time.Sleep(time.Second) // the first attempt failed; the loop waits
			synctest.Wait()
			cancel()
			time.Sleep(time.Hour)
			synctest.Wait()
			if attempts != 1 {
				t.Fatalf("connect attempts = %d after the disconnect, want 1", attempts)
			}
		})
	})
	t.Run("a newer schedule", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var tries []string
			wa := &Client{ctx: ctx, cancel: cancel}
			wa.reconnect = func() error { tries = append(tries, "old"); return fail }
			wa.connectAfter(time.Millisecond)
			time.Sleep(time.Second)
			synctest.Wait()
			wa.reconnect = func() error { tries = append(tries, "new"); return nil }
			wa.connectAfter(time.Millisecond)
			time.Sleep(time.Hour)
			synctest.Wait()
			if want := []string{"old", "new"}; !reflect.DeepEqual(tries, want) {
				t.Fatalf("connect attempts = %v, want %v", tries, want)
			}
		})
	})
}
