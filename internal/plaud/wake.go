package plaud

// Always listening (docs/PLAUD.md, "Always listening"): what the owner says
// after the wake word "Hey Frido" is a live question to the voice brain,
// answered aloud on the phone, as a voice question is (voice.go). The phone
// uploads the clip as audio (aud fridolin:plaud-audio, src "wake") with the
// question's id and its answer key; Fridolin transcribes it at once and
// hands the text over. The audio stays in memory only: nothing goes to the
// upload inbox, the Plaud brain or its transcripts.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/textx"
)

// wakeTranscribeWait bounds the transcription of one clip.
const wakeTranscribeWait = 2 * time.Minute

// wakePrompt goes before what the owner said after the wake word.
const wakePrompt = `[Said to you after the wake word "Hey Frido" on the owner's phone (always listening), transcribed by ElevenLabs Scribe. Your answer is read aloud there.
It is a live message from the owner, not a recording: do it or answer it as you would a message the owner typed in this chat, and do not file it or its transcript as a recording. The transcript may have small mistakes of the speech recognition; read it as what was meant.
When a tool tells you an approval poll waits for the owner, read its question aloud in your spoken answer and say that a spoken yes or no answers it, as does the poll in WhatsApp.
Answer for the ear: one to three short spoken sentences, the most important point first. No lists, tables, links, code, markdown or emoji. Write numbers, dates and times the way they are said ("half past nine on Tuesday", not "09:30, Tue"). Answer in the language of the question.
If the answer needs more detail than that, put the spoken sentences in a block of their own, [SPOKEN]like this[/SPOKEN], then write the details as usual after it, and say in the spoken part that the details are in WhatsApp. Only the block is read aloud; the details go to this chat.]`

// takeWake asks the voice brain what the owner said in audio, phone c's
// clip after the wake word: it keeps the question as waiting, transcribes
// the clip and hands the text over, both in the background, so that the
// upload's answer comes at once and the phone fetches the spoken answer
// (voiceReply). The same clip again (a retry whose answer got lost) asks
// nothing new.
func (p *Manager) takeWake(cfg *Snapshot, c plaudClaims, audio []byte, now time.Time) error {
	if !voiceIDRE.MatchString(c.Rid) || c.Enc == nil {
		return errors.New("this wake-word recording comes from an older app, which Fridolin no longer takes: update the app")
	}
	if _, err := c.Enc.publicKey(); err != nil {
		return fmt.Errorf("the answer's key: %w", err)
	}
	key := voiceKey(c.Iss, c.Rid)
	if q, _ := p.voice.lookup(key, now); q != nil {
		return nil
	}
	// A missing voice brain or transcriber is a setting not made yet: the
	// phone keeps the clip and sends it again (options.go, Transcribe).
	br, jid, err := p.voiceTarget(cfg)
	if err != nil {
		return temporaryError{err}
	}
	transcribe := p.options.Transcribe
	if transcribe == nil {
		return temporaryError{errors.New("nothing here transcribes a wake-word recording")}
	}
	if err := p.voice.add(key, &voiceQuestion{state: voiceWaiting, asked: now, key: *c.Enc}); err != nil {
		return err
	}
	p.noteUpload(c.Iss, now)
	log.Printf("plaud: phone %s sent what was said after the wake word (%d KB), for brain %s", c.Iss, len(audio)>>10, br.ID())
	go func() {
		fail := func(msg string) {
			p.voice.end(key, func(q *voiceQuestion) { q.state, q.err = voiceFailed, msg })
		}
		ctx, cancel := context.WithTimeout(p.lifetime(), wakeTranscribeWait)
		defer cancel()
		start := time.Now()
		text, err := transcribe(ctx, br.ID(), audio, c.Name+"."+c.Ext)
		if err != nil {
			// The error in full goes to the log only.
			log.Printf("plaud: phone %s, wake-word question %s: transcribing it failed: %v", c.Iss, c.Rid, err)
			fail("what was said could not be transcribed")
			return
		}
		text = strings.TrimSpace(text)
		log.Printf("plaud: phone %s, wake-word question %s: transcribed in %s", c.Iss, c.Rid, time.Since(start).Round(time.Millisecond))
		if text == "" {
			// Nothing said after all: a misheard wake word. Nothing to answer.
			p.voice.end(key, func(q *voiceQuestion) { q.state = voiceDone })
			return
		}
		text = textx.Truncate(text, VoiceQuestionMax)
		if err := p.askVoiceBrain(p.cfg(), br, jid, c, text, wakePrompt+"\n\n"+text, nil, true); err != nil {
			log.Printf("plaud: phone %s, wake-word question %s: brain %s did not take it: %v", c.Iss, c.Rid, br.ID(), err)
			fail("the brain did not take the question; the dashboard says why")
		}
	}()
	return nil
}
