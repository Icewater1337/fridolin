package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/manifest"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/history"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

const (
	tokenTestDM     = "15551234567@s.whatsapp.net"
	tokenTestGroupA = "120363000000000000@g.us"
	tokenTestGroupB = "120363000000000001@g.us"
	tokenTestGroupC = "120363000000000002@g.us" // allowed, claimed by no brain
)

// tokenBridge has brain a (your DMs and group A, and the fallback, as the
// first brain) and brain b (group B), with ingest on and groups A, B and C
// allowed.
func tokenBridge(t *testing.T, extra string) *testBridge {
	t.Helper()
	tb := newTestBridge(t, `, "ingest": {"enabled": true}, "allowed_groups": ["`+tokenTestGroupA+`", "`+tokenTestGroupB+`", "`+tokenTestGroupC+`"]`+extra)
	tb.addFolderBrain(t, manifest.Manifest{ID: "a", Name: "A", Routing: manifest.Routing{HandlesDMs: true, Groups: []string{tokenTestGroupA}}})
	tb.addFolderBrain(t, manifest.Manifest{ID: "b", Name: "B", Routing: manifest.Routing{Groups: []string{tokenTestGroupB}}})
	return tb
}

// A brain's run is never told the scripts token or the dashboard token: it
// calls /send and /ingest with its run's token (brainapi.go).
func TestBrainRunsAreNotToldTheScriptsToken(t *testing.T) {
	t.Parallel()
	envLog := filepath.Join(t.TempDir(), "brain.env")
	setenv(t, "FRIDOLIN_FAKE_ENV_LOG", envLog)
	tb := newTestBridge(t, "")
	tb.addFolderBrain(t, manifest.Manifest{ID: "a", Name: "A", Routing: manifest.Routing{HandlesDMs: true}})
	if w := tb.do("POST", "/api/dev/inbound", map[string]any{"jid": tokenTestDM, "text": "hi"}); w.Code != 202 {
		t.Fatalf("inbound: %d %s", w.Code, w.Body.String())
	}
	testutil.WaitFor(t, 5*time.Second, "the run's environment", func() bool { _, err := os.Stat(envLog); return err == nil })
	data, _ := os.ReadFile(envLog)
	if strings.Contains(string(data), tb.scriptAuth.scripts.Value()) || strings.Contains(string(data), tb.token.Value()) {
		t.Error("the run was told the scripts or the dashboard token")
	}
}

