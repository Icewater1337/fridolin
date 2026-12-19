package nodeagent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// An OpenShell instance's policy (docs/NODES.md, "FrIDE instances in
// OpenShell"): the same network rules a microVM instance gets
// (frideInstanceRules), as OpenShell network_policies, each endpoint with
// enforcement enforce (OpenShell's default, audit, only logs). Git push
// and GitHub API writes are granted only for the instance's own
// repositories; everything else on GitHub is read and fetch. The file is
// JSON, which OpenShell reads as YAML.

// openshellWebhookHost is the host a sandbox reaches the node's
// loopback under.
const openshellWebhookHost = "host.openshell.internal"

// openshellReadOnly are the hosts an instance only reads from: module
// proxies, registries and GitHub's download hosts.
var openshellReadOnly = []string{
	"proxy.golang.org", "sum.golang.org", "storage.googleapis.com",
	"registry.npmjs.org",
	"registry-1.docker.io", "auth.docker.io", "index.docker.io", "production.cloudflare.docker.com",
	"codeload.github.com", "objects.githubusercontent.com", "raw.githubusercontent.com",
}

// openshellPolicyDoc is OpenShell's policy schema, version 1, as far as
// fridolin writes it.
type openshellPolicyDoc struct {
	Version    int                           `json:"version"`
	Filesystem openshellFilesystem           `json:"filesystem_policy"`
	Landlock   map[string]string             `json:"landlock"`
	Network    map[string]openshellNetPolicy `json:"network_policies"`
}

type openshellFilesystem struct {
	IncludeWorkdir bool     `json:"include_workdir"`
	ReadOnly       []string `json:"read_only"`
	ReadWrite      []string `json:"read_write"`
}

type openshellNetPolicy struct {
	Endpoints []openshellEndpoint `json:"endpoints"`
	Binaries  []map[string]string `json:"binaries"`
}

type openshellEndpoint struct {
	Host              string          `json:"host"`
	Port              int             `json:"port"`
	Protocol          string          `json:"protocol"`
	Enforcement       string          `json:"enforcement"`
	Access            string          `json:"access,omitempty"`
	AllowEncodedSlash bool            `json:"allow_encoded_slash,omitempty"`
	Rules             []openshellRule `json:"rules,omitempty"`
}

type openshellRule struct {
	Allow openshellMatch `json:"allow"`
}

type openshellMatch struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// openshellAnyBinary binds a rule to every executable in the sandbox:
// OpenShell pins each one's hash on first use, and the image's tools
// (Claude Code under npm's root, Go's toolchains) have no paths fridolin
// can name ahead.
// shortcut: no per-binary scoping, pin binaries once the pilot shows the
// image's real paths.
var openshellAnyBinary = []map[string]string{{"path": "/**"}}

// githubRepos are the OWNER/REPO of repos on GitHub, sorted.
func githubRepos(repos []string) []string {
	var out []string
	for _, r := range repos {
		if m := githubRepoRe.FindStringSubmatch(strings.TrimSpace(r)); m != nil && m[1] != "." && m[1] != ".." && m[2] != "." && m[2] != ".." {
			out = append(out, m[1]+"/"+m[2])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// openshellPolicy is the policy of an instance with the network rules
// rules (frideInstanceRules: host:port, localhost:PORT its webhook) that
// may push to repos. The filesystem part never changes: OpenShell takes
// it only when the sandbox is made.
func openshellPolicy(rules, repos []string) ([]byte, error) {
	doc := openshellPolicyDoc{
		Version: 1,
		Filesystem: openshellFilesystem{
			IncludeWorkdir: true,
			ReadOnly:       []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc", "/opt"},
			ReadWrite:      []string{"/home/agent", "/tmp"}, // personal-data:ignore (the image's sandbox user, no person)
		},
		Landlock: map[string]string{"compatibility": "hard_requirement"},
		Network:  map[string]openshellNetPolicy{},
	}
	own := githubRepos(repos)
	for _, r := range rules {
		host, portS, ok := strings.Cut(r, ":")
		port, err := strconv.Atoi(portS)
		if !ok || err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("network rule %q has no port", r)
		}
		ep := openshellEndpoint{Host: host, Port: port, Protocol: "rest", Enforcement: "enforce", Access: "full"}
		switch {
		case host == "localhost":
			ep.Host = openshellWebhookHost
		case host == githubHost:
			ep.Access, ep.Rules = "", githubGitRules(own)
		case host == "api.github.com":
			ep.Access, ep.Rules = "", githubAPIRules(own)
		case slices.Contains(openshellReadOnly, host):
			ep.Access, ep.AllowEncodedSlash = "read-only", host == "registry.npmjs.org"
		}
		doc.Network[openshellRuleName(ep.Host, port)] = openshellNetPolicy{Endpoints: []openshellEndpoint{ep}, Binaries: openshellAnyBinary}
	}
	return json.MarshalIndent(doc, "", "  ")
}

// openshellRuleName is a rule's key: OpenShell reserves _provider_.
func openshellRuleName(host string, port int) string {
	return "fridolin_" + strings.NewReplacer(".", "_", "-", "_", "*", "any").Replace(host) + "_" + strconv.Itoa(port)
}

// readRules are GET, HEAD and OPTIONS anywhere.
func readRules() []openshellRule {
	return []openshellRule{{openshellMatch{"GET", "/**"}}, {openshellMatch{"HEAD", "/**"}}, {openshellMatch{"OPTIONS", "/**"}}}
}

// githubGitRules let git fetch any repository and push to own.
func githubGitRules(own []string) []openshellRule {
	rules := append(readRules(), openshellRule{openshellMatch{"POST", "/**/git-upload-pack"}})
	for _, r := range own {
		rules = append(rules, openshellRule{openshellMatch{"POST", "/" + r + ".git/git-receive-pack"}},
			openshellRule{openshellMatch{"POST", "/" + r + "/git-receive-pack"}})
	}
	return rules
}

// githubAPIRules let gh read anything and write to own's REST endpoints
// (issues, pull requests). GraphQL is one path for reads and writes, so
// it stays open: gh needs it for pull requests.
// shortcut: GraphQL mutations are not scoped to own; use protocol graphql
// rules once the pilot shows which operations FrIDE's agents send.
func githubAPIRules(own []string) []openshellRule {
	rules := append(readRules(), openshellRule{openshellMatch{"POST", "/graphql"}})
	for _, r := range own {
		rules = append(rules, openshellRule{openshellMatch{"*", "/repos/" + r + "/**"}})
	}
	return rules
}
