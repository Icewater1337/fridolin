package usedfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readCall(file string) string {
	return `{"message":{"content":[{"type":"tool_use","input":{"file_path":"/x/` + file + `"}}]}}` + "\n"
}

func noEnv(string) string { return "" }

func TestNamesInToolCalls(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	write(t, p, strings.Join([]string{
		`{"message":{"content":[{"type":"tool_use","input":{"command":"cp 'My Scan (2).PDF' /tmp/out.zip; ls *.jpg"}}]}}`,
		`{"message":{"content":[{"type":"text","text":"see only-said.pdf"}]}}`,
		`{"message":{"content":[{"type":"tool_use","input":{"file_path":"/x/Mu` + "\u0308" + `ller.pdf."}}]}}`,
		`{"payload":{"type":"function_call","arguments":"{\"command\":[\"open\",\"a/b.docx\"]}"}}`,
		`{"half":"type":"tool_use`,
	}, "\n"))
	used := map[string]bool{}
	if err := namedIn(p, used); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"My Scan (2).pdf", "out.zip", "Müller.pdf", "b.docx"} {
		if !used[Word(name)] {
			t.Errorf("%s (%s) does not count as used: %v", name, Word(name), used)
		}
	}
	for _, name := range []string{"only-said.pdf", "Scan.pdf"} {
		if used[Word(name)] {
			t.Errorf("%s counts as used", name)
		}
	}
}

func TestInOwnerSessions(t *testing.T) {
	home := t.TempDir()
	since := time.Now().Add(-time.Hour)
	if used, err := InOwnerSessions(t.Context(), since, home, noEnv); err == nil {
		t.Errorf("without any sessions: %v", used)
	}
	write(t, filepath.Join(home, ".claude", "projects", "-x", "a.jsonl"), readCall("Report Q3.pdf"))
	write(t, filepath.Join(home, ".claude", "projects", "-x", "s1", "subagents", "b.jsonl"), readCall("deep.pdf"))
	write(t, filepath.Join(home, ".claude", "projects", "-x", "notes.txt"), readCall("no-transcript.pdf"))
	write(t, filepath.Join(home, ".codex", "sessions", "2026", "r.jsonl"), `{"payload":{"type":"function_call","arguments":"{\"cmd\":\"open codex.pdf\"}"}}`+"\n")
	old := filepath.Join(home, ".claude", "projects", "-y", "old.jsonl")
	write(t, old, readCall("long-ago.pdf"))
	if err := os.Chtimes(old, since.Add(-time.Hour), since.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	check := func(what string, getenv func(string) string, want ...string) {
		t.Helper()
		used, err := InOwnerSessions(t.Context(), since, home, getenv)
		if err != nil || len(used) != len(want) {
			t.Errorf("%s: %v, %v, want %q", what, used, err, want)
		}
		for _, w := range want {
			if !used[w] {
				t.Errorf("%s: %s does not count as used: %v", what, w, used)
			}
		}
	}
	check("both", noEnv, "q3.pdf", "deep.pdf", "codex.pdf")

	// Claude Code's folder elsewhere: named in the environment, or behind a
	// link.
	other := filepath.Join(t.TempDir(), "claude")
	write(t, filepath.Join(other, "projects", "-z", "c.jsonl"), readCall("elsewhere.pdf"))
	check("CLAUDE_CONFIG_DIR", func(name string) string { return map[string]string{"CLAUDE_CONFIG_DIR": other}[name] }, "elsewhere.pdf", "codex.pdf")
	projects := filepath.Join(home, ".claude", "projects")
	if err := os.RemoveAll(projects); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "projects"), projects); err != nil {
		t.Skip("no links here:", err)
	}
	check("a link", noEnv, "elsewhere.pdf", "codex.pdf")

	// A link to a drive that is away: Codex's sessions alone do not tell.
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	if used, err := InOwnerSessions(t.Context(), since, home, noEnv); err == nil {
		t.Errorf("a link that leads nowhere: %v", used)
	}
}

func TestSessionsThatCannotBeReadAreAnError(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, ".claude", "projects", "-x", "a.jsonl")
	write(t, p, readCall("a.pdf"))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(p); err == nil {
		t.Skip("this user reads every file")
	}
	if used, err := InOwnerSessions(t.Context(), time.Now().Add(-time.Hour), home, noEnv); err == nil {
		t.Errorf("%v", used)
	}
}
