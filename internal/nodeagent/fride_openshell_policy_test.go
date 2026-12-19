package nodeagent

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// An instance's OpenShell policy enforces every endpoint (OpenShell's
// default, audit, would only log), maps the webhook to the host, and
// grants git push and GitHub API writes for the instance's own
// repositories only.
func TestOpenshellPolicy(t *testing.T) {
	t.Parallel()
	ids := []nodeproto.FrideIdentity{{ID: "gh", Kind: "github", Host: "github.com"}, {ID: "lab", Host: "git.example.com:8443"}}
	rules, err := frideInstanceRules(47001, ids, []string{"*.example.org"}, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := openshellPolicy(rules, []string{"https://github.com/owner/app.git", "git@github.com:owner/lib.git", "https://git.example.com:8443/x/y.git"})
	if err != nil {
		t.Fatal(err)
	}
	var doc openshellPolicyDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != 1 || doc.Landlock["compatibility"] != "hard_requirement" || slices.Contains(doc.Filesystem.ReadWrite, "/") {
		t.Errorf("policy header: %+v", doc)
	}
	if len(doc.Network) != len(rules) {
		t.Errorf("%d network policies for %d rules", len(doc.Network), len(rules))
	}
	eps := map[string]openshellEndpoint{}
	for name, np := range doc.Network {
		if strings.HasPrefix(name, "_provider_") || len(np.Endpoints) != 1 || len(np.Binaries) == 0 {
			t.Errorf("policy %s: %+v", name, np)
			continue
		}
		ep := np.Endpoints[0]
		if ep.Enforcement != "enforce" {
			t.Errorf("%s: enforcement %q, want enforce", ep.Host, ep.Enforcement)
		}
		if (ep.Access == "") == (len(ep.Rules) == 0) {
			t.Errorf("%s: neither an access preset nor rules, or both: %+v", ep.Host, ep)
		}
		eps[ep.Host+":"+strconv.Itoa(ep.Port)] = ep
	}
	for host, access := range map[string]string{
		"api.anthropic.com:443":         "full",
		"registry.npmjs.org:443":        "read-only",
		"proxy.golang.org:443":          "read-only",
		"git.example.com:8443":          "full",
		"*.example.org:443":             "full",
		openshellWebhookHost + ":47001": "full",
	} {
		if ep, ok := eps[host]; !ok || ep.Access != access {
			t.Errorf("%s: %+v, want access %s", host, ep, access)
		}
	}
	if _, ok := eps["localhost:47001"]; ok {
		t.Error("the webhook stays on localhost, which OpenShell never allows")
	}
	allowed := func(host, method, path string) bool {
		for _, r := range eps[host].Rules {
			if (r.Allow.Method == method || r.Allow.Method == "*") && r.Allow.Path == path {
				return true
			}
		}
		return false
	}
	for _, c := range []struct {
		host, method, path string
		want               bool
	}{
		{"github.com:443", "POST", "/owner/app.git/git-receive-pack", true},
		{"github.com:443", "POST", "/owner/lib/git-receive-pack", true},
		{"github.com:443", "POST", "/other/repo.git/git-receive-pack", false},
		{"github.com:443", "POST", "/**/git-upload-pack", true},
		{"api.github.com:443", "PATCH", "/repos/owner/app/**", true},
		{"api.github.com:443", "POST", "/repos/other/repo/**", false},
	} {
		if got := allowed(c.host, c.method, c.path); got != c.want {
			t.Errorf("%s %s %s allowed: %v, want %v", c.method, c.host, c.path, got, c.want)
		}
	}
	for _, r := range eps["github.com:443"].Rules {
		if r.Allow.Method == "*" || strings.Contains(r.Allow.Path, "receive-pack") && strings.Contains(r.Allow.Path, "*") {
			t.Errorf("github.com rule %+v grants push beyond the instance's repositories", r)
		}
	}
	if _, err := openshellPolicy([]string{"no-port"}, nil); err == nil {
		t.Error("a rule without a port made a policy")
	}
}

func TestGithubRepos(t *testing.T) {
	t.Parallel()
	got := githubRepos([]string{"https://github.com/o/a.git", "https://x-access-token@github.com/o/b", "ssh://git@github.com/o/c.git", "git@github.com:o/a.git", "https://gitlab.com/o/d.git", "https://github.com/../x.git", "https://github.com/o/a/b.git"}) // personal-data:ignore (a token user name in a URL, no address)
	if want := []string{"o/a", "o/b", "o/c"}; !slices.Equal(got, want) {
		t.Errorf("githubRepos: %v, want %v", got, want)
	}
}
