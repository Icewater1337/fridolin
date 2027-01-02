package nodeagent

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

func TestBoxJoinsAndRunsOverItsDialer(t *testing.T) {
	c := startCore(t, t.TempDir())
	// The core's tailnet name, which only the box's dialer resolves.
	const tailnetCore = "fridolin-core.example.ts.net:8766"
	var dials atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != tailnetCore {
			t.Errorf("the box dialed %s, want the core's tailnet address", addr)
		}
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, c.addr)
	}
	dir := t.TempDir()
	box := &BoxConfig{Hostname: BoxHostname("Ice Base"), Fride: ""}
	j, err := Join(context.Background(), JoinOptions{Dir: dir, Core: tailnetCore, Code: c.code(t), Name: "icebase",
		Capabilities: nodeproto.Capabilities{Host: true}, Box: box, Dial: dial, Version: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Box == nil || cfg.Box.Hostname != "fridolin-box-ice-base" {
		t.Fatalf("node.json's box section: %+v", cfg.Box)
	}
	a, err := Load(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	a.Dial, a.Logf, a.MinBackoff, a.MaxBackoff, a.HeartbeatEvery = dial, t.Logf, 10*time.Millisecond, 100*time.Millisecond, 50*time.Millisecond
	runAgent(t, a)
	// The join's own connection may still count as online for a moment
	// (Windows closes it later), so wait for the run's dial too.
	waitFor(t, "the box to connect through its dialer", func() bool { return dials.Load() >= 2 && c.svc.Online(j.ID) })
	if d := a.declared(); d.Update == nil || !d.Update.Box {
		t.Fatalf("a box offers update by image, not %+v", d.Update)
	}
}

// A box's first dial may come before its netmap names the core; tsnet
// then asks the host's DNS, which does not know the name. The join waits
// for the tailnet instead of failing (seen on a host without Tailscale).
func TestBoxJoinWaitsForTheTailnetToKnowTheCore(t *testing.T) {
	c := startCore(t, t.TempDir())
	const tailnetCore = "fridolin-core.example.ts.net:8766"
	defer func(w, r time.Duration) { tailnetNameWait, tailnetNameRetry = w, r }(tailnetNameWait, tailnetNameRetry)
	tailnetNameWait, tailnetNameRetry = 5*time.Second, 10*time.Millisecond
	var dials atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) <= 3 {
			return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{Err: "no such host", Name: "fridolin-core.example.ts.net", IsNotFound: true}}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, c.addr)
	}
	_, err := Join(context.Background(), JoinOptions{Dir: t.TempDir(), Core: tailnetCore, Code: c.code(t), Name: "box",
		Capabilities: nodeproto.Capabilities{Host: true}, Box: &BoxConfig{Hostname: BoxHostname("box")}, Dial: dial, Version: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if n := dials.Load(); n != 4 {
		t.Fatalf("dials = %d, want 3 that found no host and one that joined", n)
	}
}

func TestBoxConfigCheck(t *testing.T) {
	for _, tc := range []struct {
		box *BoxConfig
		ok  bool
	}{
		{nil, true},
		{&BoxConfig{Hostname: "fridolin-box-icebase", Fride: BoxFride}, true},
		{&BoxConfig{Hostname: "fridolin-box-icebase"}, true},
		{&BoxConfig{Hostname: ""}, false},
		{&BoxConfig{Hostname: "Upper"}, false},
		{&BoxConfig{Hostname: "-x"}, false},
		{&BoxConfig{Hostname: "ok", Fride: "fride"}, false},
		{&BoxConfig{Hostname: "ok", Fride: "fride:0"}, false},
		{&BoxConfig{Hostname: "ok", System: "fridolin-os"}, true},
		{&BoxConfig{Hostname: "ok", System: "Fridolin OS"}, false},
	} {
		if err := tc.box.Check(); (err == nil) != tc.ok {
			t.Errorf("%+v: Check() = %v, want ok %v", tc.box, err, tc.ok)
		}
	}
	if got := BoxHostname("Ann's PC.local"); got != "fridolin-box-ann-s-pc-local" {
		t.Errorf("BoxHostname = %q", got)
	}
	if got := BoxHostname(strings.Repeat("x", 80)); len(got) > 63 || CheckTailnetHostname(got) != nil {
		t.Errorf("a long name gives %q", got)
	}
}

func TestForwardCopiesBothWaysAndRefusesOthers(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, allowed := range []bool{true, false} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go forward(ctx, ln, func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echo.Addr().String())
		}, func(net.Addr) bool { return allowed }, t.Logf)
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "ping\n")
		line, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if allowed && line != "ping\n" {
			t.Errorf("through the forwarder: %q, %v", line, err)
		}
		if !allowed && err == nil {
			t.Errorf("a refused connection got an answer: %q", line)
		}
	}
}
