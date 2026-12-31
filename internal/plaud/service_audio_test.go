package plaud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type audioSubmit struct {
	text  string
	paths []string
}

// audioPhone is a paired phone and a brain that records what it is handed.
type audioPhone struct {
	f      *plaudServiceFixture
	m      *Manager
	phone  serviceTestPhone
	device string
	mu     sync.Mutex
	got    []audioSubmit
}

func newAudioPhone(t *testing.T) *audioPhone {
	t.Helper()
	f, _ := plaudService(t, `, "phone_upload": true`)
	a := &audioPhone{f: f, phone: newServiceTestPhone(t)}
	target := &Target{BrainID: "p", ReplyChat: func() string { return "" }, OtherOwner: func(string) string { return "" },
		Submit: func(_, _, text string, paths []string, done func(error)) error {
			a.mu.Lock()
			a.got = append(a.got, audioSubmit{text, paths})
			a.mu.Unlock()
			done(nil)
			return nil
		}}
	f.options.Target = func(id string) *Target {
		if id == "" || id == "p" {
			return target
		}
		return nil
	}
	a.m = New(f.options)
	t.Cleanup(a.m.Stop)
	code, _, err := a.m.newPairing()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	ans, err := a.m.DeviceRequest("pair", a.phone.sign(t, plaudClaims{Aud: plaudPairAud, Iat: now, Exp: now + 300, Code: code, Key: &a.phone.jwk}), nil)
	if err != nil {
		t.Fatal(err)
	}
	a.device = ans["device"].(string)
	plaudServiceSignIn(t, f)
	return a
}

func (a *audioPhone) send(t *testing.T, aud, name string, body []byte, claims plaudClaims) error {
	t.Helper()
	sum := sha256.Sum256(body)
	now := time.Now().Unix()
	claims.Iss, claims.Aud, claims.Iat, claims.Exp, claims.Name = a.device, aud, now, now+300, name
	claims.SHA256 = base64.RawURLEncoding.EncodeToString(sum[:])
	op := "transcript"
	if aud == plaudAudioAud {
		op = "audio"
	}
	_, err := a.m.DeviceRequest(op, a.phone.sign(t, claims), body)
	return err
}

func (a *audioPhone) handed(t *testing.T) audioSubmit {
	t.Helper()
	for range 100 {
		a.m.Poll(context.Background())
		a.mu.Lock()
		n := len(a.got)
		a.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.got) != 1 {
		t.Fatalf("the brain got %d recordings, want 1", len(a.got))
	}
	return a.got[0]
}

const audioTranscript = "[00:00 - 00:04] Speaker 1: Ship on Friday.\n[00:04 - 63:10] Speaker 2: Agreed.\n"

// The audio the phone sent comes to the brain as a second file next to the
// transcript, under the same name but for the extension; a recording
// without audio is handed over as before.
func TestPlaudAudioIsAttachedNextToTheTranscript(t *testing.T) {
	a := newAudioPhone(t)
	audio := bytes.Repeat([]byte("mp3!"), 1<<18) // 1 MB: far over a transcript's limit
	if err := a.send(t, plaudAudioAud, "2026-10-18_10-00-00", audio, plaudClaims{Ext: "mp3"}); err != nil {
		t.Fatal(err)
	}
	if err := a.send(t, plaudTranscriptAud, "2026-10-18_10-00-00", []byte(audioTranscript), plaudClaims{}); err != nil {
		t.Fatal(err)
	}
	got := a.handed(t)
	if len(got.paths) != 2 || !strings.HasSuffix(got.paths[0], ".txt") || got.paths[1] != strings.TrimSuffix(got.paths[0], ".txt")+".mp3" {
		t.Fatalf("paths = %v", got.paths)
	}
	if data, err := os.ReadFile(got.paths[1]); err != nil || !bytes.Equal(data, audio) {
		t.Errorf("the audio in the inbox: %d bytes, %v", len(data), err)
	}
	if !strings.Contains(got.text, "The original audio is attached too") || strings.Contains(got.text, "missing") {
		t.Errorf("message = %q", got.text)
	}
}

func TestPlaudWithoutAudioIsHandedOverAsBefore(t *testing.T) {
	a := newAudioPhone(t)
	if err := a.send(t, plaudTranscriptAud, "2026-10-18_10-00-00", []byte(audioTranscript), plaudClaims{}); err != nil {
		t.Fatal(err)
	}
	got := a.handed(t)
	if len(got.paths) != 1 || strings.Contains(got.text, "audio") {
		t.Errorf("got %v, %q", got.paths, got.text)
	}
}

// When the audio did not get through, the transcript still arrives, and says so.
func TestPlaudTranscriptArrivesWhenTheAudioUploadFailed(t *testing.T) {
	a := newAudioPhone(t)
	if err := a.send(t, plaudTranscriptAud, "2026-10-18_10-00-00", []byte(audioTranscript), plaudClaims{Audio: "missing"}); err != nil {
		t.Fatal(err)
	}
	got := a.handed(t)
	if len(got.paths) != 1 || !strings.Contains(got.text, "The original audio is missing") {
		t.Errorf("got %v, %q", got.paths, got.text)
	}
	if data, _ := os.ReadFile(got.paths[0]); !strings.Contains(string(data), "Ship on Friday") {
		t.Errorf("transcript = %q", data)
	}
}

