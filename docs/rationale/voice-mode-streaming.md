# Voice mode as a conversation: streamed speech, streamed answers

Why conversation mode ([PLAUD.md, "Conversation mode"](../PLAUD.md#conversation-mode);
issue #1216) works the way it does. The owner asked for the feel of
ChatGPT's or Claude's voice mode: a live back-and-forth, not one clip and
one answer read at the end. This follows
[always-listening-hey-frido.md](always-listening-hey-frido.md), which left
streaming as a follow-up.

## What happens now

1. "Hey Frido", heard offline as before. The phone asks Fridolin for a
   speech token meanwhile and keeps the audio in memory until it has one.
2. The phone streams the turn to ElevenLabs' realtime Scribe while it is
   said, finds the end itself (a second's pause) and commits; the
   committed transcript goes to Fridolin as a voice question, `src:
   "talk"`.
3. The brain's run streams its text (`--include-partial-messages`);
   Fridolin cuts it into sentences by the rules of `spokenAnswer` and
   seals each to the phone. The phone's long poll returns as soon as
   there is a new one, and the phone's own TTS reads it while the next is
   written.
4. After the answer the phone listens for a follow-up, eight seconds,
   without the wake word; the next turn starts at step 2.

## Decisions

- **Audio goes phone ↔ ElevenLabs directly, not through the core.** The
  phone reaches the core only through the site, which hands every
  request to the bridge through a spool of files (a 200–250 ms tick each
  way). Carrying 10 audio frames a second through it, or building a
  websocket through site and bridge, would add latency and a transport in
  two processes. ElevenLabs' single-use tokens (`realtime_scribe`, 15
  minutes, spent on use) let the phone connect itself without the key:
  the bridge mints one with its key per turn and seals it to the phone's
  voice key as it seals an answer, so the site, which runs module code,
  never reads it. The phone fetches the next turn's token while the
  answer plays, so only the first turn waits for one, with its audio
  buffered meanwhile.
- **The phone ends the turn, not ElevenLabs' VAD.** The app's
  `Endpointer` already follows the room's noise floor from the wake-word
  gate; a local end also bounds what is streamed and billed, and the same
  code closes the follow-up window (no speech for eight seconds). The
  phone commits manually and waits for the committed transcript.
- **Streaming the answer: partial messages, sentences on the core.** The
  brain's turn could not stream before: the parser saw whole assistant
  messages only. `--include-partial-messages` adds `stream_event` deltas;
  only runs with a listener get it (`chat.Inbound.Partial`), since it
  makes the stream many times longer. The core, not the phone, decides
  what is speakable, because `[SPOKEN]`, the 60-word cap and the fallback
  for lists live there (`spokenStream` in `internal/plaud/talk.go`): the
  inside of an opening `[SPOKEN]` block, or prose up to a list, table or
  code; each new text block starts over, as the answer is the last one.
  At the end, what the final spoken answer adds after what was streamed
  is sent; when the two differ, "The details are in WhatsApp." The prompt
  asks the brain to begin with the spoken answer, before any tool call.
- **Each part sealed to its place.** A part's associated data is
  `rid#index`, so the site cannot reorder or replay parts; the final
  remainder keeps `rid`, as a whole answer did.
- **On-device TTS, not ElevenLabs streaming TTS** (the recommended
  default, open to the owner): no cost and no network hop per sentence.
  ElevenLabs' voice would cost $0.30 per 1,000 characters, some $0.10 for
  a 60-word answer.
- **Barge-in only where the phone can tell its own voice from the
  owner's**: through the phone's microphone with the platform's echo
  canceller, taking only 400 ms of sound three times above what is left
  of the answer in the microphone (`BargeIn`, thresholds a guess to tune
  on a phone). Through a Bluetooth headset the microphone closes while
  the answer is read, as before: a headset in call mode does not play
  media, which is why it closed in the first place.
- **The old path stays the fallback.** Without a token (no ElevenLabs
  key, an older core) the first turn goes as a clip, transcribed by batch
  Scribe as before; no setting to flip.

## Security: GHSA-x5rx-wgx3-g77w

Anyone near the phone who says "Hey Frido" counts as the owner. An open
window makes that worse: anyone who talks within eight seconds of an
answer would too. So **a follow-up turn never answers an approval by
voice**: only the first turn after the wake word does, or a follow-up that
itself begins with "Hey Frido" (the same test as today: whoever says the
wake word). The brain is told, and says that approving takes "Hey Frido"
and then yes or no, or the poll in WhatsApp. The window is bounded: eight
seconds without speech, ten turns, five minutes, "stop", or End in the
notification. What this does not do is check who speaks: speaker
verification, or asking for the unlocked phone before an approval, is a
follow-up that would close the advisory rather than keep it from growing.

## Latency budget

From the end of speech to the first spoken word. "Code" is a wait the code
sets, "estimate" could not be measured here (no ElevenLabs key off the
core, no phone, no logged-in Claude CLI).

| Step | Clip (before) | Conversation | Basis |
| --- | --- | --- | --- |
| Pause that ends the turn | 1.5 s | 1.0 s | code |
| Audio to text | upload through the spool, then batch Scribe: 1–2 s | commit → committed transcript: 0.2–0.4 s | estimate |
| Question to the bridge | with the upload | `/voice/ask` through the spool: ~0.2 s | code (250 ms tick) |
| Brain to first speakable sentence | the whole answer: 3–10 s and more | first token and one sentence: 1–3 s, more after a tool call | estimate |
| Answer to the phone | waiting fetch returns: ~0.1 s | the same, per part | code |
| TTS starts | ~0.2 s | ~0.2 s | estimate |

In short: about 2.5–5 s to the first word, against 6–14 s before, and the
rest of the answer plays while it is written.

## Cost

Realtime Scribe is $0.22 per audio hour, as batch Scribe is (ElevenLabs'
API prices, November 2026), billed per session-hour. The phone streams
only while a turn listens, never while it waits for the wake word: a
30-second question costs about $0.002. The phone says how many seconds it
streamed and the bridge counts them against the voice brain's ElevenLabs
limit; a token is refused once that limit is spent. The answer adds no
ElevenLabs cost (on-device TTS). The Claude run costs what it did: partial
messages change the stream, not the tokens.

## What could not be tried here

No phone, no Android SDK (the Kotlin is not compiled here or in CI; the
app build on the core compiles it and runs its JVM tests), no ElevenLabs
key, no logged-in Claude CLI. The websocket protocol is read from
ElevenLabs' Python SDK (`elevenlabs/realtime`): `input_audio_chunk` with
`audio_base_64`, `commit` and `sample_rate`, `partial_transcript` and
`committed_transcript` with `text`. The `stream_event` format is the
Anthropic API's streaming events, which the CLI passes on; the test
streams are written from it, not recorded from a CLI.
