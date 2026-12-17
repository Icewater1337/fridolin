package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/sched"
)

// What nobody asked for goes to the app's Updates tab, not the owner's
// WhatsApp chat (#1062): a scheduled agent's report, and what a brain
// sends through /send. A failure goes there too, and while no browser
// subscribed to the app's pushes, to WhatsApp as well. Reading the tab
// clears its unread count.
func TestUpdatesTakeWhatNobodyAsked(t *testing.T) {
	t.Parallel()
	runs := fakeRuns(t)
	h := newHarness(t, "")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
		{Name: "inbox", When: "every 6h", Prompt: "Check the inbox folder.", Report: manifest.ReportAlways},
		{Name: "scrape", When: "daily 21:00", Command: &manifest.ScheduleCommand{Node: "laptop", Argv: []string{"/Users/you/bin/scrape.sh"}}},
	}})

	if w := h.Do("POST", "/api/schedules/main/inbox/run", nil); w.Code != http.StatusOK {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	r := h.waitRunEnded("main", "inbox", 1)
	if r.Status != sched.StatusOK || !r.Sent || r.SentTo != sentToUpdates {
		t.Errorf("the run: %+v", r)
	}
	u := h.WaitUpdate("Check the inbox folder.")
	if u.Kind != updateAgent || u.Source != "inbox" || u.Brain != "main" || u.Link != updateRunsLink || u.Alert || u.Read {
		t.Errorf("the report's update: %+v", u)
	}
	if sent := h.SentTo(harnessDM); len(sent) != 0 {
		t.Errorf("the report went to WhatsApp: %q", sent)
	}
	if p := runs()[len(runs())-1].Prompt; !strings.Contains(p, "the owner's Updates tab in the Fridolin app") {
		t.Errorf("the run is not told where its report goes:\n%s", p)
	}

	// A brain's progress ping through /send.
	tok, revoke := h.b.runTokens.mintRun(runInfo{Brain: "main", ID: "r1", Chat: harnessDM})
	defer revoke()
	w := h.Script("POST", "/send", `{"jid":"`+harnessDM+`","text":"Halfway through the inbox."}`, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) })
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"updates":true`) {
		t.Fatalf("/send: %d %s", w.Code, w.Body.String())
	}
	if u := h.WaitUpdate("Halfway through the inbox."); u.Kind != updateBrain || u.Source != "main" {
		t.Errorf("the ping's update: %+v", u)
	}
	// A script's /send keeps its contract: WhatsApp.
	if w := h.Script("POST", "/send", `{"jid":"`+harnessDM+`","text":"The parcel is out."}`); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "updates") {
		t.Fatalf("a script's /send: %d %s", w.Code, w.Body.String())
	}
	h.WaitSent(harnessDM, "The parcel is out.")

	// A failure: in Updates as an alert, and in WhatsApp, which nothing
	// else would reach while the app has no push subscription.
	if w := h.Do("POST", "/api/schedules/main/scrape/run", nil); w.Code != http.StatusOK {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	h.waitRunEnded("main", "scrape", 1)
	if u := h.WaitUpdate("Scheduled agent *scrape* (brain main) failed"); !u.Alert {
		t.Errorf("the failure's update: %+v", u)
	}
	h.WaitSent(harnessDM, "Scheduled agent *scrape* (brain main) failed")
	for _, s := range h.SentTo(harnessDM) {
		if strings.Contains(s, "inbox") || strings.Contains(s, "Halfway") {
			t.Errorf("WhatsApp got %q", s)
		}
	}

	all := h.Updates()
	if all.Unread != 3 || len(all.Items) != 3 {
		t.Fatalf("updates: %+v", all)
	}
	if w := h.Do("POST", "/api/app/updates/read", map[string]int64{"upto": all.Items[0].ID}); w.Code != http.StatusOK {
		t.Fatalf("read: %d %s", w.Code, w.Body.String())
	}
	if after := h.Updates(); after.Unread != 0 || !after.Items[2].Read {
		t.Errorf("after reading: %+v", after)
	}
}

// notifications "whatsapp" rolls it back: the brain's news goes to the
// owner's chat as before, and the Updates tab stays empty.
func TestUpdatesSwitchedOffPerBrain(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Notifications: manifest.NotificationsWhatsApp})
	tok, revoke := h.b.runTokens.mintRun(runInfo{Brain: "main", ID: "r1", Chat: harnessDM})
	defer revoke()
	w := h.Script("POST", "/send", `{"jid":"`+harnessDM+`","text":"Halfway through the inbox.","alert":true}`, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) })
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "updates") {
		t.Fatalf("/send: %d %s", w.Code, w.Body.String())
	}
	h.WaitSent(harnessDM, "Halfway through the inbox.")
	if u := h.Updates(); len(u.Items) != 0 || u.Unread != 0 {
		t.Errorf("updates: %+v", u)
	}
}
