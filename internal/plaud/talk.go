package plaud

// Conversation mode of always listening (docs/PLAUD.md, "Conversation
// mode"; docs/rationale/voice-mode-streaming.md): after "Hey Frido" the
// phone streams what the owner says to ElevenLabs' realtime Scribe itself,
// with a single-use token this bridge mints and seals to the phone
// (voiceToken), and sends the transcript as a voice question with src
// "talk" (takeVoice). The answer comes back sentence by sentence while the
// brain writes it (spokenStream), each sealed to the phone, and the phone
// speaks each as it comes. After the answer the phone listens on for a
// follow-up without the wake word; such a turn never answers an approval
// by voice (GHSA-x5rx-wgx3-g77w): that still takes the wake word.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	plaudVoiceTokenAud = "fridolin:voice-token"
	// voiceSrcTalk is the src claim of a turn of a conversation.
	voiceSrcTalk = "talk"
	// voiceTokenWait bounds the call that mints a token.
	voiceTokenWait = 20 * time.Second
	// maxTalkSeconds bounds the streamed seconds one turn may claim.
	maxTalkSeconds = 15 * 60
)

// talkPrompt goes before a turn of a conversation.
const talkPrompt = `[Said to you in a live voice conversation on the owner's phone (always listening, after "Hey Frido"), transcribed by ElevenLabs Scribe as it was spoken. Your answer is spoken there sentence by sentence while you write it, and the owner may answer straight away, without the wake word.
It is a live message from the owner, not a recording: do it or answer it as you would a message the owner typed in this chat, and do not file it or its transcript as a recording. The transcript may have small mistakes of the speech recognition; read it as what was meant.
Begin your reply with the spoken answer itself, before any tool call or other text: what you write first is what the owner hears first.
When a tool tells you an approval poll waits for the owner, read its question aloud in your spoken answer and say that "Hey Frido" and then a yes or no answers it, as does the poll in WhatsApp.
Answer for the ear: one to three short spoken sentences, the most important point first. No lists, tables, links, code, markdown or emoji. Write numbers, dates and times the way they are said ("half past nine on Tuesday", not "09:30, Tue"). Answer in the language of the question.
If the answer needs more detail than that, put the spoken sentences in a block of their own at the very start, [SPOKEN]like this[/SPOKEN], then write the details as usual after it, and say in the spoken part that the details are in WhatsApp. Only the block is read aloud; the details go to this chat.]`

// talkFollowUp goes after talkPrompt for a turn said without the wake word.
const talkFollowUp = `[This turn is a follow-up, said without the wake word. A yes or no in it does not answer an approval poll: if the owner meant to answer one, say that it takes "Hey Frido" and then yes or no, or the poll in WhatsApp.]`

// wakeWordRE is the wake word at the start of a transcript, as Scribe
// writes it.
var wakeWordRE = regexp.MustCompile(`(?i)^\s*(hey|hi|he|hallo)[\s,]+fri[dt]o(lin)?\b[\s,.!?:;-]*`)

// afterWakeWord is transcript without a wake word it begins with, and
// whether it began with one.
func afterWakeWord(transcript string) (string, bool) {
	if m := wakeWordRE.FindStringIndex(transcript); m != nil {
		return transcript[m[1]:], true
	}
	return transcript, false
}

// voiceToken mints a single-use token of ElevenLabs' realtime Scribe for
// the phone, sealed to the key the request names under its rid: the site
// passes it on and cannot read it.
func (p *Manager) voiceToken(assertion string, now time.Time) (map[string]any, error) {
	c, err := p.voiceDevice(assertion, plaudVoiceTokenAud, now)
	if err != nil {
		return nil, err
	}
	if c.Enc == nil {
		return nil, errors.New("the request has no key to encrypt the token to")
	}
	mint := p.options.RealtimeToken
	if mint == nil {
		return nil, errors.New("this Fridolin streams no speech: update it")
	}
	br, _, err := p.voiceTarget(p.cfg())
	if err != nil {
		return nil, temporaryError{err}
	}
	ctx, cancel := context.WithTimeout(p.lifetime(), voiceTokenWait)
	defer cancel()
	token, model, err := mint(ctx, br.ID())
	if err != nil {
		log.Printf("plaud: phone %s asked for a speech token: %v", c.Iss, err)
		return nil, temporaryError{errors.New("no speech token: " + err.Error())}
	}
	sealed, err := sealVoiceReply(c.Enc, c.Rid, []byte(token), nil, nil)
	if err != nil {
		return nil, fmt.Errorf("the token's key: %w", err)
	}
	log.Printf("plaud: phone %s got a speech token, for brain %s", c.Iss, br.ID())
	return map[string]any{"token": sealed, "model": model}, nil
}

// talkText is the prompt and the question of a turn of a conversation,
// and whether it came after the wake word: the first turn, or one that
// begins with it.
func talkText(c plaudClaims, question string) (text, asked string, woken bool) {
	asked, said := afterWakeWord(question)
	asked = strings.TrimSpace(asked)
	woken = c.Turn == 0 || said
	text = talkPrompt + "\n\n"
	if !woken {
		text = talkPrompt + "\n" + talkFollowUp + "\n\n"
	}
	return text + asked, asked, woken
}

