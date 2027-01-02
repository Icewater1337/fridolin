# Always listening: "Hey Frido" as a conversation

Why the wake word works the way it does. The first version (PR #1200) sent
what followed the wake word as a Plaud recording; the owner tried it and
asked for a conversation instead: speech straight to the assistant as a live
question, an answer that comes much faster, and no recording in
`transcripts/`. This is the design of that second version.

## What happens now

1. The phone hears "Hey Frido" offline, plays a tone and keeps the audio
   until a pause of 1.5 s (was 2 s).
2. It uploads the clip at once (`/_fridolin/devices/plaud/audio`,
   `src: "wake"`), with a question id and its voice key in the JWT.
3. Fridolin answers the upload at once, holds the audio in memory, has
   ElevenLabs Scribe transcribe it (through the bridge's connection; the key
   never leaves the bridge) and hands the text to the voice brain as a voice
   question in the owner's chat, with its own prompt: a live message, answer
   for the ear, do not file it.
4. The phone long-polls `/_fridolin/devices/voice/reply` meanwhile; the
   sealed answer comes back the moment the brain has it, and the phone
   reads it aloud with the microphone closed.

## Decisions

- **The voice-question path, not the Plaud path.** Voice mode already had
  everything a conversation needs: a hand-off in the owner's own chat (so
  the conversation goes on from what came before), an answer written for
  the ear, sealed for the phone, fetched by long poll and read aloud. The
  Plaud path added a poll of Plaud's cloud before the clip was even looked
  at, a hand-off to the Plaud brain, and a turn of `skills/plaud.md` that
  archives the transcript and the audio, writes notes and a summary, and
  answers in WhatsApp only.
- **The clip stays in memory.** Nothing to archive is the point; a retry
  of the same clip (same id) asks nothing new.
- **No new switch on the core.** The app's Always listening switch is the
  opt-in; wake questions need `phone_upload`, not `voice`.
- **The app reads the answer itself**, in the listening service, with the
  microphone closed and the headset out of call mode while it speaks: the
  speaker treats call mode as a call and would never speak, and the
  detector must not hear the answer. Answers are read on the lock screen:
  the owner just asked aloud.
- **No streaming transcription yet.** Once the phone has waited out the
  pause, a streamed transcript would save only the batch Scribe call on a
  few-second clip, while every audio chunk through the site would pay a
  spool round trip, and the websocket client, chunk route and app sender
  could not be tried here (no key, no phone). It is a follow-up, to be
  decided on the core's real numbers: the log now says how long each
  transcription took. (Since done as conversation mode:
  [voice-mode-streaming.md](voice-mode-streaming.md).)
- **Older app builds are refused** ("update the app") rather than handled
  the old way, which would keep the recordings flowing into `transcripts/`.

## Where the time goes

From the end of speech to the answer. "Measured" is measured on the build
machine with fakes for ElevenLabs and the brain; "code" is a wait the code
sets; "estimate" could not be measured here (no ElevenLabs key off the core,
no phone, no logged-in Claude CLI for a brain turn).

| Step | Before | After | Basis |
| --- | --- | --- | --- |
| Pause that ends the question | 2.0 s | 1.5 s | code |
| Upload through the site's spool | upload + 0.5 s (1 s tick, on average) + 0.1 s | upload + 0.13 s (250 ms tick) + 0.1 s | code |
| Bridge, upload to hand-off | a Plaud poll first: a `plaud` CLI listing of Plaud's cloud, then 14–29 ms; the first clip after a start, or one that came while a poll ran, waited for the next poll (60 s; >90 s in the test) | 3–5 ms | measured (fake CLI, fake STT) |
| Transcription (Scribe batch) | same | same, now logged | estimate: 1–2 s for a short question |
| Brain turn | `skills/plaud.md`: read the transcript, move it and the audio into `transcripts/`, notes, summary and action items: five or more tool round trips | an answer for the ear: none for a question, one when it is asked to note something | estimate |
| Answer to the owner | a WhatsApp message to read | the waiting fetch returns within ~0.1 s (the site's 200 ms poll), then text-to-speech | code |

In short: about 0.9 s less in fixed waits, up to a minute less when the
Plaud poll was busy, several brain round trips less, and an answer that is
spoken rather than read.
