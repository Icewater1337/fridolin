package prompt

import (
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/history"
)

// A core run with FrIDE's tools is told that code goes to FrIDE, and sees
// FrIDE's news in the history as FrIDE's; a delegated run is not told.
func TestFrideRule(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	news := history.Entry{TS: "2026-10-20T11:59:00Z", From: "fride", Text: "❓ *FrIDE #1* asks", Type: history.Out, Via: "fride"}
	in := Input{Now: now, BrainID: "core", CodeToFride: true, History: []history.Entry{news},
		Message: chat.Inbound{JID: "15551234567@s.whatsapp.net", Sender: "15551234567", Text: "the no-results one"}}
	p := Build(in)
	if !strings.Contains(p, FrideRule) || !strings.Contains(p, MachinesRule) {
		t.Error("a rule is missing")
	}
	if !strings.Contains(p, `"from":"FrIDE (its news, relayed by the bridge)"`) {
		t.Errorf("FrIDE's news reads as someone else's:\n%s", p)
	}
	in.Message.Source = chat.SourceDelegate
	if p := Build(in); strings.Contains(p, FrideRule) || strings.Contains(p, MachinesRule) {
		t.Error("a delegated run is told the rules")
	}
	in.Message.Source, in.CodeToFride = "", false
	if p := Build(in); strings.Contains(p, FrideRule) || strings.Contains(p, MachinesRule) {
		t.Error("a run without the tools is told the rules")
	}
}

// A core run with FrIDE's tools is told the FrIDE instances, what each is
// for, as JSON; one with none configured, or a delegated run, is not.
func TestFrideInstancesNote(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	in := Input{Now: now, BrainID: "core", CodeToFride: true,
		FrideInstances: []FrideInstanceNote{{Name: "work", Description: "work <repositories>", Repos: []string{"https://gitlab.example.com/group/app.git"}}},
		Message:        chat.Inbound{JID: "15551234567@s.whatsapp.net", Sender: "15551234567", Text: "fix the login"}}
	p := Build(in)
	want := "<fride_instances>\n" + FrideInstancesNote + "\n" + `{"name":"work","description":"work \u003crepositories>","repos":["https://gitlab.example.com/group/app.git"]}` + "\n</fride_instances>"
	if !strings.Contains(p, want) {
		t.Errorf("the instances are missing:\n%s", p)
	}
	in.FrideInstances = nil
	if strings.Contains(Build(in), "<fride_instances>") {
		t.Error("told of instances there are none of")
	}
	in.FrideInstances = []FrideInstanceNote{{Name: "work"}}
	in.Message.Source = chat.SourceDelegate
	if strings.Contains(Build(in), "<fride_instances>") {
		t.Error("a delegated run is told the instances")
	}
}

// A full-access core brain is told so, with the nodes, and not that the
// allowlist is all it has; a follow-up turn of a live session is not told again.
func TestFullAccessMachinesRule(t *testing.T) {
	in := Input{Now: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC), BrainID: "personal", CodeToFride: true, FullAccess: []string{"mac-mini"},
		Message: chat.Inbound{JID: "15551234567@s.whatsapp.net", Sender: "15551234567", Text: "restart Parsec"}}
	p := Build(in)
	if !strings.Contains(p, "mac-mini") || !strings.Contains(p, "sh -c") || strings.Contains(p, "as that machine's allowlist allows it") || strings.Contains(p, MachinesRule) {
		t.Errorf("full access rule:\n%s", p)
	}
	in.FullAccess = nil
	if p := Build(in); !strings.Contains(p, MachinesRule) || strings.Contains(p, "full access") {
		t.Error("a normal core brain changed")
	}
	in.FullAccess, in.Live = []string{"mac-mini"}, LiveFollow
	if p := Build(in); strings.Contains(p, "<machines_rule>") {
		t.Error("a follow turn repeats the rules")
	}
}
