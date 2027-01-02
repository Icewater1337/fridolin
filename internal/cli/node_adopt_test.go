package cli

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/hostsecrets"
	"github.com/Icewater1337/fridolin/internal/nodeagent"
)

// adoptNode is the state dir of a joined node in a box of system ("" for
// a container), and the store of its host secrets.
func adoptNode(t *testing.T, system string) (string, hostsecrets.Store) {
	t.Helper()
	dir := t.TempDir()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, nodeagent.KeyFile), []byte(hex.EncodeToString(key.Seed())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := nodeagent.Config{Core: "fridolin-core:8766", Name: "pc", Box: &nodeagent.BoxConfig{Hostname: "fridolin-box-pc", System: system}}
	if err := nodeagent.SaveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	k, err := nodeagent.CoreSecretsKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return dir, nodeagent.BoxSecretStore(dir, k)
}

// TestNodeAdopt: the node of a whole machine takes the core that ran
// there on its own, with the secrets that core had in its environment and
// the keys core start makes elsewhere; a node in a container, one that
// may not run a core and a machine without a core's data are refused.
func TestNodeAdopt(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	environ := []string{"FRIDOLIN_CONTAINER=1", nodeagent.BoxCoreEnv + "=1", "FRIDOLIN_HOME=" + data, "CLAUDE_CODE_OAUTH_TOKEN=test-oauth-value"}
	run := func(dir string, environ []string) (string, error) {
		var out, errb bytes.Buffer
		err := nodeAdopt(dir, coreEnv{environ: environ, stdout: &out, stderr: &errb})
		return out.String() + errb.String(), err
	}

	dir, st := adoptNode(t, "fridolin-os")
	out, err := run(dir, environ)
	if err != nil {
		t.Fatal(err)
	}
	if role, err := nodeagent.LoadCoreRole(dir); err != nil || role != nodeagent.RoleCore {
		t.Errorf("role %q, %v", role, err)
	}
	if v, err := st.Get(hostsecrets.ClaudeOAuthToken); err != nil || v != "test-oauth-value" {
		t.Errorf("the token of the environment was not stored: %v", err)
	}
	made, err := st.Get(hostsecrets.ExportKey)
	if err != nil || made == "" {
		t.Errorf("no export key was made: %v", err)
	}
	if strings.Contains(out, "test-oauth-value") || strings.Contains(out, made) {
		t.Error("it printed a secret")
	}
	if out, err := run(dir, environ); err != nil || !strings.Contains(out, "already") {
		t.Errorf("a second time: %q, %v", out, err)
	}

	container, _ := adoptNode(t, "")
	if _, err := run(container, environ); err == nil {
		t.Error("a node in a container adopted a core")
	}
	if err := nodeCoreExport(container, coreEnv{environ: environ}); err == nil || !strings.Contains(err.Error(), "whole machine") {
		t.Errorf("an export on a node in a container: %v", err)
	}
	other, _ := adoptNode(t, "fridolin-os")
	if _, err := run(other, slices.DeleteFunc(slices.Clone(environ), func(kv string) bool { return strings.HasPrefix(kv, nodeagent.BoxCoreEnv) })); err == nil {
		t.Error("a node that may not run a core adopted one")
	}
	if _, err := run(other, append(slices.Clone(environ), "FRIDOLIN_HOME="+t.TempDir())); err == nil {
		t.Error("adopted a core without data")
	}
	if err := nodeCoreExport(other, coreEnv{environ: environ}); err == nil || !strings.Contains(err.Error(), "does not run the core") {
		t.Errorf("an export on a node without the core: %v", err)
	}
	if role, _ := nodeagent.LoadCoreRole(other); role != nodeagent.RoleStandby {
		t.Errorf("a refusal left the role %q", role)
	}
}

// TestMachineSecrets: a whole machine keeps the core's host secrets in
// its node's sealed store, where fridolin node secrets sets them.
func TestMachineSecrets(t *testing.T) {
	t.Parallel()
	dir, st := adoptNode(t, "fridolin-os")
	var out, errb bytes.Buffer
	env := coreEnv{environ: []string{"FRIDOLIN_CONTAINER=1"}, stdin: strings.NewReader("test-oauth-value\n"), stdout: &out, stderr: &errb}
	d, ok, err := machineSecrets(dir, env)
	if err != nil || !ok {
		t.Fatalf("machineSecrets: %v, %v", ok, err)
	}
	if code := hostSecrets("fridolin node secrets", []string{"set", "claude.oauth.token"}, env, d); code != 0 {
		t.Fatalf("set: %d %s", code, errb.String())
	}
	if v, err := st.Get(hostsecrets.ClaudeOAuthToken); err != nil || v != "test-oauth-value" {
		t.Errorf("stored %q, %v", v, err)
	}
	if strings.Contains(out.String()+errb.String(), "test-oauth-value") {
		t.Error("it printed the secret")
	}
	out.Reset()
	if code := hostSecrets("fridolin node secrets", nil, env, d); code != 0 || !strings.Contains(out.String(), "fridolin node secrets set NAME") {
		t.Errorf("list: %d %s", code, out.String())
	}
	container, _ := adoptNode(t, "")
	if _, ok, _ := machineSecrets(container, env); ok {
		t.Error("a node in a container keeps the core's secrets itself")
	}
}
