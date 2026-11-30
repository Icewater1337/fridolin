package plaud

import (
	"strings"
	"testing"
)

func TestVoiceYesNo(t *testing.T) {
	for text, want := range map[string]string{
		"Yes.": "yes", " Ja, bitte! ": "yes", "[00:00 - 00:01] Speaker 1: Okay.": "yes", "Go ahead": "yes",
		"Nein.": "no", "No thanks": "no", "Nope!": "no",
		"yes and also write to Martin": "", "Ich weiß nicht": "", "": "", "maybe": "", "no no no no": "",
	} {
		yes, ok := voiceYesNo(text)
		got := ""
		if ok {
			got = map[bool]string{true: "yes", false: "no"}[yes]
		}
		if got != want {
			t.Errorf("%q = %q, want %q", text, got, want)
		}
	}
}

// A spoken yes goes to the vote and not to the brain, and only when the
// vote took it; any other question still reaches the brain.
func TestSpokenYesIsAVoteNotAQuestion(t *testing.T) {
	p, _, rec, phone, enc := voiceTest(t, "")
	var votes []bool
	took := true
	p.SetVoiceVote(func(jid string, yes bool) (string, bool) {
		if jid != "15551234567@s.whatsapp.net" {
			t.Errorf("jid = %q", jid)
		}
		votes = append(votes, yes)
		return "Approved.", took
	})
	got, err := voiceAsk(t, p, phone, enc, "dev_1", voiceTestRid, "Ja.")
	if err != nil || got["state"] != voiceDone || len(rec.asked) != 0 || len(votes) != 1 || !votes[0] {
		t.Fatalf("ask = %v, %v, asked %q, votes %v", got, err, rec.asked, votes)
	}
	m, err := voiceFetch(t, p, phone, "dev_1", voiceTestRid)
	if err != nil || m["state"] != voiceDone {
		t.Fatalf("fetch = %v, %v", m, err)
	}
	if s := openVoiceReply(t, enc, voiceTestRid, m["reply"].(map[string]any)); s != "Approved." {
		t.Errorf("answer = %q", s)
	}
	// Nothing to vote on: the words go to the brain.
	took = false
	if _, err := voiceAsk(t, p, phone, enc, "dev_1", "q_aaaaaaaaaaaaaaaa", "No"); err != nil || len(rec.asked) != 1 || !strings.HasSuffix(rec.asked[0], "No") {
		t.Errorf("asked %q, %v", rec.asked, err)
	}
	// A longer request is never a vote.
	if _, err := voiceAsk(t, p, phone, enc, "dev_1", "q_bbbbbbbbbbbbbbbb", "Yes and write to Martin"); err != nil || len(votes) != 2 {
		t.Errorf("votes %v, %v", votes, err)
	}
}
