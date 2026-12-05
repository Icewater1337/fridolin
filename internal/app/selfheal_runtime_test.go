package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// TestSelfHealRetriesAFailedScheduledRun: with self-heal on, a failed run
// is retried after a backoff and the owner is told nothing until the
// repair has failed too.
func TestSelfHealRetriesAFailedScheduledRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"selfheal":{"max_attempts":1,"backoff_seconds":1}}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	if w := h.Do("PUT", "/api/schedules/main/scout", map[string]any{"when": "every 6h", "prompt": "Scout the repos.", "report": "dashboard"}); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	h.WaitFor("the agent", func() bool { return len(h.schedules().Agents) == 1 })
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
	n := len(h.SentTo(harnessDM))
	if r := h.runAgentNow("main", "scout", 1); r.Status != "failed" || r.Sent {
		t.Fatalf("the failed run must not tell the owner yet: %+v", r)
	}
	// The retry fails too, and the attempt limit is 1: now the owner hears.
	h.WaitFor("the failure told after the repair failed", func() bool { return len(h.SentTo(harnessDM)) > n })
	var out struct {
		Mode    string
		Records []selfheal.Record
	}
	w := h.Do("GET", "/api/selfheal", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range out.Records {
		got = append(got, r.Action+":"+r.Outcome)
	}
	for _, want := range []string{"failure:failed", "retry:started", "retry:failed", "escalate:ok"} {
		if !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("the log lacks %q: %v", want, got)
		}
	}
}
