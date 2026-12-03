package brain

import (
	"log"
	"slices"
	"strconv"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/history"
)

// Edits and deletions of WhatsApp messages a brain has received. A message
// deleted for everyone must not be answered, nor stay in the history,
// which brain backups copy to Drive. An edit of a message that waits
// replaces its text; once a run has acted on a message, starting another
// could repeat what it did (book the table twice), so the edit only goes
// into the history for the next run to see. An answer a run finished
// before the deletion, which waits in the outbox for the connection, still
// goes out: the outbox does not know which message it answers.

// Change applies an edit or a deletion to the brain's queue: a waiting
// message gets the new text or is dropped, and a run for a message that
// was deleted is stopped, so it sends nothing. It reports whether the
// message was still waiting, which no run has read yet, and for an edit
// of one, the message as edited.
func (br *Brain) Change(c chat.Change) (waiting bool, edited *Inbound) {
	br.mu.Lock()
	var gone []Inbound
	q := br.laneFor(c.Chat)
	for i, p := range q.pending {
		if !p.Changes(c) {
			continue
		}
		waiting = true
		next, ed, keep := changed(p, c)
		edited = ed
		if keep {
			q.pending[i] = next
		} else {
			gone = append(gone, p)
			q.pending = append(q.pending[:i], q.pending[i+1:]...)
		}
		break
	}
	var stop *brainRun
	if cur := q.current; !waiting && cur != nil && cur.msg.Changes(c) {
		// A run cannot take back what it read; one whose whole message
		// was deleted is stopped. Part of an album deleted, it goes on.
		if _, _, keep := cur.msg.ApplyChange(c); c.Kind == chat.ChangeRevoke && !keep {
			stop = cur
		}
	}
	br.mu.Unlock()
	Dropped(gone)
	if stop != nil {
		// Not waiting for it to end: this runs on whatsmeow's event
		// goroutine, and a stopped run sends nothing anyway.
		log.Printf("brain %s: the message in %s it was answering was deleted; stopping the run", br.id, c.Chat)
		br.interruptRun(stop)
	}
	return waiting, edited
}

// changed is m, which waits for a run, with c applied: for an edit also
// the part edited, as edited; keep is false when nothing is left of m.
func changed(m Inbound, c chat.Change) (next Inbound, edited *Inbound, keep bool) {
	next, _, keep = m.ApplyChange(c)
	if keep && c.Kind == chat.ChangeEdit {
		if j := slices.IndexFunc(next.ownParts(), func(p Inbound) bool { return c.Names(p.Inbound) }); j >= 0 {
			part := next.ownParts()[j]
			edited = &part
		}
	}
	return next, edited, keep
}

// handed is a message a reload took out of a retired brain's queue, until
// requeue hands it on (Manager.handover); gone once it was deleted.
type handed struct {
	m    Inbound
	gone bool
}

// handOver lists ms, what from had waiting, as being handed on, under
// each of its chat's IDs, so that ChangeHandedOver finds them while from
// stops (fridolin#901). requeue takes each out again.
func (bm *Manager) handOver(from *Brain, ms []Inbound) []*handed {
	hs := make([]*handed, len(ms))
	bm.handoverMu.Lock()
	defer bm.handoverMu.Unlock()
	if bm.handover == nil {
		bm.handover = map[string][]*handed{}
	}
	for i, m := range ms {
		hs[i] = &handed{m: m}
		for _, id := range from.input.Chats(m.Inbound) {
			bm.handover[id] = append(bm.handover[id], hs[i])
		}
	}
	return hs
}

// takeHandedOver takes h out of the list of messages being handed on and
// returns it as it is now; ok is false for one deleted meanwhile.
func (bm *Manager) takeHandedOver(h *handed) (m Inbound, ok bool) {
	bm.handoverMu.Lock()
	defer bm.handoverMu.Unlock()
	bm.dropHandedLocked(h)
	return h.m, !h.gone
}

