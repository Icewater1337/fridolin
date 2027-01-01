package plaud

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// wakeTranscriber says text, or fails with err.
type wakeTranscriber struct {
	mu    sync.Mutex
	calls []string
	text  string
	err   error
}

// wakeTest is voiceTest with voice mode off (always listening does not
// need it) and a wakeTranscriber.
func wakeTest(t *testing.T) (*Manager, *plaudServiceFixture, *voiceTestAsk, serviceTestPhone, *ecdh.PrivateKey, *wakeTranscriber) {
	t.Helper()
	p, f, rec, phone, enc := voiceTest(t, "")
	if err := f.updateSettings(func(s *Snapshot) error { s.Plaud.Voice = false; return nil }); err != nil {
		t.Fatal(err)
	}
	tr := &wakeTranscriber{text: " Wie wird das Wetter morgen? "}
	p.SetTranscribe(func(_ context.Context, brain string, _ []byte, filename string) (string, error) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.calls = append(tr.calls, brain+" "+filename)
		return tr.text, tr.err
	})
	return p, f, rec, phone, enc, tr
}

const wakeTestName = "2026-12-31_09-15-00"

func wakeSend(t *testing.T, p *Manager, phone serviceTestPhone, c plaudClaims, audio []byte) error {
	t.Helper()
	now := time.Now().Unix()
	sum := sha256.Sum256(audio)
	c.Iss, c.Aud, c.Iat, c.Exp, c.Name, c.Ext, c.Src = "dev_1", plaudAudioAud, now, now+300, wakeTestName, "wav", plaudWakeSrc
	c.SHA256 = base64.RawURLEncoding.EncodeToString(sum[:])
	_, err := p.DeviceRequest("audio", phone.sign(t, c), audio)
	return err
}

// eventually waits for cond, which the background transcription makes true.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// What is said after the wake word is a live question: transcribed once,
// asked of the voice brain with the wake prompt, answered sealed for the
// phone; nothing is kept on disk and the Plaud brain gets nothing.
func TestWakeQuestionIsAnsweredAloud(t *testing.T) {
	p, f, rec, phone, enc, tr := wakeTest(t)
	claims := plaudClaims{Rid: voiceTestRid, Enc: voiceJWK(enc)}
	if err := wakeSend(t, p, phone, claims, []byte("RIFF-wav")); err != nil {
		t.Fatal(err)
	}
	asked := func() int { rec.mu.Lock(); defer rec.mu.Unlock(); return len(rec.asked) }
	eventually(t, "the brain was asked", func() bool { return asked() == 1 })
	rec.mu.Lock()
	if q := rec.asked[0]; q != wakePrompt+"\n\nWie wird das Wetter morgen?" || len(rec.media[0]) != 0 {
		t.Errorf("asked %q with %v", q, rec.media[0])
	}
	rec.mu.Unlock()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.calls[0] != "p "+wakeTestName+".wav" {
		t.Errorf("transcribed %v", tr.calls)
	}
	// The same clip again (the upload's answer got lost) asks nothing new.
	tr.mu.Unlock()
	if err := wakeSend(t, p, phone, claims, []byte("RIFF-wav")); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	rec.ans("Morgen wird es sonnig.")
	rec.done(nil)
	m, err := voiceFetch(t, p, phone, "dev_1", voiceTestRid)
	if err != nil || m["state"] != voiceDone {
		t.Fatalf("fetch = %v, %v", m, err)
	}
	if s := openVoiceReply(t, enc, voiceTestRid, m["reply"].(map[string]any)); s != "Morgen wird es sonnig." {
		t.Errorf("answer = %q", s)
	}
	if asked() != 1 || len(tr.calls) != 1 {
		t.Errorf("asked %d times, transcribed %d times", asked(), len(tr.calls))
	}
	if entries, _ := os.ReadDir(plaudPhoneDir(f.settings.Load())); len(entries) != 0 {
		t.Errorf("kept on disk: %v", entries)
	}
}

