package outbound

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/store"
)

// timedLink records each text it sends and when.
type timedLink struct {
	texts []string
	at    []time.Time
}

func (l *timedLink) SendMessage(_ context.Context, _, text string) error {
	l.texts = append(l.texts, text)
	l.at = append(l.at, time.Now())
	return nil
}

func (l *timedLink) SendPoll(context.Context, string, string, []string, int, func(string)) (string, error) {
	return "", nil
}
func (l *timedLink) SendFile(context.Context, string, chat.File) error { return nil }
func (l *timedLink) Connected() <-chan struct{}                        { return nil }

// The parts of a reply go out in order, pace apart; a delivery resuming
// mid-reply sends its first part at once (#1116).
func TestOutboxPacesTheParts(t *testing.T) {
	const pace = 300 * time.Millisecond
	s, err := store.Open(filepath.Join(t.TempDir(), "bridge.db"), "error")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	parts := []store.OutboxPart{{Text: "a"}, {Text: "b"}, {Text: "c"}}
	for _, tc := range []struct {
		name string
		next int
		want []string
	}{
		{"from the start", 0, []string{"a", "b", "c"}},
		{"resumed", 1, []string{"b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				link := &timedLink{}
				o := NewPausedOutbox(s, func() Link { return link }, pace, func(context.Context, store.OutboxRow) error { return nil })
				started := time.Now()
				r := &store.OutboxRow{Chat: "1@s.whatsapp.net", Parts: parts, NextPart: tc.next}
				if err := o.deliver(context.Background(), r); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(link.texts, tc.want) {
					t.Fatalf("sent %v, want %v", link.texts, tc.want)
				}
				for i, at := range link.at {
					if got, want := at.Sub(started), time.Duration(i)*pace; got != want {
						t.Errorf("part %d went out after %v, want %v", i, got, want)
					}
				}
			})
		})
	}
}
