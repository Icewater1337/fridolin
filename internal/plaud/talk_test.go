package plaud

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSpokenStreamSaysSentencesAsTheyAreWritten(t *testing.T) {
	t.Parallel()
	feed := func(s *spokenStream, parts ...string) (out [][]string) {
		text := ""
		for _, p := range parts {
			text += p
			out = append(out, s.feed(text))
		}
		return out
	}
	// A [SPOKEN] block: only its inside, a sentence once the next begins,
	// the last when the block closes; the details after it are not said.
	var s spokenStream
	got := feed(&s, "[SPO", "KEN]Morgen um neun ", "ist das Meeting. Die Agenda", " steht in WhatsApp.[/SPO", "KEN]\n\n- Punkt eins.\n- zwei.")
	want := [][]string{nil, nil, {"Morgen um neun ist das Meeting."}, nil, {"Die Agenda steht in WhatsApp."}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("block: %q", got)
	}
	final := "[SPOKEN]Morgen um neun ist das Meeting. Die Agenda steht in WhatsApp.[/SPOKEN]\n\n- Punkt eins.\n- zwei."
	spoken, _ := spokenAnswer(final)
	if r := s.rest(final, spoken); r != "" {
		t.Errorf("rest after the whole block = %q", r)
	}

	// Prose: without markdown, up to a list, whose items are not said.
	s = spokenStream{}
	got = feed(&s, "Du hast **drei** Termine. Der ", "erste ist um 3.5 Uhr", ".\n- Zahnarzt\n- Post")
	want = [][]string{{"Du hast drei Termine."}, nil, {"Der erste ist um 3.5 Uhr."}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("prose: %q", got)
	}
	final = "Du hast **drei** Termine. Der erste ist um 3.5 Uhr.\n- Zahnarzt\n- Post\n- Bank"
	spoken, _ = spokenAnswer(final)
	if r := s.rest(final, spoken); r != spokenDetailsInChat {
		t.Errorf("rest of a list = %q (spoken %q)", r, spoken)
	}

	// The rest of a short answer follows what was streamed of it.
	s = spokenStream{}
	feed(&s, "Ja. Es regnet ", "morgen")
	if r := s.rest("Ja. Es regnet morgen.", "Ja. Es regnet morgen."); r != "Es regnet morgen." {
		t.Errorf("rest = %q", r)
	}
	// A preamble in an earlier message: the final message is said whole.
	s = spokenStream{}
	feed(&s, "Ich schaue nach. ")
	if got := s.feed("Es ist sonnig. "); !reflect.DeepEqual(got, []string{"Es ist sonnig."}) {
		t.Errorf("new message: %q", got)
	}
	if r := s.rest("Es ist sonnig. Und warm.", "Es ist sonnig. Und warm."); r != "Und warm." {
		t.Errorf("rest of the new message = %q", r)
	}
	s = spokenStream{}
	feed(&s, "Ich schaue nach. ")
	if r := s.rest("Sonnig.", "Sonnig."); r != "Sonnig." {
		t.Errorf("nothing of the final message streamed: %q", r)
	}

	// At most maxSpokenWords, at a sentence's end.
	s = spokenStream{}
	long := strings.Repeat("Eins zwei drei vier fünf sechs sieben acht neun zehn. ", 8)
	n := 0
	for _, x := range s.feed(long) {
		n += len(strings.Fields(x))
	}
	if n != maxSpokenWords || s.feed(long+"Mehr. ") != nil {
		t.Errorf("%d words said of a long answer", n)
	}
	// A block further down ends the prose before it.
	s = spokenStream{}
	if got := s.feed("Okay. Hier [SPOKEN]x. y[/SPOKEN]"); !reflect.DeepEqual(got, []string{"Okay.", "Hier"}) {
		t.Errorf("block further down: %q", got)
	}
}