// Who may /send where, and who may hand files to which brain.
func TestScriptTokenScopes(t *testing.T) {
	t.Parallel()
	const otherNumber = "15559876543@s.whatsapp.net"
	tb := tokenBridge(t, "")
	// The tokens of runs in progress, as brainRunEnv makes them.
	a, revokeA := tb.runTokens.mint("a")
	defer revokeA()
	b, revokeB := tb.runTokens.mint("b")
	defer revokeB()
	gone, revokeGone := tb.runTokens.mint("gone") // a brain removed since
	defer revokeGone()
	over, revokeOver := tb.runTokens.mint("a")
	revokeOver() // a run of a that is over
	scripts := tb.scriptAuth.scripts.Value()
	send := func(jid string) string { return `{"jid":"` + jid + `","text":"hello"}` }
	cases := []struct {
		name, path, body, token string
		want                    int
	}{
		{"brain a to your DM", "/send", send(tokenTestDM), a, 200},
		{"brain a to its group", "/send", send(tokenTestGroupA), a, 200},
		{"brain a to b's group", "/send", send(tokenTestGroupB), a, 403},
		{"brain a to a number not allowed", "/send", send(otherNumber), a, 403},
		{"brain b to its group", "/send", send(tokenTestGroupB), b, 200},
		{"brain b to your DM", "/send", send(tokenTestDM), b, 403},
		{"brain a, the fallback, to a group no brain claims", "/send", send(tokenTestGroupC), a, 200},
		{"brain b to a group no brain claims", "/send", send(tokenTestGroupC), b, 403},
		{"scripts to b's group", "/send", send(tokenTestGroupB), scripts, 200},
		{"scripts to any number", "/send", send(otherNumber), scripts, 200},
		{"no token to an allowed DM", "/send", send(tokenTestDM), "", 200},
		{"no token to an allowed group", "/send", send(tokenTestGroupB), "", 200},
		{"no token to a number not allowed", "/send", send(otherNumber), "", 403},
		{"no token to a LID", "/send", send("15551234567@lid"), "", 403},
		{"a made-up token", "/send", send(tokenTestDM), "not-a-token", 401},
		{"a removed brain's token", "/send", send(tokenTestDM), gone, 401},
		{"the token of a run that is over", "/send", send(tokenTestDM), over, 401},
		{"brain a into itself", "/ingest", `{"brain":"a","text":"x"}`, a, 202},
		{"brain a, naming no brain", "/ingest", `{"text":"x"}`, a, 202},
		{"brain a into b", "/ingest", `{"brain":"b","text":"x"}`, a, 403},
		{"scripts into b", "/ingest", `{"brain":"b","text":"x"}`, scripts, 202},
		{"no token into a", "/ingest", `{"brain":"a","text":"x"}`, "", 401},
		{"a made-up token into a", "/ingest", `{"brain":"a","text":"x"}`, "not-a-token", 401},
		{"the token of a run that is over, into a", "/ingest", `{"brain":"a","text":"x"}`, over, 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if w := tb.script("POST", c.path, c.body, c.token); w.Code != c.want {
				t.Fatalf("%d %s, want %d", w.Code, w.Body.String(), c.want)
			}
		})
	}

	off := tokenBridge(t, `, "script_api": {"tokenless_send": false}`)
	if w := off.script("POST", "/send", send(tokenTestDM), ""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "token is required") {
		t.Errorf("no token with tokenless_send off: %d %s", w.Code, w.Body.String())
	}
	if w := off.script("POST", "/send", send(tokenTestDM), off.scriptAuth.scripts.Value()); w.Code != 200 {
		t.Errorf("scripts token with tokenless_send off: %d %s", w.Code, w.Body.String())
	}
}

// maySend refuses a caller kind it does not know rather than take it for
// one without a token: a new kind must say where it may send.
func TestMaySendRefusesAnUnknownCaller(t *testing.T) {
	t.Parallel()
	cfg := &config.Settings{}
	cfg.ScriptAPI.TokenlessSend = true
	cfg.AllowedNumbers = []string{"15551234567"}
	b := &App{}
	if err := b.maySend(chat.Principal{Kind: chat.CallerAnonymous}, tokenTestDM, cfg); err != nil {
		t.Fatalf("no token, to an allowed number, tokenless_send on: %v", err)
	}
	if err := b.maySend(chat.Principal{Kind: chat.PrincipalKind(99)}, tokenTestDM, cfg); err == nil {
		t.Fatal("an unknown caller kind may send")
	}
}

// The Authorization header names the Bearer scheme in any case, as RFC 7235
// allows; anything else is a bad token, not an anonymous call.
func TestAuthorizeReadsTheBearerScheme(t *testing.T) {
	t.Parallel()
	var runs runTokens
	run, revoke := runs.mint("a")
	defer revoke()
	auth, err := newScriptAuth(t.TempDir(), runs.brainOf, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	scripts := auth.scripts.Value()
	cases := []struct {
		name, header string
		want         chat.PrincipalKind
		bad          bool
	}{
		{"none", "", chat.CallerAnonymous, false},
		{"Bearer", "Bearer " + scripts, chat.CallerScript, false},
		{"lower case", "bearer " + scripts, chat.CallerScript, false},
		{"upper case, extra spaces", "BEARER   " + scripts + " ", chat.CallerScript, false},
		{"a brain's run's", "Bearer " + run, chat.CallerBrain, false},
		{"another scheme", "Basic " + scripts, 0, true},
		{"no scheme", scripts, 0, true},
		{"no token", "Bearer ", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/send", nil)
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			who, err := auth.authorize(r)
			if c.bad {
				if !errors.Is(err, errBadToken) {
					t.Fatalf("authorize = %+v, %v; want errBadToken", who, err)
				}
				return
			}
			if err != nil || who.Kind != c.want {
				t.Fatalf("authorize = %+v, %v; want kind %d", who, err, c.want)
			}
		})
	}
}

