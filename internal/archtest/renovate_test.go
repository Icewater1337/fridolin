package archtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// managerFilePatterns are the regexes of every managerFilePatterns list in
// .github/renovate.json5, written there as "/regex/" strings.
func managerFilePatterns(t *testing.T, json5 string) []*regexp.Regexp {
	t.Helper()
	item := regexp.MustCompile(`^\s*("(?:[^"\\]|\\.)*")\s*,?`)
	var res []*regexp.Regexp
	for _, part := range strings.Split(json5, "managerFilePatterns:")[1:] {
		rest, ok := strings.CutPrefix(strings.TrimSpace(part), "[")
		if !ok {
			t.Fatalf("managerFilePatterns is not followed by a list: %.40q", part)
		}
		for {
			m := item.FindStringSubmatch(rest)
			if m == nil {
				break
			}
			rest = rest[len(m[0]):]
			s, err := strconv.Unquote(m[1])
			if err != nil {
				t.Fatalf("managerFilePatterns item %s: %v", m[1], err)
			}
			if len(s) < 2 || s[0] != '/' || s[len(s)-1] != '/' {
				t.Fatalf("managerFilePatterns item %q is not a /regex/", s)
			}
			res = append(res, regexp.MustCompile(s[1:len(s)-1]))
		}
		if !strings.HasPrefix(strings.TrimSpace(rest), "]") {
			t.Fatalf("managerFilePatterns list does not end after its strings: %.40q", rest)
		}
	}
	return res
}

// TestRenovatePinsAreWatched fails when a tracked file pins a version under
// a "# renovate:" comment that no managerFilePatterns of the regex manager
// matches: Renovate then never bumps it (fridolin#1091, fride.Dockerfile).
func TestRenovatePinsAreWatched(t *testing.T) {
	root := moduleRoot(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git to list the tracked files")
	}
	data, err := os.ReadFile(filepath.Join(root, ".github", "renovate.json5"))
	if err != nil {
		t.Fatal(err)
	}
	pats := managerFilePatterns(t, string(data))
	if len(pats) == 0 {
		t.Fatal("no managerFilePatterns in .github/renovate.json5")
	}
	// Only a comment that starts its line: docs that quote one do not count.
	out, err := exec.Command("git", "-C", root, "grep", "-lIE", `^[[:space:]]*#[[:space:]]*renovate:`).Output()
	if err != nil {
		t.Fatalf("git grep: %v (no tracked file with a # renovate: comment, or not a git checkout)", err)
	}
	for _, f := range strings.Fields(string(out)) {
		matched := false
		for _, p := range pats {
			matched = matched || p.MatchString(f)
		}
		if !matched {
			t.Errorf("%s has a # renovate: comment but no managerFilePatterns in .github/renovate.json5 matches it", f)
		}
	}
}
