package nodeproto

import (
	"strings"
	"testing"
)

func TestBrainStartParamsCheck(t *testing.T) {
	t.Parallel()
	ok := BrainStartParams{Brain: "personal", Folder: "/Users/you/Personal", Args: []string{"--dangerously-skip-permissions", "--settings", "{}"},
		MCPArgs: []string{"mcp", "--run", "r", "--live"}, Env: []string{"TZ=Europe/Zurich"}, Token: "tok", API: "https://core.example.ts.net"}
	if err := ok.Check(); err != nil {
		t.Fatalf("good params: %v", err)
	}
	bad := map[string]func(p *BrainStartParams){
		"brain id":          func(p *BrainStartParams) { p.Brain = "../x" },
		"relative folder":   func(p *BrainStartParams) { p.Folder = "Personal" },
		"no args":           func(p *BrainStartParams) { p.Args = nil },
		"value first":       func(p *BrainStartParams) { p.Args = []string{"x", "--y"} },
		"no token":          func(p *BrainStartParams) { p.Token = " " },
		"token with space":  func(p *BrainStartParams) { p.Token = "a b" },
		"api scheme":        func(p *BrainStartParams) { p.API = "file:///etc" },
		"env not key=value": func(p *BrainStartParams) { p.Env = []string{"=x"} },
		"NUL in an arg":     func(p *BrainStartParams) { p.Args = []string{"--x", "a\x00b"} },
		"too many args":     func(p *BrainStartParams) { p.Args = append([]string{"--x"}, make([]string, maxBrainArgs)...) },
		"settings too long": func(p *BrainStartParams) { p.Args = []string{"--settings", strings.Repeat("x", maxBrainSettings+1)} },
	}
	for name, change := range bad {
		p := ok
		p.Args = append([]string(nil), ok.Args...)
		change(&p)
		if p.Check() == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestBrainFileName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", ".", "..", "../x", "a/b", `a\b`, "a\x00b"} {
		if (BrainFileParams{Name: name}).CheckName() == nil {
			t.Errorf("%q passed", name)
		}
	}
	if err := (BrainFileParams{Name: "voice 1.ogg", Data: []byte("x")}).CheckName(); err != nil {
		t.Error(err)
	}
	if (BrainFileParams{Name: "x", Data: make([]byte, MaxBrainFileChunk+1)}).CheckName() == nil {
		t.Error("an oversized part passed")
	}
}

// Full access alone does not open the brain methods: exec or terminal has
// to be approved too, as the brain on its node widens them.
func TestBrainMethodsNeedFullAccessAndExecOrTerminal(t *testing.T) {
	t.Parallel()
	exec := &ExecCap{Allow: []ExecRule{{Name: "git"}}}
	term := &WorkstationCap{Roots: []string{"/Users/you"}}
	cases := []struct {
		name string
		caps Capabilities
		want bool
	}{
		{"nothing", Capabilities{}, false},
		{"full access alone", Capabilities{FullAccess: true}, false},
		{"exec without full access", Capabilities{Exec: exec}, false},
		{"full access and exec", Capabilities{FullAccess: true, Exec: exec}, true},
		{"full access and terminal", Capabilities{FullAccess: true, Terminal: term}, true},
	}
	for _, c := range cases {
		for _, m := range BrainMethods {
			if got := c.caps.Allows(m); got != c.want {
				t.Errorf("%s: Allows(%s) = %v, want %v", c.name, m, got, c.want)
			}
		}
	}
}