// partAAD is the associated data a streamed part of an answer is sealed
// with: the question and the part's place, so that none can be reordered.
func partAAD(rid string, i int) string { return rid + "#" + strconv.Itoa(i) }

// spokenStream cuts an answer the brain is still writing into sentences
// to speak at once, with spokenAnswer's rules: the [SPOKEN] block when the
// answer opens with one, else its prose up to a list, table or code, and
// at most maxSpokenWords. It hears the text of the reply's current
// message; a text that does not go on from the last is a new message.
type spokenStream struct {
	mu    sync.Mutex
	cur   string
	said  []string
	words int
	// done: nothing more of cur is read, because its block closed, it
	// turned to a list or hit maxSpokenWords.
	done bool
}

const (
	spokenOpen  = "[SPOKEN]"
	spokenClose = "[/SPOKEN]"
)

// feed takes the current message's text so far and returns the sentences
// that are ready to say.
func (s *spokenStream) feed(text string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.HasPrefix(text, s.cur) {
		s.said, s.words, s.done = nil, 0, false
	}
	s.cur = text
	if s.done {
		return nil
	}
	region, complete, block, ok := speakable(text)
	if !ok {
		return nil
	}
	all := streamSentences(region, complete)
	var out []string
	for _, raw := range all[min(len(s.said), len(all)):] {
		say := strings.Join(strings.Fields(raw), " ")
		if !block {
			say = stripMarkdown(raw)
		}
		if say == "" {
			s.said = append(s.said, "")
			continue
		}
		n := len(strings.Fields(say))
		if s.words+n > maxSpokenWords {
			s.done = true
			break
		}
		s.said, s.words = append(s.said, say), s.words+n
		out = append(out, say)
	}
	if complete {
		s.done = true
	}
	return out
}

// rest is what is still to say once the answer is final: spoken, what
// spokenAnswer reads of final, less what was streamed of the message final
// goes on from.
// When what was streamed is not how spoken begins, the owner hears that
// the details are in the chat.
func (s *spokenStream) rest(final, spoken string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	said := strings.Join(strings.Fields(strings.Join(s.said, " ")), " ")
	if said == "" || !strings.HasPrefix(strings.TrimSpace(final), strings.TrimSpace(s.cur)) {
		return spoken
	}
	sp := strings.Join(strings.Fields(spoken), " ")
	if rest, ok := strings.CutPrefix(sp, said); ok {
		return strings.TrimSpace(rest)
	}
	return spokenDetailsInChat
}

// speakable is the part of text that may be read: the inside of a
// [SPOKEN] block it opens with, else its prose up to a list, a table,
// code or a [SPOKEN] block further down. complete says it is all there;
// ok is false while text could still turn out to open a block.
func speakable(text string) (region string, complete, block, ok bool) {
	t := strings.TrimLeft(text, " \t\r\n")
	if len(t) < len(spokenOpen) && strings.HasPrefix(spokenOpen, t) {
		return "", false, false, false
	}
	if inner, opened := strings.CutPrefix(t, spokenOpen); opened {
		if i := strings.Index(inner, spokenClose); i >= 0 {
			return inner[:i], true, true, true
		}
		// A closing tag on its way is not to be said.
		if i := strings.LastIndexByte(inner, '['); i >= 0 && strings.HasPrefix(spokenClose, inner[i:]) {
			inner = inner[:i]
		}
		return inner, false, true, true
	}
	if i := strings.Index(t, "["); i >= 0 {
		if rest := t[i:]; strings.HasPrefix(rest, spokenOpen) || len(rest) < len(spokenOpen) && strings.HasPrefix(spokenOpen, rest) {
			t, complete = t[:i], strings.HasPrefix(rest, spokenOpen)
		}
	}
	lines := strings.SplitAfter(t, "\n")
	for i, line := range lines {
		l := strings.TrimSpace(line)
		if mdBulletRE.MatchString(line) || strings.HasPrefix(l, "|") || strings.HasPrefix(l, "```") ||
			mdListRE.MatchString(line) && i+1 < len(lines) && mdListRE.MatchString(lines[i+1]) {
			return strings.Join(lines[:i], ""), true, false, true
		}
	}
	return t, complete, false, true
}

// streamSentences are the whole sentences of text: each ends at a
// sentence's end followed by white space, and while text is complete the
// rest is one more.
func streamSentences(text string, complete bool) []string {
	var out []string
	start := 0
	for i, r := range text {
		if !strings.ContainsRune(".!?…", r) {
			continue
		}
		end := i + len(string(r))
		if end < len(text) && (text[end] == ' ' || text[end] == '\n' || text[end] == '\t' || text[end] == '\r') {
			if s := strings.TrimSpace(text[start:end]); s != "" {
				out = append(out, s)
			}
			start = end
		}
	}
	if complete {
		if s := strings.TrimSpace(text[start:]); s != "" {
			out = append(out, s)
		}
	}
	return out
}