// dropHandedLocked removes h from every chat's list. handoverMu is held.
func (bm *Manager) dropHandedLocked(h *handed) {
	for id, hs := range bm.handover {
		if i := slices.Index(hs, h); i >= 0 {
			hs = slices.Delete(hs, i, i+1)
			if len(hs) == 0 {
				delete(bm.handover, id)
			} else {
				bm.handover[id] = hs
			}
		}
	}
}

// ChangeHandedOver applies c to a message a retired brain is handing on
// to the brain that takes its chat now, as Brain.Change does to one that
// waits: deleted, it is dropped and not answered; edited, it goes on with
// the new text. It reports whether it found the message, and for an edit
// the message as edited.
func (bm *Manager) ChangeHandedOver(c chat.Change) (found bool, edited *Inbound) {
	bm.handoverMu.Lock()
	var gone []Inbound
	for _, id := range []string{c.Chat, c.ChatAlt} {
		i := slices.IndexFunc(bm.handover[id], func(h *handed) bool { return h.m.Changes(c) })
		if id == "" || i < 0 {
			continue
		}
		h := bm.handover[id][i]
		found = true
		next, ed, keep := changed(h.m, c)
		edited = ed
		if keep {
			h.m = next
		} else {
			h.gone = true
			gone = append(gone, h.m)
			bm.dropHandedLocked(h)
		}
		break
	}
	bm.handoverMu.Unlock()
	Dropped(gone)
	return found, edited
}

// RecordChange writes c into the brain's history. A deletion takes the
// message's line out. An edit of a message still waiting, edited, replaces
// its line, since that is what the run will read; after a run read it,
// the edit is added as an event instead, after the line the run acted on,
// so only when the history holds that line.
// A message deleted after a run read it (not waiting) leaves an event too,
// so the next run knows why it no longer sees what it answered.
func (br *Brain) RecordChange(c chat.Change, waiting bool, edited *Inbound) {
	is := func(e history.Entry) bool {
		return e.ID == c.Target && e.Type == history.In && e.From == c.Sender &&
			(e.Chat == c.Chat || (c.ChatAlt != "" && e.Chat == c.ChatAlt))
	}
	var n int
	var err error
	switch {
	case c.Kind == chat.ChangeRevoke:
		n, err = br.rewriteHistory(c.Target, is, func(history.Entry) *history.Entry { return nil })
	case edited != nil:
		n, err = br.rewriteHistory(c.Target, is, func(e history.Entry) *history.Entry {
			e.Text = chat.HistoryText(edited.TextWithQuote(), edited.Media)
			return &e
		})
	default:
		// Noted only after the line of the message a run read. One the
		// history never held stays out: a one-time code the OTP guard
		// caught, which its sender corrects, say, or a message the
		// debouncer dropped.
		held, err := br.holdsEntry(c.Target, is)
		if err != nil {
			log.Printf("brain %s: could not look for the edited message in %s in the history: %v", br.id, c.Chat, err)
		}
		if held {
			br.AppendHistory(c.Chat, c.Sender, "edited a message to: "+strconv.Quote(c.Text), history.Event)
		}
		return
	}
	if err != nil {
		log.Printf("brain %s: could not apply the %s of a message in %s to the history: %v", br.id, c.Kind, c.Chat, err)
		return
	}
	if c.Kind == chat.ChangeRevoke && n > 0 && !waiting {
		br.AppendHistory(c.Chat, c.Sender, "deleted a message they had sent", history.Event)
	}
}

// rewriteHistory serializes file rewrites with append and outbox delivery.
func (br *Brain) rewriteHistory(id string, match func(history.Entry) bool, replace func(history.Entry) *history.Entry) (int, error) {
	br.historyMu.Lock()
	defer br.historyMu.Unlock()
	return history.Rewrite(br.root, id, match, replace)
}

func (br *Brain) holdsEntry(id string, match func(history.Entry) bool) (bool, error) {
	br.historyMu.Lock()
	defer br.historyMu.Unlock()
	return history.HoldsEntry(br.root, id, match)
}
