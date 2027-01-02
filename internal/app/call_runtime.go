package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/connections"
	"github.com/Icewater1337/fridolin/internal/errand"
	"github.com/Icewater1337/fridolin/internal/logx"
	"github.com/Icewater1337/fridolin/internal/manifest"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/voice"
	"github.com/Icewater1337/fridolin/internal/whatsapp"
)

// Voice calls (docs/CALLS.md), with calls.enabled: the owner calls
// Fridolin's number and talks to the brain that gets their direct
// messages, and an errand calls someone Fridolin wrote to before. Both
// are turn by turn: what the other side says, an utterance at a time,
// is transcribed through a connection (OpenAI, else ElevenLabs), and
// what Fridolin answers is read aloud by ElevenLabs. A call from anyone
// else is not taken: it rings on as before.

const (
	// callSpeechModel and callSpeechFormat are how ElevenLabs reads for a
	// call: its fast multilingual model, as the call's own PCM.
	callSpeechModel  = "eleven_flash_v2_5"
	callSpeechFormat = "pcm_16000"
	// maxSpoken is the most of an answer that is read aloud.
	maxSpoken = 1200
	// The owner's calls: how long one lasts at most, and how long a
	// silence ends it.
	ownerCallMax  = 15 * time.Minute
	ownerCallIdle = 2 * time.Minute
	// An errand's calls: how long one lasts at most and how many calls
	// errands make a day (how long one rings is waits.callRing, how long a
	// silence ends it waits.errandCallIdle).
	errandCallMax     = 10 * time.Minute
	errandCallsPerDay = 5
	// callReadyWait is how long an answered call may take until its
	// audio flows.
	callReadyWait = 15 * time.Second
)

// What Fridolin says on a call besides the answers, aloud: no emoji.
const (
	callOneMoment   = "One moment."
	callGoodbye     = "Goodbye."
	callFailed      = "Sorry, that did not work. Please say it again."
	callCantHear    = "I can't hear you, so I'll write instead. Goodbye."
	errandCallLater = "I'll get back to you on WhatsApp. Goodbye."
)

// callPrompt goes ahead of what the owner said on a call, for the brain.
const callPrompt = "(On a WhatsApp voice call: this is what the owner just said, transcribed, and your answer is read aloud to them. Answer briefly, in plain spoken sentences: no lists, markup, emoji or links.)\n\n"

var (
	errCallEnded = errors.New("the call ended")
	errCallIdle  = errors.New("nobody spoke")
	// errNoAudio: no sound came from the other side since the call's
	// audio began to flow (waits.callNoAudio), a known failure of the
	// call stack (one-way audio).
	errNoAudio = errors.New("no inbound audio")
)

// callEnd is how a call ended (docs/CALLS.md), for its audit line and
// the owner's notice.
type callEnd string

const (
	endedDeclined callEnd = "declined"  // they declined it, or a device of theirs did
	endedNoAnswer callEnd = "no_answer" // nobody picked up
	endedHungUp   callEnd = "hung_up"   // it was picked up, and one side hung up
	endedFailed   callEnd = "failed"    // the call stack or WhatsApp's server ended it
)

// callEndOf is how a call ended, and why in words, from the reason
// meowcaller's OnEnd gave (whatsapp.Call) and whether the other side had
// picked up.
func callEndOf(reason string, pickedUp bool) (callEnd, string) {
	switch {
	case strings.HasPrefix(reason, "server:"), reason == "offer_failed":
		return endedFailed, "WhatsApp's server ended it (" + reason + ")"
	case reason == "rejected", reason == "rejected_elsewhere":
		return endedDeclined, "they declined it"
	case !pickedUp && (reason == "" || reason == "hangup"):
		return endedNoAnswer, "nobody picked up"
	case !pickedUp:
		return endedNoAnswer, "nobody picked up (" + reason + ")"
	case reason == "hangup":
		return endedHungUp, "Fridolin hung up"
	case reason == "":
		return endedHungUp, "they ended it"
	default:
		return endedHungUp, "they ended it (" + reason + ")"
	}
}

