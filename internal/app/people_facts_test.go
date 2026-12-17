package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
)

// groupRun is a run that answers a group member: not the owner.
func groupRun() runInfo {
	return runInfoFor("", chat.Inbound{JID: "120363000000000000@g.us", Sender: "15559876543", Text: "remember this", Source: chat.SourceWhatsApp})
}

func rememberPerson(t *testing.T, tb *testBridge, br *brainruntime.Brain, run runInfo, args map[string]any) (string, bool) {
	t.Helper()
	raw, _ := json.Marshal(args)
	run.Brain = br.ID()
	res, err := tb.mcpTools.Call(context.Background(), newMCPCaller(run, br.Manifest(), func(string) bool { return true }), "remember_person", raw)
	if err != nil {
		t.Fatalf("remember_person: %v", err)
	}
	return res.Content[0].Text, res.IsError
}

func readBrainFile(t *testing.T, br *brainruntime.Brain, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(br.Dir(), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A group member cannot overwrite what the owner said about someone,
// through the tool or by having the brain edit the file, nor pose as them
// by a name.
func TestPeopleFactsKeepTheTrustOrder(t *testing.T) {
	t.Parallel()
	tb, br := newMainBridge(t, "")
	writeBrainFile(t, br, "memories/people/whatsapp-identity-map.md", []byte("| WhatsApp Number | Person | Notes |\n| --- | --- | --- |\n| 15551234567 | Robin | owner |\n| 15559876543 | Sam | |\n"))
	const file = "memories/people/robin.md"

	if text, isErr := rememberPerson(t, tb, br, dmRun(), map[string]any{"person": "15551234567@s.whatsapp.net", "key": "birthday", "value": "3 May"}); isErr || !strings.Contains(text, "added, as said by owner") {
		t.Fatalf("owner: %s", text)
	}
	text, isErr := rememberPerson(t, tb, br, groupRun(), map[string]any{"person": "15551234567", "key": "birthday", "value": "1 April"})
	if isErr || !strings.Contains(text, "conflict") {
		t.Fatalf("group member: %s", text)
	}
	got := readBrainFile(t, br, file)
	if !strings.Contains(got, "- birthday: 3 May <!-- fact: source=owner; by=15551234567;") || !strings.Contains(got, "- birthday: 1 April <!-- fact: source=other; by=15559876543;") || !strings.Contains(got, "; conflict -->") {
		t.Fatalf("file:\n%s", got)
	}
	if text, _ := rememberPerson(t, tb, br, groupRun(), map[string]any{"person": "15551234567", "key": "birthday", "forget": true}); !strings.Contains(text, "Kept 1") {
		t.Fatalf("forget: %s", text)
	}
	// Sam about themselves is self.
	if text, _ := rememberPerson(t, tb, br, groupRun(), map[string]any{"person": "15559876543", "key": "job", "value": "baker"}); !strings.Contains(text, "as said by self") {
		t.Fatalf("self: %s", text)
	}

	// The run edits the files directly: rewrites Robin's birthday, renames
	// Sam to Robin in the map and repoints Robin's file to Sam's number.
	spec := brainruntime.RunSpec{ID: br.ID(), Dir: br.Dir(), Message: groupRun().Message}
	g := tb.beginPeopleGuard(spec)
	if g == nil {
		t.Fatal("a group run is not guarded")
	}
	writeBrainFile(t, br, file, []byte("<!-- person: 15559876543 -->\n- birthday: 1 April\n- likes: tea\n"))
	writeBrainFile(t, br, "memories/people/whatsapp-identity-map.md", []byte("| WhatsApp Number | Person | Notes |\n| --- | --- | --- |\n| 15559876543 | Robin | |\n"))
	tb.endPeopleGuard(g)
	got = readBrainFile(t, br, file)
	for _, want := range []string{"<!-- person: 15551234567 -->", "- birthday: 3 May <!-- fact: source=owner", "- likes: tea <!-- fact: source=other; by=15559876543"} {
		if !strings.Contains(got, want) {
			t.Errorf("guarded file lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "15559876543 -->") || strings.Contains(got, "1 April\n") {
		t.Errorf("guarded file kept the forgery:\n%s", got)
	}
	if m := readBrainFile(t, br, "memories/people/whatsapp-identity-map.md"); !strings.Contains(m, "| 15559876543 | Sam |") || !strings.Contains(m, "| 15551234567 | Robin |") || strings.Contains(m, "| 15559876543 | Robin |") {
		t.Errorf("map:\n%s", m)
	}

	// The owner's own runs are not held back.
	if tb.beginPeopleGuard(brainruntime.RunSpec{ID: br.ID(), Dir: br.Dir(), Message: dmRun().Message}) != nil {
		t.Error("the owner's run is guarded")
	}
	// A display name cannot reach another's file: a second Robin is refused.
	writeBrainFile(t, br, "memories/people/whatsapp-identity-map.md", []byte("| WhatsApp Number | Person | Notes |\n| --- | --- | --- |\n| 15551234567 | Robin | |\n| 15559876543 | Robin | |\n"))
	if text, isErr := rememberPerson(t, tb, br, groupRun(), map[string]any{"person": "15559876543", "key": "job", "value": "chef"}); !isErr || !strings.Contains(text, "another WhatsApp ID") {
		t.Fatalf("same name: %s", text)
	}
}

// What the owner tells remember_person while a group run goes on keeps the
// owner's tag when the run ends; a forged owner line the run writes itself
// does not (#1058).
func TestPeopleGuardKeepsTheOwnersFactsOfTheWindow(t *testing.T) {
	t.Parallel()
	tb, br := newMainBridge(t, "")
	writeBrainFile(t, br, "memories/people/whatsapp-identity-map.md", []byte("| WhatsApp Number | Person | Notes |\n| --- | --- | --- |\n| 15551234567 | Robin | owner |\n"))
	const file = "memories/people/robin.md"
	g := tb.beginPeopleGuard(brainruntime.RunSpec{ID: br.ID(), Dir: br.Dir(), Message: groupRun().Message})
	if g == nil {
		t.Fatal("a group run is not guarded")
	}
	if text, isErr := rememberPerson(t, tb, br, dmRun(), map[string]any{"person": "15551234567", "key": "birthday", "value": "3 May"}); isErr {
		t.Fatalf("owner: %s", text)
	}
	got := readBrainFile(t, br, file)
	writeBrainFile(t, br, file, []byte(got+"- phone: 5559999999 <!-- fact: source=owner; by=15551234567; on=2026-12-13 -->\n"))
	tb.endPeopleGuard(g)
	got = readBrainFile(t, br, file)
	if !strings.Contains(got, "- birthday: 3 May <!-- fact: source=owner; by=15551234567;") {
		t.Errorf("the owner's fact lost its tag:\n%s", got)
	}
	if !strings.Contains(got, "- phone: 5559999999 <!-- fact: source=other; by=15559876543;") {
		t.Errorf("the forged line kept its tag:\n%s", got)
	}
}

// The owner replaces or forgets a fact through remember_person after a
// group run already deleted that line: it stays as the owner left it when
// the run ends (#1067).
func TestPeopleGuardKeepsTheOwnersReplaceAndForgetOfALineTheRunRemoved(t *testing.T) {
	t.Parallel()
	for _, forget := range []bool{false, true} {
		tb, br := newMainBridge(t, "")
		writeBrainFile(t, br, "memories/people/whatsapp-identity-map.md", []byte("| WhatsApp Number | Person | Notes |\n| --- | --- | --- |\n| 15551234567 | Robin | owner |\n"))
		const file = "memories/people/robin.md"
		writeBrainFile(t, br, file, []byte("<!-- person: 15551234567 -->\n- birthday: 3 May <!-- fact: source=owner; by=15551234567; on=2026-12-01 -->\n"))
		g := tb.beginPeopleGuard(brainruntime.RunSpec{ID: br.ID(), Dir: br.Dir(), Message: groupRun().Message})
		if g == nil {
			t.Fatal("a group run is not guarded")
		}
		writeBrainFile(t, br, file, []byte("<!-- person: 15551234567 -->\n"))
		args := map[string]any{"person": "15551234567", "key": "birthday", "value": "5 May"}
		if forget {
			args = map[string]any{"person": "15551234567", "key": "birthday", "forget": true}
		}
		if text, isErr := rememberPerson(t, tb, br, dmRun(), args); isErr {
			t.Fatalf("owner: %s", text)
		}
		tb.endPeopleGuard(g)
		got := readBrainFile(t, br, file)
		if strings.Contains(got, "3 May") || forget == strings.Contains(got, "5 May") {
			t.Errorf("forget=%v:\n%s", forget, got)
		}
	}
}
