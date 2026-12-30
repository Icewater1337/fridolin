package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