// callsOn says why no call can be taken or made now: calls are off, or
// a connection they need has no key.
func (b *App) callsOn(cfg *config.Settings) error {
	switch {
	case !b.cfgs.Boot().CallsEnabled || !cfg.Calls.Enabled:
		return errors.New("calls are off: calls.enabled in config.json turns them on, after a restart (docs/CALLS.md)")
	case b.conns == nil || !b.conns.Configured(connections.ElevenLabs):
		return errors.New("calls speak through Fridolin's ElevenLabs connection, which has no key (Integrations → ElevenLabs)")
	case connectionSettingsOf(cfg).Of(connections.ElevenLabs).Voice == "":
		return errors.New("calls need the ElevenLabs connection's voice (Integrations → ElevenLabs → voice)")
	}
	return nil
}

// speak is text read aloud by ElevenLabs, as the call's PCM, paid for by
// brain's connection limit.
func (b *App) speak(ctx context.Context, brain, run, text string) ([]byte, error) {
	cfg := b.cfgs.Get()
	sp, err := b.conns.Speak(ctx, connections.BrainCaller(brain, run, connectionSettingsOf(cfg).Of(connections.ElevenLabs).BrainMonthlyUSD),
		connections.SpeakRequest{Text: text, Model: callSpeechModel, Format: callSpeechFormat})
	return sp.Audio, err
}

// transcribe is what wav says, through OpenAI when it has a key, else
// ElevenLabs.
func (b *App) transcribe(ctx context.Context, brain, run string, wav []byte) (string, error) {
	conn := connections.ElevenLabs
	if b.conns.Configured(connections.OpenAI) {
		conn = connections.OpenAI
	}
	t, err := b.conns.Transcribe(ctx, conn, connections.BrainCaller(brain, run, connectionSettingsOf(b.cfgs.Get()).Of(conn).BrainMonthlyUSD),
		connections.TranscribeRequest{Audio: connections.Audio{Data: wav, Filename: "speech.wav", ContentType: "audio/wav"}})
	return strings.TrimSpace(t.Text), err
}

// transcribeRecording is what a wake-word recording from the phone app
// says (plaud.Options.Transcribe): ElevenLabs Scribe, as tools/transcribe.py
// transcribes the brains' recordings, else OpenAI when only it has a key.
func (b *App) transcribeRecording(ctx context.Context, brain string, audio []byte, filename string) (string, error) {
	conn := connections.ElevenLabs
	if !b.conns.Configured(conn) && b.conns.Configured(connections.OpenAI) {
		conn = connections.OpenAI
	}
	ctype := mime.TypeByExtension(filepath.Ext(filename))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	t, err := b.conns.Transcribe(ctx, conn, connections.BrainCaller(brain, "", connectionSettingsOf(b.cfgs.Get()).Of(conn).BrainMonthlyUSD),
		connections.TranscribeRequest{Audio: connections.Audio{Data: audio, Filename: filename, ContentType: ctype}})
	return t.Text, err
}

// realtimeToken is a single-use token of ElevenLabs' streaming Scribe for
// the phone app's conversations (plaud.Options.RealtimeToken), which
// brain's ElevenLabs limit pays for.
func (b *App) realtimeToken(ctx context.Context, brain string) (string, string, error) {
	tok, err := b.conns.RealtimeToken(ctx, connections.BrainCaller(brain, "", connectionSettingsOf(b.cfgs.Get()).Of(connections.ElevenLabs).BrainMonthlyUSD))
	return tok, connections.RealtimeModel, err
}

// streamedSpeech counts what the phone streamed with such a token.
func (b *App) streamedSpeech(brain string, seconds float64) {
	b.conns.RecordStreamed(connections.BrainCaller(brain, "", connectionSettingsOf(b.cfgs.Get()).Of(connections.ElevenLabs).BrainMonthlyUSD), seconds)
}

// voiceSession is one call, turn by turn: it listens for what the other
// side says, an utterance at a time, and reads Fridolin's words aloud,
// not listening meanwhile.
type voiceSession struct {
	b          *App
	call       whatsapp.Call
	brain, run string

	ended, ready, deaf                     chan struct{}
	endOnce, readyOnce, deafOnce, hangOnce sync.Once
	heard                                  chan []float32

	mu       sync.Mutex
	seg      voice.Segmenter
	speaking bool
	// frames counts what came from the other side, and noAudio checks
	// that some did once the audio flows. pickedUp: they answered, or
	// Fridolin did.
	frames   int
	noAudio  *time.Timer
	pickedUp bool
	// how and why the call ended: the first of meowcaller's end and
	// Fridolin's own decision to hang up (endAs).
	how callEnd
	why string
}

