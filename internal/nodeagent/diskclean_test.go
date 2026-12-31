package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/diskclean"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

func TestDiskCleanDeclared(t *testing.T) {
	m, off := &diskclean.Machine{}, false
	for name, tc := range map[string]struct {
		a    *Agent
		want bool
	}{
		"by default":       {&Agent{DiskMachine: m}, true},
		"turned off":       {&Agent{DiskMachine: m, Config: Config{DiskClean: &off}}, false},
		"in a box":         {&Agent{DiskMachine: m, Config: Config{Box: &BoxConfig{}}}, false},
		"nothing to clean": {&Agent{}, false},
	} {
		if got := tc.a.diskCleanDeclared() != nil; got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if err := (&Config{Name: "nas", Core: "core:8766", Capabilities: nodeproto.Capabilities{DiskClean: &nodeproto.DiskCleanCap{}}}).Check(); err == nil {
		t.Error("node.json offers disk-clean by hand")
	}
}

func TestDiskCleanCall(t *testing.T) {
	home := t.TempDir()
	npm := filepath.Join(home, ".npm", "_cacache", "content")
	if err := os.MkdirAll(filepath.Dir(npm), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npm, make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Dir: t.TempDir(), Logf: t.Logf, DiskMachine: &diskclean.Machine{Home: home, Cache: filepath.Join(home, "cache"),
		Find: func(string) string { return "" }, Now: func() time.Time { return time.Now().Add(5 * time.Hour) },
		OpenFiles: func(context.Context) ([]string, error) { return nil, nil }}}
	call := func(method string, params any) (any, *nodeproto.Error) {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		return a.call(t.Context(), nodeproto.Request{Method: method, Params: raw})
	}
	clean := nodeproto.DiskCleanParams{All: true}
	if _, perr := call(nodeproto.MethodDiskClean, clean); perr == nil || perr.Code != nodeproto.CodeDenied {
		t.Fatalf("on a device that is not approved: %v", perr)
	}
	a.setState(nodeproto.State{Device: nodeproto.DeviceApproved})
	if _, perr := call(nodeproto.MethodDiskClean, clean); perr == nil || perr.Code != nodeproto.CodeDenied {
		t.Fatalf("before disk-clean is approved: %v", perr)
	}
	a.setState(nodeproto.State{Device: nodeproto.DeviceApproved, Approved: nodeproto.Capabilities{DiskClean: &nodeproto.DiskCleanCap{}}})
	if _, perr := call(nodeproto.MethodDiskRemove, nodeproto.DiskRemoveParams{Path: home}); perr == nil || perr.Code != nodeproto.CodeDenied {
		t.Errorf("removing the home folder: %v", perr)
	}
	got, perr := call(nodeproto.MethodDiskClean, clean)
	if perr != nil {
		t.Fatal(perr)
	}
	res := got.(nodeproto.DiskCleanResult)
	if len(res.Items) != 1 || res.Items[0].What != "npm's cache" || res.Free == 0 {
		t.Errorf("cleaned %+v", res)
	}
	if _, err := os.Stat(npm); !os.IsNotExist(err) {
		t.Errorf("npm's cache is still there: %v", err)
	}
}

func TestDiskSessions(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	brain := filepath.Join(home, "brains", "main")
	for _, dir := range []string{brain, outside, filepath.Join(home, "photos")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{brain, outside} {
		if err := os.WriteFile(filepath.Join(dir, "brain.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logged strings.Builder
	var fail error
	a := &Agent{Dir: t.TempDir(), DiskMachine: &diskclean.Machine{Home: home},
		Logf: func(format string, args ...any) { fmt.Fprintf(&logged, format+"\n", args...) }}
	if a.diskCleanDeclared().Sessions {
		t.Error("offers to read sessions it does not know")
	}
	since := time.Now().Add(-time.Hour)
	a.OwnerSessions = func(_ context.Context, from time.Time) (map[string]bool, error) {
		if !from.Equal(since) {
			t.Errorf("since %s", from)
		}
		return map[string]bool{"lease.pdf": true, "private.pdf": true}, fail
	}
	if !a.diskCleanDeclared().Sessions {
		t.Error("does not offer to read the sessions")
	}
	ask := func(p nodeproto.DiskSessionsParams) ([]string, string) {
		t.Helper()
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		got, perr := a.call(t.Context(), nodeproto.Request{Method: nodeproto.MethodDiskSessions, Params: raw})
		if perr != nil {
			return nil, perr.Code
		}
		return got.(nodeproto.DiskSessionsResult).Used, ""
	}
	good := nodeproto.DiskSessionsParams{Since: since, Folders: []string{brain}, Names: []string{"lease.pdf", "scan.jpg"}}
	a.setState(nodeproto.State{Device: nodeproto.DeviceApproved, Approved: nodeproto.Capabilities{DiskClean: &nodeproto.DiskCleanCap{}}})
	if used, code := ask(good); code != nodeproto.CodeDenied {
		t.Errorf("with an approval of the cleanup alone: %q, %s", used, code)
	}
	a.setState(nodeproto.State{Device: nodeproto.DeviceApproved, Approved: nodeproto.Capabilities{DiskClean: &nodeproto.DiskCleanCap{Sessions: true}}})
	a.disk.busy.Lock() // a cleanup runs
	if used, code := ask(good); code != "" || !slices.Equal(used, []string{"lease.pdf"}) {
		t.Errorf("%q, %s", used, code)
	}
	a.disk.busy.Unlock()
	for name, tc := range map[string]struct {
		p    nodeproto.DiskSessionsParams
		code string
	}{
		"another machine": {nodeproto.DiskSessionsParams{Since: since, Folders: []string{brain, filepath.Join(brain, "none")}, Names: good.Names}, nodeproto.CodeNotFound},
		"no folders":      {nodeproto.DiskSessionsParams{Since: since, Names: good.Names}, nodeproto.CodeBadRequest},
		"no time":         {nodeproto.DiskSessionsParams{Folders: good.Folders, Names: good.Names}, nodeproto.CodeBadRequest},
		"a new kind":      {nodeproto.DiskSessionsParams{Since: since, Folders: good.Folders, Names: []string{"lease.pdf", "x.newkind"}}, nodeproto.CodeUnsupported},
	} {
		if used, code := ask(tc.p); code != tc.code {
			t.Errorf("%s: %q, %s", name, used, code)
		}
	}
	// It does not say what else is on the machine: a folder that is there
	// and one that is not get the same answer.
	for _, dir := range []string{filepath.Join(home, "photos"), filepath.Join(home, "none"), home, outside, filepath.Join(brain, "..", "..", "..", filepath.Base(outside)), "brains/main", "/", ""} {
		p := good
		p.Folders = []string{dir}
		if used, code := ask(p); code != nodeproto.CodeNotFound {
			t.Errorf("folder %q: %q, %s", dir, used, code)
		}
	}
	fail = errors.New("no permission")
	if used, code := ask(good); code != nodeproto.CodeFailed {
		t.Errorf("sessions it cannot read: %q, %s", used, code)
	}
	if got := logged.String(); !strings.Contains(got, "used 1 of 2 files") || strings.Contains(got, "lease") || strings.Contains(got, "private") {
		t.Errorf("logged:\n%s", got)
	}
}
