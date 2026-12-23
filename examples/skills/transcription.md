---
name: transcription
description: Turn audio and video whose words matter (voice notes, calls, meetings, interviews) into a transcript in transcripts/, next to the original, with the transcribe tool.
requires:
  bins: [ffmpeg, python3]
metadata:
  fridolin:
    risk: write
    vault: []
    approve: []
    triggers: [transcribe, transcript, voice note]
---
# Skill: Transcription

## When to use

Any time you receive an **audio or video** file whose content matters as text —
voice notes, recorded calls, meeting recordings, interviews, video clips with
speech. Formats: `.ogg`, `.mp3`, `.m4a`, `.wav`, `.opus`, `.mp4`, `.mov`,
`.webm`, `.3gp`, `.mkv`, `.avi`.

Length is not a consideration. The tool chunks long recordings internally; a
90-minute meeting is one command, same as a 10-second voice note.

If the file is audio or video but the *content* doesn't matter as text — a song,
a clip someone sent for fun, a voice memo being kept as a memento — use the
**media-management** skill instead and leave it untranscribed.

## How it is transcribed

The tool sends the audio to ElevenLabs (Scribe v2) through Fridolin's
`elevenlabs_transcribe` tool: the bridge makes the call with its key, which
you never see or need. It works when that tool is among yours, that is when
the owner let this brain use the ElevenLabs connection. When ElevenLabs
fails for a chunk and the bridge passes this brain a `GROQ_API_KEY`, the
tool sends that chunk to Groq instead, so a recording is not lost.

The audio leaves this machine either way. When the owner wants this brain's
audio to stay here, do not transcribe it: say so, and keep the file.

## Where things go

Both the transcript and the original media land in `transcripts/` in your own
folder, the one you run in:

```
transcripts/
├── 2026-01-15 - Notes from the planning call.txt
└── 2026-01-15 - Notes from the planning call.ogg
```

The tool writes both, with a shared stem so they stay paired, and with
`--move-original` it moves the original there out of the bridge's media inbox,
where files arrive. Nothing is left behind and nothing is stored twice. It
never overwrites an earlier recording: a stem that is already taken gets
` (2)`, ` (3)`, … — use the paths the tool prints.

## Do not improvise

**Always use the transcription tool below.**
Never:

- call `elevenlabs_transcribe` or `openai_transcribe` yourself on a recording
- run a speech model yourself, or call a transcription API with `curl` or an SDK
- split the file with `ffmpeg` and transcribe the pieces yourself
- re-encode the file first "to make it work"

The tool already handles video-to-audio extraction, duration-based chunking
under the bridge's 25 MB limit, a compact upload format, fallback per chunk,
and rate-limit backoff. Each of those exists because the naive version failed
in a specific way — a hand-rolled pipeline re-encodes into formats that fail to
decode at segment boundaries, trips rate limits, and hallucinates confident
nonsense on silent chunks. It looks like it worked. It didn't.

If the tool errors, read the error and fix the cause. Don't route around it.

## How

One command, whatever the format or length, with the file's path as the
message gives it. Run it with the python of the venv the Groq fallback is
installed in (see the setup note), or the system's when there is none:

```bash
py="$HOME/.local/share/fridolin/venv/bin/python"; [ -x "$py" ] || py=python3
"$py" "$FRIDOLIN_TOOLS_DIR/transcribe.py" "PATH-FROM-THE-MESSAGE" --output-dir transcripts --move-original
```

Useful flags:

| Flag | When |
| ---- | ---- |
| `--language de` | Only when you are sure. Left out, the language is detected per file, which handles Swiss German and English notes alike. |
| `--prompt "..."` | Names or jargon for the Groq fallback; ElevenLabs takes no prompt. |
| `--engine groq` | ElevenLabs is not set up for this brain. |
| `--move-original` | Move the source media next to the transcript. Use it for a file from the media inbox, or one you filed that now belongs with its transcript; leave it out to copy a file that should stay where it is. |

A long recording can take several minutes. **Let it run.** Do not interrupt it
and reimplement it in shell.

The tool prints JSON: `transcript`, `transcript_file`, `audio_file`,
`language`, `engine`, `duration_seconds`.

## Afterwards

1. **Share the transcript** in the chat. For a long one, lead with a summary
   and the key points, then offer the full text rather than dumping thousands
   of words into WhatsApp.
2. **Mention where it was saved** — one line, just the path.
3. **Surface action items.** If the recording contains decisions, deadlines,
   commitments, or questions aimed at someone, call them out explicitly. This
   is usually the reason the recording was sent.
4. **Write down what's durable.** If the transcript establishes something worth
   remembering — a new person and their role, a decision and its reasoning, a
   preference, a recurring commitment — add a short note under `memories/`,
   with a line pointing back at the transcript filename. The transcript is the
   record; `memories/` is what you'll actually find later.

Don't write a memory for every transcript. Most are ephemeral. Write one when
you'd be annoyed to have forgotten it in a month.

## Example

Someone sends a voice note. The message gives you the path it was saved to,
something like `…/media/3EB0A1B2C3D4E5F6.ogg`:

```bash
py="$HOME/.local/share/fridolin/venv/bin/python"; [ -x "$py" ] || py=python3
"$py" "$FRIDOLIN_TOOLS_DIR/transcribe.py" \
  "PATH-FROM-THE-MESSAGE" \
  --output-dir transcripts --move-original
```

Read the JSON, share the text, flag anything actionable.

## Setup note

ElevenLabs needs nothing installed: the owner adds this brain to the
ElevenLabs connection (Dashboard → Integrations → ElevenLabs). `ffmpeg` is
required either way.

The Groq fallback is optional. It needs the groq package in a venv of its
own, `~/.local/share/fridolin/venv`, outside the bridge's data folder
(Homebrew's and Debian's Python refuse a plain `pip install`), and a key:

```bash
python3 -m venv ~/.local/share/fridolin/venv
~/.local/share/fridolin/venv/bin/pip install groq
```

`GROQ_API_KEY` must be set in the bridge's process environment and named in
the bridge's config, `"child_env_passthrough": ["GROQ_API_KEY"]`, or brains
do not get it; the bridge reads no `.env` file. Each install rewrites the
launchd plist and the systemd unit, so keep the key where it survives
that: see "Environment variables" in Fridolin's `docs/CONFIGURATION.md`.

If no engine is available, the tool says so clearly — pass that message to
the user rather than trying to work around it.
