package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestUpdates(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "bridge.db"))
	ctx := context.Background()
	first, err := s.AddUpdate(ctx, Update{Brain: "core", Kind: "agent", Source: "fix-bugs", Text: "fixed two"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddUpdate(ctx, Update{Kind: "fride", Source: "FrIDE #12", Text: "done", Link: "https://github.com/o/r/pull/1", Alert: true}); err != nil {
		t.Fatal(err)
	}
	got, unread, err := s.Updates(ctx, 10)
	if err != nil || unread != 2 || len(got) != 2 || got[0].Source != "FrIDE #12" || !got[0].Alert || got[1].Text != "fixed two" || got[1].At.IsZero() {
		t.Fatalf("updates: %+v %d %v", got, unread, err)
	}
	if err := s.ReadUpdates(ctx, first); err != nil {
		t.Fatal(err)
	}
	got, unread, _ = s.Updates(ctx, 1)
	if unread != 1 || len(got) != 1 || got[0].Read {
		t.Fatalf("after reading the first: %+v %d", got, unread)
	}
	// Only the newest MaxUpdates stay.
	for range MaxUpdates {
		if _, err := s.AddUpdate(ctx, Update{Kind: "brain", Text: "ping"}); err != nil {
			t.Fatal(err)
		}
	}
	got, _, _ = s.Updates(ctx, MaxUpdates+10)
	if len(got) != MaxUpdates || got[len(got)-1].Text != "ping" {
		t.Fatalf("kept %d, oldest %q", len(got), got[len(got)-1].Text)
	}
}