// newVoiceSession follows call; answered: Fridolin answered it.
func (b *App) newVoiceSession(call whatsapp.Call, brain, run string, answered bool) *voiceSession {
	v := &voiceSession{b: b, call: call, brain: brain, run: run, pickedUp: answered,
		ended: make(chan struct{}), ready: make(chan struct{}), deaf: make(chan struct{}), heard: make(chan []float32, 4)}
	noAudio := b.waits.callNoAudio
	call.OnEnd(func(reason string) {
		v.endOnce.Do(func() {
			log.Printf("call %s: ended (%s)", run, reason)
			v.mu.Lock()
			how, why := callEndOf(reason, v.pickedUp)
			v.endAsLocked(how, why)
			if v.noAudio != nil {
				v.noAudio.Stop()
			}
			v.mu.Unlock()
			close(v.ended)
		})
	})
	call.OnPeerAccept(func() {
		v.mu.Lock()
		v.pickedUp = true
		v.mu.Unlock()
	})
	call.OnReady(func() {
		v.readyOnce.Do(func() {
			v.mu.Lock()
			v.pickedUp = true
			if noAudio > 0 {
				v.noAudio = time.AfterFunc(noAudio, v.checkHeard)
			}
			v.mu.Unlock()
			close(v.ready)
		})
	})
	call.Listen(v.frame)
	return v
}

// heardNothing reports whether no sound came from the other side yet.
func (v *voiceSession) heardNothing() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.frames == 0
}

// checkHeard gives up on a call that brought no sound since its audio
// began to flow: listen then says so.
func (v *voiceSession) checkHeard() {
	if v.heardNothing() {
		v.deafOnce.Do(func() { close(v.deaf) })
	}
}

// endAs keeps how the call ended and why, unless that is known already.
func (v *voiceSession) endAs(how callEnd, why string) {
	v.mu.Lock()
	v.endAsLocked(how, why)
	v.mu.Unlock()
}

func (v *voiceSession) endAsLocked(how callEnd, why string) {
	if v.how == "" {
		v.how, v.why = how, why
	}
}

// outcome is how the call ended and why; for a call still on that
// nothing was kept for, that Fridolin hangs up.
func (v *voiceSession) outcome() (callEnd, string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.how == "" {
		return endedHungUp, "Fridolin hung up"
	}
	return v.how, v.why
}

// hangup ends the call, once.
func (v *voiceSession) hangup() {
	v.hangOnce.Do(func() {
		v.endAs(endedHungUp, "Fridolin hung up")
		_ = v.call.Hangup()
	})
}

// frame takes 60 ms of what the other side says.
func (v *voiceSession) frame(f []float32) {
	v.mu.Lock()
	v.frames++
	if v.speaking {
		v.mu.Unlock()
		return
	}
	u, ok := v.seg.Feed(f)
	v.mu.Unlock()
	if ok {
		select {
		case v.heard <- u:
		default: // a turn is in flight: what comes meanwhile waits for none
		}
	}
}

// waitReady reports whether the call's audio flows within d.
func (v *voiceSession) waitReady(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-v.ready:
		return true
	case <-v.ended:
	case <-ctx.Done():
	case <-t.C:
	}
	return false
}

// notReady keeps why the call's audio did not come to flow and returns
// it: the call ended (they declined, say), nobody picked up, or it was
// picked up and the audio did not start.
func (v *voiceSession) notReady() (callEnd, string) {
	v.mu.Lock()
	if v.pickedUp {
		v.endAsLocked(endedFailed, "the audio did not start")
	} else {
		v.endAsLocked(endedNoAnswer, "nobody picked up")
	}
	v.mu.Unlock()
	return v.outcome()
}

