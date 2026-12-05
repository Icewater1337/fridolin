package selfheal

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSignatureIgnoresIDs(t *testing.T) {
	a := Signature(SourceCI, "Run 4711 failed at /tmp/build-abc123/x.go: HTTP 502")
	b := Signature(SourceCI, "run 9 failed at /var/y/z.go: http 503")
	if a != b {
		t.Errorf("%q != %q", a, b)
	}
	if a == Signature(SourceScheduledRun, "run 4711 failed at /tmp/build-abc123/x.go: HTTP 502") {
		t.Error("another source is another kind")
	}
}

func TestRunbookLearnsAndLooksUp(t *testing.T) {
	dir := t.TempDir()
	rb := NewRunbook(dir)
	if _, ok, _ := rb.Lookup(SourceCI, "flaky test 12"); ok {
		t.Fatal("found an entry in an empty runbook")
	}
	now := time.Now()
	if isNew, err := rb.Learn(SourceCI, "flaky test 12", "rerun_ci", "gh run rerun --failed", now); !isNew || err != nil {
		t.Fatalf("new %v %v", isNew, err)
	}
	if isNew, _ := rb.Learn(SourceCI, "flaky test 99", "rerun_ci", "gh run rerun --failed", now); isNew {
		t.Error("the same kind of failure counted as new")
	}
	e, ok, _ := NewRunbook(dir).Lookup(SourceCI, "flaky test 7") // a fresh handle reads the file
	if !ok || e.Action != "rerun_ci" || e.Successes != 2 {
		t.Errorf("entry %+v %v", e, ok)
	}
}

func TestRunbookSuggestionsAreNotes(t *testing.T) {
	rb := NewRunbook(t.TempDir())
	if n, _ := rb.Suggest("allowlist", "gh pr view", "read-only", time.Now()); !n {
		t.Error("first suggestion not new")
	}
	if n, _ := rb.Suggest("allowlist", "gh pr view", "read-only", time.Now()); n {
		t.Error("a suggestion twice")
	}
}

func TestRunbookNewerVersionIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "runbook.json"), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunbook(dir).Learn("s", "t", "a", "f", time.Now()); err == nil {
		t.Error("overwrote a newer runbook")
	}
}

func TestSuggestAllowlistOnlyLogs(t *testing.T) {
	dir := t.TempDir()
	rb, st := NewRunbook(dir), NewStore(dir)
	for range 2 {
		if err := SuggestAllowlist(rb, st, "gh pr view", "read-only", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	recs, _ := st.All()
	if len(recs) != 1 || recs[0].Action != "suggest_allowlist" || recs[0].Outcome != OutcomeDryRun {
		t.Errorf("records %+v", recs)
	}
}