func TestPlaudAudioUploadLimits(t *testing.T) {
	a := newAudioPhone(t)
	name := "2026-10-18_10-00-00"
	defer func(was int) { audioMax = was }(audioMax)
	audioMax = 2 * TranscriptMax
	if err := a.send(t, plaudAudioAud, name, make([]byte, audioMax+1), plaudClaims{Ext: "mp3"}); err == nil {
		t.Error("audio over the limit was taken")
	}
	if err := a.send(t, plaudAudioAud, name, make([]byte, TranscriptMax+1), plaudClaims{Ext: "mp3"}); err != nil {
		t.Errorf("audio over a transcript's limit: %v", err)
	}
	for _, ext := range []string{"", "exe", "../x"} {
		if err := a.send(t, plaudAudioAud, name, []byte("x"), plaudClaims{Ext: ext}); err == nil {
			t.Errorf("audio of format %q was taken", ext)
		}
	}
	if err := a.send(t, plaudTranscriptAud, name, []byte("x"), plaudClaims{Ext: "mp3"}); err != nil {
		t.Fatal(err) // a transcript's JWT never makes audio
	}
	if files, _ := filepath.Glob(filepath.Join(plaudPhoneDir(a.f.settings.Load()), "*.exe")); len(files) != 0 {
		t.Errorf("files = %v", files)
	}
	// A transcript's JWT does not pass for an audio upload's.
	if err := a.send(t, plaudTranscriptAud, name, make([]byte, TranscriptMax+1), plaudClaims{}); err == nil {
		t.Error("a transcript over its limit was taken")
	}
}

// wavOf is a 16 kHz mono 16-bit WAV of n seconds of silence.
func wavOf(seconds int) []byte {
	data := make([]byte, 44+seconds*32000)
	copy(data, "RIFF")
	copy(data[8:], "WAVEfmt ")
	data[28], data[29] = 0x00, 0x7d // byte rate 32000, little-endian
	copy(data[36:], "data")
	return data
}

// A wake-word recording comes as audio alone: Fridolin transcribes it once,
// keeps the transcript, and hands it over like a Plaud recording that says
// where it came from. A transcription that fails leaves it waiting.
func TestPlaudWakeRecordingIsTranscribedAndHandedOver(t *testing.T) {
	a := newAudioPhone(t)
	var mu sync.Mutex
	var calls []string
	fail := true
	a.m.SetTranscribe(func(_ context.Context, brain string, audio []byte, filename string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, brain+" "+filename)
		if fail {
			return "", os.ErrDeadlineExceeded
		}
		return " Remind me to call the dentist tomorrow. ", nil
	})
	name := "2026-12-31_09-15-00"
	if err := a.send(t, plaudAudioAud, name, wavOf(75), plaudClaims{Ext: "wav", Src: plaudWakeSrc}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && func() bool { mu.Lock(); defer mu.Unlock(); return len(calls) == 0 }(); i++ {
		a.m.Poll(context.Background())
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(a.got) != 0 || len(calls) == 0 {
		t.Fatalf("a failed transcription: handed %d, %d calls", len(a.got), len(calls))
	}
	fail = false
	mu.Unlock()
	a.m.update(func(st *plaudState) error { // the retry's wait is over
		for _, it := range st.Pending {
			it.NextTry = time.Time{}
		}
		return nil
	})
	got := a.handed(t)
	mu.Lock()
	defer mu.Unlock()
	if calls[len(calls)-1] != "p "+name+".wav" {
		t.Errorf("transcribe calls = %v", calls)
	}
	if len(got.paths) != 2 || !strings.HasSuffix(got.paths[1], ".wav") {
		t.Fatalf("paths = %v", got.paths)
	}
	if data, _ := os.ReadFile(got.paths[0]); !strings.Contains(string(data), "Remind me to call the dentist tomorrow.") {
		t.Errorf("transcript = %q", data)
	}
	for _, want := range []string{`[Plaud] New recording "Hey Frido recording"`, "01:15", `wake word "Hey Frido"`, "The original audio is attached too"} {
		if !strings.Contains(got.text, want) {
			t.Errorf("message lacks %q: %q", want, got.text)
		}
	}
	if kept, err := os.ReadFile(filepath.Join(plaudPhoneDir(a.f.settings.Load()), name+".txt")); err != nil || !strings.Contains(string(kept), "dentist") {
		t.Errorf("the kept transcript: %q, %v", kept, err)
	}
}

func TestPlaudAudioOfUnknownSourceIsRefused(t *testing.T) {
	a := newAudioPhone(t)
	if err := a.send(t, plaudAudioAud, "2026-12-31_09-15-00", wavOf(1), plaudClaims{Ext: "wav", Src: "pin"}); err == nil {
		t.Error("audio with src pin was taken")
	}
}

func TestWavDuration(t *testing.T) {
	if d := wavDuration(wavOf(75)); d != 75*time.Second {
		t.Errorf("wavDuration = %v", d)
	}
	if d := wavDuration(bytes.Repeat([]byte("mp3!"), 100)); d != 0 {
		t.Errorf("an mp3's duration = %v", d)
	}
}