// say reads text aloud and returns once it played.
func (v *voiceSession) say(ctx context.Context, text string) error {
	text = voice.Speakable(text, maxSpoken)
	if text == "" {
		return nil
	}
	select {
	case <-v.ended:
		return errCallEnded
	default:
	}
	pcm, err := v.b.speak(ctx, v.brain, v.run, text)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.speaking = true
	v.seg.Reset()
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		v.speaking = false
		v.seg.Reset()
		v.mu.Unlock()
		// What came while Fridolin spoke is its own voice or the line's.
		for len(v.heard) > 0 {
			<-v.heard
		}
	}()
	played := v.call.Say(pcm)
	length := time.Duration(len(pcm)/2) * time.Second / voice.SampleRate
	t := time.NewTimer(length + 5*time.Second)
	defer t.Stop()
	select {
	case <-played:
	case <-t.C:
	case <-v.ended:
		return errCallEnded
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// listen returns what the other side says next, transcribed: errCallIdle
// after idle without a word, errCallEnded once the call is over,
// errNoAudio when no sound came from them at all.
func (v *voiceSession) listen(ctx context.Context, idle time.Duration) (string, error) {
	t := time.NewTimer(idle)
	defer t.Stop()
	deaf := v.deaf
	for {
		select {
		case <-deaf:
			if v.heardNothing() {
				return "", errNoAudio
			}
			deaf = nil // sound came just after the check
		case u := <-v.heard:
			text, err := v.b.transcribe(ctx, v.brain, v.run, voice.WAV(u))
			if err != nil {
				return "", fmt.Errorf("transcribing: %w", err)
			}
			if text != "" {
				return text, nil
			}
		case <-t.C:
			return "", errCallIdle
		case <-v.ended:
			return "", errCallEnded
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// auditCall writes one step of call id with number to the audit log.
func (b *App) auditCall(brain, id, number, detail, outcome string) {
	b.audit.Append(audit.Entry{Kind: audit.VoiceCall, Brain: brain, Run: "call:" + id, ID: id, Chat: logx.MaskJID(number, "", ""), Detail: detail, Outcome: outcome})
}

// takeCall takes a call to Fridolin's number: the owner's (a number in
// allowed_numbers) is answered and goes to the brain that gets their
// direct messages; anyone else's rings on, untouched.
func (b *App) takeCall(call whatsapp.Call) {
	cfg := b.cfgs.Get()
	peer, number := call.Peer()
	who := logx.MaskJID(peer.User, "", peer.Server)
	if !number || !b.isOwner(peer.User) {
		log.Printf("call from %s: not taken (not in allowed_numbers)", who)
		return
	}
	if err := b.callsOn(cfg); err != nil {
		log.Printf("call from %s: not taken: %v", who, err)
		return
	}
	jid := chat.DMJID(peer.User)
	br := b.brainMgr.BrainFor(jid, false)
	if br == nil {
		log.Printf("call from %s: not taken: no brain gets direct messages", who)
		return
	}
	id := "c" + randomToken(7)
	if err := call.Answer(); err != nil {
		log.Printf("call from %s: answering: %v", who, err)
		return
	}
	b.auditCall(br.ID(), id, peer.User, "answered", "the owner called")
	v := b.newVoiceSession(call, br.ID(), "call:"+id, true)
	turns := 0
	defer func() {
		v.hangup()
		how, why := v.outcome()
		b.auditCall(br.ID(), id, peer.User, "ended", fmt.Sprintf("%s (%s), %d turn(s)", how, why, turns))
		if how != endedFailed {
			return
		}
		// The call did not work: the owner goes on in the chat.
		notice := outboundmsg.OwnerCallFailedNotice(why)
		if why == errNoAudio.Error() {
			notice = outboundmsg.OwnerCallNoAudioNotice
		}
		if err := b.outbox.Text(context.Background(), jid, notice, b.cfgs.Get().MaxChunkSize); err != nil {
			log.Printf("call %s: telling the owner: %v", id, err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), ownerCallMax)
	defer cancel()
	if !v.waitReady(ctx, callReadyWait) {
		v.notReady()
		return
	}
	if err := v.say(ctx, cfg.Calls.GreetingOrDefault()); err != nil {
		log.Printf("call %s: greeting: %v", id, err)
		v.endAs(endedFailed, "the greeting could not be read aloud: "+err.Error())
		return
	}
	for {
		text, err := v.listen(ctx, ownerCallIdle)
		switch {
		case errors.Is(err, errNoAudio):
			v.endAs(endedFailed, errNoAudio.Error())
			_ = v.say(context.Background(), callCantHear)
			return
		case errors.Is(err, errCallIdle):
			v.endAs(endedHungUp, "nobody spoke")
			_ = v.say(context.Background(), callGoodbye)
			return
		case errors.Is(err, context.DeadlineExceeded):
			v.endAs(endedHungUp, "the call's time ran out")
			_ = v.say(context.Background(), callGoodbye)
			return
		case errors.Is(err, errCallEnded), errors.Is(err, context.Canceled):
			return
		case err != nil:
			log.Printf("call %s: %v", id, err)
			if v.say(ctx, callFailed) != nil {
				return
			}
			continue
		}
		turns++
		answer, err := b.askByVoice(br, jid, peer.User, text)
		if err != nil {
			log.Printf("call %s: the brain did not take it: %v", id, err)
			if v.say(ctx, callFailed) != nil {
				return
			}
			continue
		}
		if v.say(ctx, callOneMoment) != nil {
			return
		}
		var reply string
		select {
		case reply = <-answer:
		case <-v.ended:
			return
		case <-ctx.Done():
			v.endAs(endedHungUp, "the call's time ran out")
			_ = v.say(context.Background(), callGoodbye)
			return
		}
		if reply == "" {
			reply = callFailed
		}
		if v.say(ctx, reply) != nil {
			return
		}
	}
}

// askByVoice hands br what the owner said on a call, as their own words
// (chat.SourceCall), and returns the channel its answer comes on: "" for
// a run that failed or did not answer. The answer is read aloud, not
// sent to the chat.
func (b *App) askByVoice(br *brain.Brain, jid, sender, text string) (<-chan string, error) {
	out := make(chan string, 1)
	send := func(s string) {
		select {
		case out <- s:
		default:
		}
	}
	m := brain.Inbound{Inbound: chat.Inbound{JID: jid, Brain: br.ID(), Sender: sender, Text: callPrompt + text, Source: chat.SourceCall, At: time.Now(),
		Answer: func(t string) string { send(t); return t }, AnswerOnly: true,
		Done: func(error) { send("") }, GitHub: br.Manifest().GitHub}}
	_, _, _, err := b.brainMgr.Submit(m)
	return out, err
}

// placeCallTo calls number for an errand.
func (b *App) placeCallTo(ctx context.Context, number string) (whatsapp.Call, error) {
	if b.core.lost.Load() {
		return nil, errors.New("this bridge lost the core lease")
	}
	if b.hooks.placeCall != nil {
		return b.hooks.placeCall(ctx, number)
	}
	if b.placeCall == nil {
		return nil, whatsapp.ErrCallsOff
	}
	return b.placeCall(ctx, number)
}

// errandCallsReady says why a call errand cannot call now; nil when it can.
// self is the errand being started, left out of the count ("" before it exists).
func (b *App) errandCallsReady(ctx context.Context, cfg *config.Settings, self string) error {
	if err := b.callsOn(cfg); err != nil {
		return err
	}
	if b.hooks.placeCall == nil && b.placeCall == nil {
		return errors.New("calls need WhatsApp: this bridge runs without it")
	}
	n, err := b.store.ErrandCallsSince(ctx, time.Now().Add(-24*time.Hour), self)
	if err != nil {
		return err
	}
	if n >= errandCallsPerDay {
		return fmt.Errorf("errands made %d calls in the last day, the most they make: write instead, or wait", n)
	}
	return nil
}

// errandOpen reports whether errand id is open, as close to a send as
// the caller can ask.
func (b *App) errandOpen(ctx context.Context, id string) bool {
	e, err := b.store.GetErrand(ctx, id)
	return err == nil && e.State == store.ErrandOpen
}

// errandAfterCall schedules a turn by message for errand id after its call,
// when it is still open and its last line is not Fridolin's: a line that
// came in during the call, or that ended it. quiet is the number of lines
// when the owner was asked (-1 if not): then only a newer line counts.
func (b *App) errandAfterCall(id string, quiet int) {
	ctx := context.Background()
	lines, err := b.store.ErrandLines(ctx, id)
	if err != nil || len(lines) == 0 || lines[len(lines)-1].Sender == errand.FromYou || len(lines) <= quiet {
		return
	}
	if b.errandOpen(ctx, id) {
		b.errands.soon(id, b.waits.errandGather, b.errandTurn)
	}
}

// callErrand calls errand e's person and carries the errand by voice:
// Fridolin opens with its introduction, that it is an AI, and the
// errand's first message, and each thing they say goes to the errand's
// run, whose answer is read aloud. A question for the owner, the end, an
// abort, a silence or the call's time ends the call; an errand that has
// not ended goes on by message. A call they decline, or on which no sound
// comes from them, goes on by message too; one that fails before they
// pick up ends the errand.
func (b *App) callErrand(e store.Errand, s manifest.Errands) {
	first := e
	b.errands.setCalling(first.ID, true)
	// followUp: the call got past its opener. quiet: the owner holds a
	// question or a failure notice, so no turn follows unless more arrives.
	followUp, quiet := false, -1
	var v *voiceSession
	defer func() {
		if v != nil {
			v.hangup()
			how, why := v.outcome()
			b.auditErrand(first, "call ended", fmt.Sprintf("%s (%s)", how, why))
		}
		b.errands.setCalling(first.ID, false)
		if followUp {
			b.errandAfterCall(first.ID, quiet)
		}
	}()
	cfg := b.cfgs.Get()
	ring := b.waits.callRing
	if ring <= 0 {
		ring = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), ring+errandCallMax+time.Minute)
	defer cancel()
	call, err := b.placeCallTo(ctx, e.Contact)
	if err != nil {
		log.Printf("errand %s: calling: %v", e.ID, err)
		if ended, _ := b.store.EndErrand(ctx, e.ID, store.ErrandExpired, "the call could not be placed: "+err.Error(), time.Now()); ended {
			b.auditErrand(e, "ended", store.ErrandExpired+": the call could not be placed")
			b.tellErrandOwner(ctx, e, outboundmsg.ErrandFailedNotice(e.Name, e.ID, "the call could not be placed: "+err.Error()))
		}
		return
	}
	v = b.newVoiceSession(call, e.Brain, "errand:"+e.ID, false)
	if !v.waitReady(ctx, ring) {
		switch how, why := v.notReady(); how {
		case endedDeclined, endedHungUp:
			// They, or a device of theirs, turned the call down: they
			// get the errand's message to read instead.
			v.hangup()
			followUp = true
			b.errandByMessage(ctx, e, outboundmsg.ErrandCallDeclinedNotice(e.Name, e.ID))
		case endedFailed:
			if ended, _ := b.store.EndErrand(ctx, e.ID, store.ErrandExpired, "the call failed: "+why, time.Now()); ended {
				b.auditErrand(e, "ended", store.ErrandExpired+": the call failed")
				b.tellErrandOwner(ctx, e, outboundmsg.ErrandCallFailedNotice(e.Name, e.ID, why))
			}
		case endedNoAnswer:
			if ended, _ := b.store.EndErrand(ctx, e.ID, store.ErrandExpired, "they did not pick up", time.Now()); ended {
				b.auditErrand(e, "ended", store.ErrandExpired+": they did not pick up")
				b.tellErrandOwner(ctx, e, outboundmsg.ErrandNoAnswerNotice(e.Name, e.ID))
			}
		}
		return
	}
	b.auditErrand(e, "called", "they picked up")
	owner := strings.TrimSpace(s.OwnerName)
	// said speaks text, already cut to what is heard, and audits it.
	said := func(text string) error {
		if err := v.say(ctx, text); err != nil {
			return err
		}
		b.auditErrand(e, "said", fmt.Sprintf("%d characters", len([]rune(text))))
		return nil
	}
	say := func(text string) error {
		if text = voice.Speakable(text, maxSpoken); text == "" {
			return nil // nothing to hear: no line, not sent
		}
		return b.recordAndSend(ctx, e.ID, text, func() error { return said(text) })
	}
	sayEnding := func(text string) error {
		if text = voice.Speakable(text, maxSpoken); text == "" {
			return nil
		}
		if err := said(text); err != nil {
			return err
		}
		if err := b.store.AddErrandLine(ctx, e.ID, store.ErrandLine{Sender: errand.FromYou, Text: text, At: time.Now()}, true); err != nil {
			log.Printf("errand %s: recording what was said: %v", e.ID, err)
		}
		return nil
	}
	// The chat's words, read aloud without their emoji.
	unEmoji := func(s string) string {
		return strings.TrimLeftFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
	}
	ch := errandChannel{say: say, sayEnding: sayEnding, abort: unEmoji(outboundmsg.ErrandAbortMessage(owner)), warn: unEmoji(outboundmsg.ErrandWarnMessage(owner))}
	opener := errand.Intro(s.OwnerName, s.Intro) + " " + cfg.Calls.NoticeOrDefault() + " " + e.Message
	if err := say(opener); err != nil {
		log.Printf("errand %s: opening the call: %v", e.ID, err)
		if errors.Is(err, errandEnded) {
			return
		}
		why := "the call failed: " + err.Error()
		if ended, _ := b.store.EndErrand(ctx, e.ID, store.ErrandExpired, why, time.Now()); ended {
			b.auditErrand(e, "ended", store.ErrandExpired+": the call failed")
			b.tellErrandOwner(ctx, e, outboundmsg.ErrandFailedNotice(e.Name, e.ID, why))
		}
		return
	}
	followUp = true
	until := time.Now().Add(errandCallMax)
	goesOn, deaf := true, false
	for goesOn {
		text, err := v.listen(ctx, b.waits.errandCallIdle)
		if err != nil {
			switch {
			case errors.Is(err, errNoAudio):
				v.endAs(endedFailed, errNoAudio.Error())
				if deaf = b.errandOpen(ctx, e.ID); deaf {
					_ = v.say(ctx, callCantHear)
				}
			case errors.Is(err, errCallIdle):
				v.endAs(endedHungUp, "nobody spoke for a while")
				if b.errandOpen(ctx, e.ID) {
					_ = v.say(ctx, errandCallLater)
				}
			}
			break
		}
		if err := b.store.AddErrandLine(ctx, e.ID, store.ErrandLine{Sender: errand.FromThem, Text: text, At: time.Now()}, false); err != nil {
			log.Printf("errand %s: recording what they said: %v", e.ID, err)
			break
		}
		b.auditErrand(e, "answered", fmt.Sprintf("%d characters, on the call", len([]rune(text))))
		if e, err = b.store.GetErrand(ctx, e.ID); err != nil || e.State != store.ErrandOpen {
			break
		}
		if e.Sent >= errand.MaxMessages || time.Now().After(until) {
			v.endAs(endedHungUp, "it reached the errand's limits")
			_ = v.say(ctx, errandCallLater)
			break
		}
		lines, err := b.store.ErrandLines(ctx, e.ID)
		if err != nil {
			break
		}
		ans, err := b.errandRespond(ctx, e, s, lines, true)
		if err != nil {
			log.Printf("errand %s: %v", e.ID, err)
			v.endAs(endedHungUp, "the errand's run gave no answer")
			if b.errandOpen(ctx, e.ID) {
				_ = v.say(ctx, errandCallLater)
			}
			b.tellErrandOwner(ctx, e, outboundmsg.ErrandFailedNotice(e.Name, e.ID, err.Error()))
			followUp = false // the owner was told; a turn would only fail again
			return
		}
		goesOn = b.errandAct(ctx, e, ans, lines, ch)
		if !goesOn && ans.Action == errand.AskOwner {
			// The owner has the question; the call has done what it can.
			v.endAs(endedHungUp, "a question for the owner")
			if l, err := b.store.ErrandLines(ctx, e.ID); err == nil {
				quiet = len(l)
			} else {
				followUp = false
			}
			if b.errandOpen(ctx, e.ID) {
				_ = v.say(ctx, errandCallLater)
			}
			return
		}
	}
	if deaf {
		v.hangup()
		b.errandByMessage(ctx, first, outboundmsg.ErrandCallNoAudioNotice(first.Name, first.ID))
		return
	}
	if cur, err := b.store.GetErrand(ctx, first.ID); err == nil && cur.State == store.ErrandOpen {
		_, why := v.outcome()
		b.tellErrandOwner(ctx, cur, outboundmsg.ErrandCallEndedNotice(first.Name, first.ID, why))
	}
}

// errandByMessage carries errand e on by message after a call that could
// not: its first message goes to them as one, unless a line of theirs
// waits for an answer (errandAfterCall gives it a turn), and the owner is
// told notice.
func (b *App) errandByMessage(ctx context.Context, e store.Errand, notice string) {
	lines, err := b.store.ErrandLines(ctx, e.ID)
	if err != nil {
		log.Printf("errand %s: going on by message: %v", e.ID, err)
		return
	}
	if len(lines) == 0 || lines[len(lines)-1].Sender == errand.FromYou {
		if err := b.sayInErrand(ctx, e, e.Message); err != nil {
			if errors.Is(err, errandEnded) {
				return
			}
			why := "its message after the call could not be sent: " + err.Error()
			if ended, _ := b.store.EndErrand(ctx, e.ID, store.ErrandExpired, why, time.Now()); ended {
				b.auditErrand(e, "ended", store.ErrandExpired+": its message after the call could not be sent")
				b.tellErrandOwner(ctx, e, outboundmsg.ErrandExpiredNotice(e.Name, e.ID, why))
			}
			return
		}
	}
	b.tellErrandOwner(ctx, e, notice)
}
