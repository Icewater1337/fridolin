package selfheal

import (
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
)

// Engine is what a detector calls: it logs each failure and repair
// attempt and says what to do. It does no repair itself.
type Engine struct {
	Store *Store
	Cfg   func() config.SelfHealConfig
	Now   func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Failure logs one occurrence of the failure key, described by text, and
// says what to do. In mode "log" it logs what it would do and answers Off,
// so the caller behaves as before; in mode "off" it logs nothing.
func (e *Engine) Failure(key, source, text string) Decision {
	cfg := e.Cfg()
	if cfg.Mode != "on" && cfg.Mode != "log" {
		return Decision{Step: Off, Reason: "self-heal is off"}
	}
	now := e.now()
	_ = e.Store.Add(Record{Time: now, Key: key, Source: source, Action: "failure", Outcome: OutcomeFailed, Detail: text})
	hist, _ := e.Store.History(key)
	d := Decide(cfg, text, hist, now)
	switch {
	case cfg.Mode == "log":
		_ = e.Store.Add(Record{Time: now, Key: key, Source: source, Action: stepName(d.Step), Outcome: OutcomeDryRun, Detail: d.Reason})
		return Decision{Step: Off, Reason: "log mode"}
	case d.Step == Escalate:
		_ = e.Store.Add(Record{Time: now, Key: key, Source: source, Action: "escalate", Outcome: OutcomeOK, Detail: d.Reason})
	}
	return d
}

// Attempt logs a repair attempt and its outcome.
func (e *Engine) Attempt(key, source, action, outcome, detail string) {
	_ = e.Store.Add(Record{Time: e.now(), Key: key, Source: source, Action: action, Outcome: outcome, Detail: detail})
}

// Resolved logs that key works again, if it was failing: what came
// before then no longer counts towards its limits.
func (e *Engine) Resolved(key, source string) {
	if m := e.Cfg().Mode; m != "on" && m != "log" {
		return
	}
	if hist, _ := e.Store.History(key); len(hist) > 0 && hist[len(hist)-1].Action != "resolved" {
		e.Attempt(key, source, "resolved", OutcomeOK, "")
	}
}

func stepName(s Step) string {
	switch s {
	case Repair:
		return "would_repair"
	case Wait:
		return "would_wait"
	case Escalate:
		return "would_escalate"
	case Off:
	}
	return "off"
}