func TestAfterWakeWord(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][2]string{
		"Hey Frido, ja.":          {"ja.", "y"},
		"hey fridolin was gibt's": {"was gibt's", "y"},
		"Hallo Frido":             {"", "y"},
		"Ja bitte.":               {"Ja bitte.", ""},
		"Hey Fridolinchen":        {"Hey Fridolinchen", ""},
	} {
		got, ok := afterWakeWord(in)
		if got != want[0] || ok != (want[1] == "y") {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
}

// talkAsk asks as a turn of a conversation.
func talkAsk(t *testing.T, p *Manager, phone serviceTestPhone, enc *ecdh.PrivateKey, rid, question string, turn int, sec float64) (map[string]any, error) {
	t.Helper()
	now := time.Now().Unix()
	sum := sha256.Sum256([]byte(question))
	tok := phone.sign(t, plaudClaims{Iss: "dev_1", Aud: plaudVoiceAud, Iat: now, Exp: now + 300, Rid: rid, Src: voiceSrcTalk, Turn: turn, Sec: sec,
		SHA256: base64.RawURLEncoding.EncodeToString(sum[:]), Enc: voiceJWK(enc)})
	return p.DeviceRequest("voice", tok, []byte(question))
}

func talkFetch(t *testing.T, p *Manager, phone serviceTestPhone, rid string, have int) map[string]any {
	t.Helper()
	now := time.Now().Unix()
	m, err := p.DeviceRequest("voice_reply", phone.sign(t, plaudClaims{Iss: "dev_1", Aud: plaudVoiceReplyAud, Iat: now, Exp: now + 300, Rid: rid, Have: have}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTalkStreamsTheAnswerSentenceBySentence(t *testing.T) {
	// Conversations need phone_upload only, as always listening does.
	p, f, rec, phone, enc := voiceTest(t, `, "voice": false`)
	var streamed []float64
	p.SetRealtime(nil, func(brain string, sec float64) {
		if brain != "p" {
			t.Errorf("brain %q", brain)
		}
		streamed = append(streamed, sec)
	})
	got, err := talkAsk(t, p, phone, enc, voiceTestRid, "Hey Frido, wie wird das Wetter?", 0, 2.5)
	if err != nil || got["state"] != voiceWaiting {
		t.Fatalf("ask = %v, %v", got, err)
	}
	if len(rec.asked) != 1 || !strings.HasPrefix(rec.asked[0], talkPrompt+"\n\n") || strings.Contains(rec.asked[0], talkFollowUp) ||
		!strings.HasSuffix(rec.asked[0], "\n\nwie wird das Wetter?") || rec.part == nil {
		t.Fatalf("the brain was asked %q", rec.asked)
	}
	if !reflect.DeepEqual(streamed, []float64{2.5}) {
		t.Errorf("streamed %v", streamed)
	}
	rec.part("Morgen wird es sonnig. Am")
	m := talkFetch(t, p, phone, voiceTestRid, 0)
	parts, _ := m["parts"].([]map[string]any)
	if m["state"] != voiceWaiting || len(parts) != 1 || m["from"] != 0 {
		t.Fatalf("fetch = %v", m)
	}
	if s := openVoiceReply(t, enc, partAAD(voiceTestRid, 0), parts[0]); s != "Morgen wird es sonnig." {
		t.Errorf("part 0 = %q", s)
	}
	// Sealed to its place: it does not open as another.
	if _, err := openVoiceReplyErr(enc, partAAD(voiceTestRid, 1), parts[0]); err == nil {
		t.Error("part 0 opened as part 1")
	}
	// A fetch that has it waits for the next.
	go func() {
		time.Sleep(50 * time.Millisecond)
		rec.part("Morgen wird es sonnig. Am Abend regnet es. Nimm")
	}()
	m = talkFetch(t, p, phone, voiceTestRid, 1)
	parts, _ = m["parts"].([]map[string]any)
	if len(parts) != 1 || m["from"] != 1 || openVoiceReply(t, enc, partAAD(voiceTestRid, 1), parts[0]) != "Am Abend regnet es." {
		t.Fatalf("second fetch = %v", m)
	}
	chat := rec.ans("Morgen wird es sonnig. Am Abend regnet es. Nimm einen Schirm mit.")
	if chat != "Morgen wird es sonnig. Am Abend regnet es. Nimm einen Schirm mit." {
		t.Errorf("chat = %q", chat)
	}
	rec.done(nil)
	m = talkFetch(t, p, phone, voiceTestRid, 2)
	if m["state"] != voiceDone || m["parts"] != nil || openVoiceReply(t, enc, voiceTestRid, m["reply"].(map[string]any)) != "Nimm einen Schirm mit." {
		t.Fatalf("final fetch = %v", m)
	}
	if out := f.dev.Outbox(); len(out) != 0 {
		t.Errorf("the phone's question went to a chat: %v", out)
	}

	// Only the wake word: nothing is asked.
	if got, err := talkAsk(t, p, phone, enc, "q_onlythewakeword", "Hey Frido.", 0, 1); err != nil || got["state"] != voiceDone || len(rec.asked) != 1 {
		t.Errorf("only the wake word: %v %v, asked %d", got, err, len(rec.asked))
	}
	// A turn that claims more than a turn can stream is refused.
	if _, err := talkAsk(t, p, phone, enc, "q_toolongstreamed", "Hallo", 1, maxTalkSeconds+1); err == nil {
		t.Error("too many seconds taken")
	}
}

func TestTalkFollowUpDoesNotApproveByVoice(t *testing.T) {
	p, _, rec, phone, enc := voiceTest(t, "")
	var votes []bool
	p.SetVoiceVote(func(string, bool) (string, bool) {
		votes = append(votes, true)
		return "Approved.", true
	})
	// A follow-up "yes" goes to the brain, which is told why it is no vote.
	if got, err := talkAsk(t, p, phone, enc, "q_followupyes0001", "Ja.", 1, 1); err != nil || got["state"] != voiceWaiting {
		t.Fatalf("follow-up = %v %v", got, err)
	}
	if len(votes) != 0 || len(rec.asked) != 1 || !strings.Contains(rec.asked[0], talkFollowUp) || !strings.HasSuffix(rec.asked[0], "Ja.") {
		t.Fatalf("votes %v, asked %q", votes, rec.asked)
	}
	// The first turn after the wake word votes, as a wake-word question does.
	if got, err := talkAsk(t, p, phone, enc, "q_firstturnyes001", "Ja.", 0, 1); err != nil || got["state"] != voiceDone || len(votes) != 1 {
		t.Fatalf("first turn = %v %v, votes %v", got, err, votes)
	}
	// So does a follow-up that begins with the wake word.
	if got, err := talkAsk(t, p, phone, enc, "q_wakeinfollowup1", "Hey Frido, ja.", 3, 1); err != nil || got["state"] != voiceDone || len(votes) != 2 {
		t.Fatalf("follow-up with the wake word = %v %v, votes %v", got, err, votes)
	}
}

func TestVoiceTokenIsSealedToThePhone(t *testing.T) {
	p, _, _, phone, enc := voiceTest(t, "")
	ask := func() (map[string]any, error) {
		now := time.Now().Unix()
		return p.DeviceRequest("voice_token", phone.sign(t, plaudClaims{Iss: "dev_1", Aud: plaudVoiceTokenAud, Iat: now, Exp: now + 300, Rid: voiceTestRid, Enc: voiceJWK(enc)}), nil)
	}
	if _, err := ask(); err == nil || !strings.Contains(err.Error(), "update it") {
		t.Errorf("without a minter: %v", err)
	}
	var brains []string
	p.SetRealtime(func(_ context.Context, brain string) (string, string, error) {
		brains = append(brains, brain)
		return "sutkn_secret", "scribe_v2_realtime", nil
	}, nil)
	m, err := ask()
	if err != nil || m["model"] != "scribe_v2_realtime" || !reflect.DeepEqual(brains, []string{"p"}) {
		t.Fatalf("token = %v, %v (%v)", m, err, brains)
	}
	if s := openVoiceReply(t, enc, voiceTestRid, m["token"].(map[string]any)); s != "sutkn_secret" {
		t.Errorf("token = %q", s)
	}
	p.SetRealtime(func(context.Context, string) (string, string, error) { return "", "", errors.New("no ElevenLabs key") }, nil)
	if _, err := ask(); err == nil || !strings.Contains(err.Error(), "no ElevenLabs key") {
		t.Errorf("minting failed: %v", err)
	}
}