func TestWakeQuestionThatFailsOrIsEmptySaysSo(t *testing.T) {
	p, _, rec, phone, enc, tr := wakeTest(t)
	tr.mu.Lock()
	tr.err = os.ErrDeadlineExceeded
	tr.mu.Unlock()
	if err := wakeSend(t, p, phone, plaudClaims{Rid: voiceTestRid, Enc: voiceJWK(enc)}, []byte("RIFF")); err != nil {
		t.Fatal(err)
	}
	m, err := voiceFetch(t, p, phone, "dev_1", voiceTestRid)
	if err != nil || m["state"] != voiceFailed || m["error"] != "what was said could not be transcribed" {
		t.Errorf("a failed transcription: %v, %v", m, err)
	}

	tr.mu.Lock()
	tr.err, tr.text = nil, "  "
	tr.mu.Unlock()
	rid := "q_fedcba9876543210"
	if err := wakeSend(t, p, phone, plaudClaims{Rid: rid, Enc: voiceJWK(enc)}, []byte("RIFF")); err != nil {
		t.Fatal(err)
	}
	if m, err := voiceFetch(t, p, phone, "dev_1", rid); err != nil || m["state"] != voiceDone || m["reply"] != nil {
		t.Errorf("nothing said: %v, %v", m, err)
	}
	if len(rec.asked) != 0 {
		t.Errorf("the brain was asked %q", rec.asked)
	}
}

func TestWakeUploadsAreRefused(t *testing.T) {
	p, _, rec, phone, enc, _ := wakeTest(t)
	for what, c := range map[string]plaudClaims{
		"an older app (no id, no key)": {},
		"no answer key":                {Rid: voiceTestRid},
		"a bad id":                     {Rid: "../x", Enc: voiceJWK(enc)},
	} {
		if err := wakeSend(t, p, phone, c, []byte("RIFF")); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
	a := newAudioPhone(t)
	if err := a.send(t, plaudAudioAud, wakeTestName, []byte("RIFF"), plaudClaims{Ext: "wav", Src: "pin"}); err == nil {
		t.Error("audio with src pin was taken")
	}
	if len(rec.asked) != 0 {
		t.Errorf("the brain was asked %q", rec.asked)
	}
}

// A setting not made yet (no voice brain that can answer, no private chat,
// no transcriber) refuses the clip only for now: temporary, so the site
// answers 503 and the phone sends it again, not 403, which drops it.
func TestWakeUploadsWaitForMissingSettings(t *testing.T) {
	for what, change := range map[string]func(*Manager, *Snapshot){
		"no voice brain":  func(p *Manager, _ *Snapshot) { p.options.Target = func(string) *Target { return nil } },
		"a removed brain": func(_ *Manager, s *Snapshot) { s.Plaud.VoiceBrain = "gone" },
		"no voice questions": func(p *Manager, _ *Snapshot) {
			p.options.Target = func(string) *Target { return &Target{BrainID: "p"} }
		},
		"no private chat": func(_ *Manager, s *Snapshot) { s.OwnerChat = "" },
		"no transcriber":  func(p *Manager, _ *Snapshot) { p.SetTranscribe(nil) },
	} {
		p, f, rec, phone, enc, _ := wakeTest(t)
		if err := f.updateSettings(func(s *Snapshot) error { change(p, s); return nil }); err != nil {
			t.Fatal(err)
		}
		err := wakeSend(t, p, phone, plaudClaims{Rid: voiceTestRid, Enc: voiceJWK(enc)}, []byte("RIFF"))
		var tmp interface{ Temporary() bool }
		if !errors.As(err, &tmp) || !tmp.Temporary() {
			t.Errorf("%s: %v, not temporary", what, err)
		}
		if len(rec.asked) != 0 {
			t.Errorf("%s: the brain was asked %q", what, rec.asked)
		}
	}
}

// A long transcript is cut to VoiceQuestionMax on a character boundary.
func TestWakeLongTranscriptIsCutWhole(t *testing.T) {
	p, _, rec, phone, enc, tr := wakeTest(t)
	tr.mu.Lock()
	tr.text = "a" + strings.Repeat("ü", VoiceQuestionMax)
	tr.mu.Unlock()
	if err := wakeSend(t, p, phone, plaudClaims{Rid: voiceTestRid, Enc: voiceJWK(enc)}, []byte("RIFF")); err != nil {
		t.Fatal(err)
	}
	asked := func() int { rec.mu.Lock(); defer rec.mu.Unlock(); return len(rec.asked) }
	eventually(t, "the brain was asked", func() bool { return asked() == 1 })
	rec.mu.Lock()
	defer rec.mu.Unlock()
	q := strings.TrimPrefix(rec.asked[0], wakePrompt+"\n\n")
	if !utf8.ValidString(q) || len(q) > VoiceQuestionMax+len("…") || len(q) < VoiceQuestionMax-1 {
		t.Errorf("cut to %d bytes, valid %v", len(q), utf8.ValidString(q))
	}
}
