package claudecli

import (
	"context"
	"errors"
	"sync"
	"time"
)

// A live session is one interactive Claude Code process a brain keeps
// running, which the bridge wakes with each message (docs/BRAINS.md,
// "Live session"). The message reaches it through a Claude Code channel:
// the session's MCP server (fridolin mcp --live) asks the bridge for the
// next event and passes it on as a channel notification. The end of its
// turn, and its answer, come back through the session's Stop hook. The
// Hub is where the bridge's side of that meets the two.

// LiveEvent is one message for the session: Content is what the model
// reads, Meta the attributes of its <channel> tag (names of letters,
// digits and underscores).
type LiveEvent struct {
	Content string            `json:"content"`
	Meta    map[string]string `json:"meta,omitempty"`
}

// LiveAnswer is how a turn ended: its last text, and Failed, the CLI's
// error ("rate_limit", "server_error", …), when it ended on an API error
// instead of an answer (Claude Code's StopFailure hook, or the bridge
// seeing the error on the session's screen).
type LiveAnswer struct {
	Text   string
	Failed string
}

// ErrLiveBusy is a turn started while another one is under way.
var ErrLiveBusy = errors.New("the live session is busy with another turn")

// ErrLiveFull is an event the session's channel has no room for.
var ErrLiveFull = errors.New("the live session is not taking events")

// LiveHub passes one session's events to its MCP server and its turn's end
// back. It serves one turn at a time.
type LiveHub struct {
	events chan LiveEvent

	mu   sync.Mutex
	turn chan LiveAnswer // the armed turn's answer; nil without one
	want string          // the "turn" meta of the event delivered for it
	seen bool            // the session showed its model read that event

	connected     chan struct{}
	connectedOnce sync.Once
}

// NewLiveHub makes the hub of a session.
func NewLiveHub() *LiveHub {
	return &LiveHub{events: make(chan LiveEvent, 4), connected: make(chan struct{})}
}

// Connected closes once the session's MCP server first asked for events,
// which shows the CLI started it.
func (h *LiveHub) Connected() <-chan struct{} { return h.connected }

// Next waits up to wait for the next event for the session's MCP server.
// It returns false when there is none by then, or ctx ends.
func (h *LiveHub) Next(ctx context.Context, wait time.Duration) (LiveEvent, bool) {
	h.connectedOnce.Do(func() { close(h.connected) })
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case ev := <-h.events:
		return ev, true
	case <-t.C:
	case <-ctx.Done():
	}
	return LiveEvent{}, false
}

// Begin arms the next turn and returns the channel its answer comes on.
// Call it before Deliver, so that an answer cannot come before anyone
// waits for it. End disarms it.
func (h *LiveHub) Begin() (<-chan LiveAnswer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn != nil {
		return nil, ErrLiveBusy
	}
	h.turn = make(chan LiveAnswer, 1)
	h.want, h.seen = "", false
	return h.turn, nil
}

// Abort disarms the turn Begin armed, when it ended some other way.
func (h *LiveHub) Abort() {
	h.mu.Lock()
	h.turn = nil
	h.mu.Unlock()
}

// Deliver queues ev for the session's MCP server. Its "turn" meta is what
// Ack must name for the armed turn to take a Stop.
func (h *LiveHub) Deliver(ev LiveEvent) error {
	h.mu.Lock()
	if h.turn != nil {
		h.want = ev.Meta["turn"]
	}
	h.mu.Unlock()
	select {
	case h.events <- ev:
		return nil
	default:
		return ErrLiveFull
	}
}

// Ack says the session's model has read the event of turn. Next cannot say
// so: the MCP server's long poll takes an event the moment it is delivered,
// whatever the model is doing.
func (h *LiveHub) Ack(turn string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn != nil && turn != "" && turn == h.want {
		h.seen = true
	}
}

// End is the session's Stop (or StopFailure) hook: the model finished a
// turn, as a says. It reports whether a turn waited for it; a stop nobody
// waits for, such as one a background task caused, is not an answer. A
// turn whose event the model has not read yet (no Ack) is not waiting: the
// stop is the previous turn's late output.
func (h *LiveHub) End(a LiveAnswer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turn == nil || !h.seen {
		return false
	}
	h.turn <- a
	h.turn = nil
	return true
}