// The scripts token is a file in the data dir, made once and kept.
func TestScriptsTokenFile(t *testing.T) {
	t.Parallel()
	tb := newTestBridge(t, "")
	path := filepath.Join(tb.cfgs.Get().DataDir, "scripts.token")
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != tb.scriptAuth.scripts.Value() {
		t.Fatalf("scripts.token = %q, %v", data, err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	if tb.scriptAuth.scripts.Value() == tb.token.Value() {
		t.Error("the scripts token is the dashboard token")
	}
	// The dashboard API does not take it.
	if w := tb.do("GET", "/api/status", nil, func(r *http.Request) { r.Header.Set("X-Bridge-Token", tb.scriptAuth.scripts.Value()) }); w.Code != 401 {
		t.Errorf("dashboard API with the scripts token: %d", w.Code)
	}
}

// What came in through /send is marked in history, and the brain does not
// read a line a script or another brain sent as its own words.
func TestSendHistoryShowsWhoSentIt(t *testing.T) {
	t.Parallel()
	tb := tokenBridge(t, "")
	a, revoke := tb.runTokens.mint("a")
	defer revoke()
	for _, c := range []struct{ text, token string }{
		{"from a script", tb.scriptAuth.scripts.Value()},
		{"from nobody", ""},
		{"from a itself", a},
	} {
		if w := tb.script("POST", "/send", `{"jid":"`+tokenTestDM+`","text":"`+c.text+`"}`, c.token); w.Code != 200 {
			t.Fatalf("%s: %d %s", c.text, w.Code, w.Body.String())
		}
	}
	data, _ := os.ReadFile(filepath.Join(tb.home, "a", "conversation-history.jsonl"))
	var got []history.Entry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e history.Entry
		_ = json.Unmarshal([]byte(line), &e)
		got = append(got, e)
	}
	want := []struct{ from, via string }{{"script", "script"}, {"script", "api"}, {"a", "brain"}}
	if len(got) != len(want) {
		t.Fatalf("history = %+v", got)
	}
	for i, w := range want {
		if got[i].From != w.from || got[i].Via != w.via || got[i].Type != "out" {
			t.Errorf("line %d = %+v, want from %q via %q", i, got[i], w.from, w.via)
		}
	}
	br := tb.brainMgr.Get("a")
	preface := capturedPrompt(t, br, brain.Inbound{Inbound: chat.Inbound{JID: tokenTestDM, Sender: "15551234567", Text: "next"}})
	for _, line := range []string{
		`"from":"Script (via /send)","text":"from a script"`,
		`"from":"Script without a token (via /send)","text":"from nobody"`,
		`"from":"You (a, via /send), shown in the app's Updates, not in the chat","text":"from a itself"`,
	} {
		if !strings.Contains(preface, line) {
			t.Errorf("preface lacks %q:\n%s", line, preface)
		}
	}
	if strings.Contains(preface, `"from":"You (a)","text":"from a script"`) || strings.Contains(preface, `"from":"You (a)","text":"from nobody"`) {
		t.Errorf("preface shows a script's line as the brain's own:\n%s", preface)
	}
}

func TestOutboundSender(t *testing.T) {
	t.Parallel()
	cases := []struct {
		from, via, want string
	}{
		{"a", "", "You (a)"},
		{"a", "brain", "You (a, via /send)"},
		{"b", "brain", "Brain b (via /send)"},
		{"script", "script", "Script (via /send)"},
		{"script", "api", "Script without a token (via /send)"},
	}
	for _, c := range cases {
		if got := prompttext.OutboundSender("a", history.Entry{From: c.from, Via: c.via, Type: "out"}); got != c.want {
			t.Errorf("from %q via %q: %q, want %q", c.from, c.via, got, c.want)
		}
	}
}
