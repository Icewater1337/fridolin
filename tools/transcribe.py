#!/usr/bin/env python3
"""Transcribe an audio or video file to text.

Handles the things that go wrong with long recordings so the assistant does
not have to: video audio extraction, splitting long files into chunks the
providers take, sending each to ElevenLabs Scribe through the bridge, and
falling back to the Groq API for a chunk ElevenLabs could not do, so that a
voice note is never lost.

Usage
-----
    transcribe.py <file> [--output-dir DIR] [options]

    transcribe.py voice-note.ogg --output-dir ~/assistant/personal/transcripts
    transcribe.py meeting.mp4 --language de --output-dir ./transcripts
    transcribe.py interview.m4a --engine groq --output-dir ./transcripts

Output is JSON on stdout: transcript, transcript_file, audio_file, language,
engine, duration_seconds. An error is {"error": ...} on stdout with exit
status 1, whatever failed.

Both the transcript and a copy of the original media are written to the output
directory under the same stem, so they stay paired:

    2026-01-15 - Notes from the planning call.txt
    2026-01-15 - Notes from the planning call.ogg

--move-original moves the original there instead of copying it, which is how
a file in the bridge's media inbox leaves it; --no-keep-original leaves it
where it is and writes the transcript alone. The tool never moves a file
unless it is told to.

Nothing is overwritten: when a stem is already taken (two short "Okay" notes
on one day), the new pair gets "2026-01-15 - Okay (2)", then "(3)", and so on.

Engines
-------
`--engine auto` (the default) sends each chunk to ElevenLabs (`scribe_v2`,
`--model` picks another) and, when that fails, to Groq's whisper-large-v3.
`elevenlabs` and `groq` force one engine. Without --language the language
is detected per file, which handles Swiss German and English notes alike.

ElevenLabs goes through the bridge, which holds the key: the tool calls the
brain's `elevenlabs_transcribe` tool over the brain API ($FRIDOLIN_API with
the run's token, $FRIDOLIN_BRAIN_TOKEN_FILE), so it works inside a brain's
run whose brain may use the ElevenLabs connection (docs/CONNECTIONS.md), and
never reads a key itself.

Groq needs the groq package and GROQ_API_KEY: install it into a venv of its
own (Homebrew's and Debian's Python refuse a plain pip install, PEP 668),
which the transcription skill runs the tool with,

    python3 -m venv ~/.local/share/fridolin/venv
    ~/.local/share/fridolin/venv/bin/pip install groq

and set GROQ_API_KEY in the bridge's environment, listed in its config's
child_env_passthrough, or brains do not get it
(docs/CONFIGURATION.md#child_env_passthrough). `--prompt` reaches Groq only;
ElevenLabs takes none.

Each chunk goes up as 16 kHz mono FLAC, which keeps a chunk of the default
ten minutes under the bridge's and Groq's 25 MB. The FLAC copies are made in
a folder in the output directory, which the bridge may read when that is in
the brain's folder (the default), and removed afterwards.

Requires ffmpeg on PATH for every run. ffprobe is needed for video input and
to split a long file into chunks; without it a file goes whole.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import tempfile
import traceback
import urllib.error
import urllib.request
from dataclasses import dataclass
from datetime import date
from pathlib import Path
from typing import Any

from toolkit import ArgumentParser, emit_json, fail, log

ELEVENLABS_MODEL = "scribe_v2"
VIDEO_EXTS = {".mp4", ".mov", ".webm", ".3gp", ".mkv", ".avi", ".m4v"}
DEFAULT_CHUNK_SECONDS = 600  # split anything longer than ~10 minutes
GROQ_MODEL = "whisper-large-v3"
# The SDK retries a request that hit the rate limit, a 5xx or a timeout,
# with exponential backoff and Groq's retry-after; its default is 2.
GROQ_RETRIES = 5
# The bridge takes at most 25 MiB, Groq 25 MB (on its free tier): the
# smaller. Ten minutes of 16 kHz mono FLAC are at most ~19 MB (the PCM).
MAX_UPLOAD = 25 * 1000 * 1000
# The bridge gives ElevenLabs 180 s; a little more for the call around it.
BRIDGE_TIMEOUT = 200
# The venv the docs and the transcription skill use, as a hint writes it.
VENV = "~/.local/share/fridolin/venv"
# A key exported in some shell does not reach a brain: the bridge hands
# brains only the variables on its own list and those its config names.
GROQ_KEY_HINT = ("set GROQ_API_KEY in the bridge's environment and list it in the bridge config's "
                 "child_env_passthrough (docs/CONFIGURATION.md#child_env_passthrough)")
ELEVENLABS_HINT = ("run this tool inside a brain's run (FRIDOLIN_API and FRIDOLIN_BRAIN_TOKEN_FILE), "
                   "with the brain allowed the ElevenLabs connection (docs/CONNECTIONS.md)")


def require_binary(name: str) -> None:
    if shutil.which(name) is None:
        fail(f"{name} not found on PATH. Install ffmpeg (macOS: brew install ffmpeg).")


# ── media preparation ─────────────────────────────────────────────────────

def probe_duration(path: Path) -> float:
    """Duration in seconds via ffprobe, or 0.0 if it can't be determined."""
    r = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration",
         "-of", "default=noprint_wrappers=1:nokey=1", str(path)],
        capture_output=True, text=True,
    )
    if r.returncode != 0:
        return 0.0
    try:
        return float(r.stdout.strip())
    except ValueError:
        return 0.0


def extract_audio(video_path: Path, work: Path) -> Path:
    """Extract a video's audio track to a 16 kHz mono PCM wav in work.

    Decoding it up front avoids the segment-boundary decode failures that
    compressed formats hit when a file is later split into chunks.
    """
    require_binary("ffmpeg")
    out = work / "audio.wav"
    r = subprocess.run(
        ["ffmpeg", "-y", "-i", str(video_path), "-vn",
         "-acodec", "pcm_s16le", "-ac", "1", "-ar", "16000", str(out)],
        capture_output=True, text=True,
    )
    if r.returncode != 0:
        fail(f"ffmpeg could not extract audio: {r.stderr[-500:]}")
    return out


def split_audio(audio_path: Path, chunk_seconds: int, work: Path) -> list[Path]:
    """Split audio into chunks of at most chunk_seconds in work, returning their paths."""
    require_binary("ffmpeg")
    # Decoded to 16 kHz mono PCM: a stream copy of a compressed format
    # would cut it where it cannot be decoded.
    r = subprocess.run(
        ["ffmpeg", "-y", "-i", str(audio_path), "-f", "segment",
         "-segment_time", str(chunk_seconds), "-acodec", "pcm_s16le",
         "-ac", "1", "-ar", "16000", str(work / "chunk-%03d.wav")],
        capture_output=True, text=True,
    )
    if r.returncode != 0:
        fail(f"ffmpeg could not split the audio: {r.stderr[-500:]}")
    return sorted(work.glob("chunk-*.wav"))


def to_flac(audio_path: Path, work: Path) -> Path:
    """A 16 kHz mono FLAC copy of audio_path in work: what the models hear
    anyway, and far smaller than the WAV chunks or a stereo recording."""
    require_binary("ffmpeg")
    out = work / f"{audio_path.stem}.flac"
    r = subprocess.run(
        ["ffmpeg", "-y", "-i", str(audio_path), "-vn", "-ac", "1", "-ar", "16000", "-c:a", "flac", str(out)],
        capture_output=True, text=True,
    )
    if r.returncode != 0:
        raise RuntimeError(f"ffmpeg could not convert the audio: {r.stderr[-500:]}")
    size = out.stat().st_size
    if size > MAX_UPLOAD:
        raise RuntimeError(f"the audio is {size / 1e6:.0f} MB as FLAC, over the "
                           f"{MAX_UPLOAD / 1e6:.0f} MB a provider takes; pass a smaller --chunk-seconds")
    return out


# ── ElevenLabs, through the bridge ────────────────────────────────────────

class BridgeRefused(RuntimeError):
    """The brain API refused the call itself (no such tool, a bad token):
    asking again for the next chunk would only be refused again."""


def elevenlabs_available() -> bool:
    return bool(os.environ.get("FRIDOLIN_API") and os.environ.get("FRIDOLIN_BRAIN_TOKEN_FILE"))


def transcribe_elevenlabs(upload: Path, model: str, language: str | None) -> tuple[str, str]:
    """(text, language code) of upload, by the run's elevenlabs_transcribe tool."""
    token = Path(os.environ["FRIDOLIN_BRAIN_TOKEN_FILE"]).read_text(encoding="utf-8").strip()
    args = {"path": str(upload.resolve()), "model": model}
    if language:
        args["language"] = language
    req = urllib.request.Request(
        os.environ["FRIDOLIN_API"].rstrip("/") + "/brain/mcp/call",
        data=json.dumps({"name": "elevenlabs_transcribe", "arguments": args}).encode(),
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
        method="POST",
    )
    # The bridge is on loopback: never through a proxy from the environment.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with opener.open(req, timeout=BRIDGE_TIMEOUT) as resp:
            result = json.load(resp)
    except urllib.error.HTTPError as e:
        try:
            msg = json.load(e).get("error") or e.reason
        except (ValueError, AttributeError):
            msg = e.reason
        if 400 <= e.code < 500:
            raise BridgeRefused(f"the bridge refused: {msg}") from None
        raise RuntimeError(f"the bridge answered {e.code}: {msg}") from None
    text = "".join(c.get("text", "") for c in result.get("content") or [] if c.get("type") == "text")
    if result.get("isError"):
        raise RuntimeError(text or "the tool failed")
    answer = json.loads(text)
    return answer.get("text", "").strip(), answer.get("language", "")


# ── Groq engine ───────────────────────────────────────────────────────────

_GROQ: Any = None  # one client for the whole run


def groq_available() -> bool:
    if not os.environ.get("GROQ_API_KEY"):
        return False
    try:
        import groq  # noqa: F401
        return True
    except ImportError:
        return False


def groq_client() -> Any:
    """The run's Groq client, made on first use.

    The SDK retries what is worth retrying (rate limits, 5xx, timeouts) and
    waits as long as Groq's retry-after says, so nothing here retries again.
    """
    global _GROQ
    if _GROQ is None:
        api_key = os.environ.get("GROQ_API_KEY")
        if not api_key:
            raise RuntimeError("GROQ_API_KEY is not set")
        from groq import Groq
        _GROQ = Groq(api_key=api_key, max_retries=GROQ_RETRIES)
    return _GROQ


def transcribe_groq(upload: Path, language: str | None, prompt: str | None) -> str:
    """Transcribe upload, a FLAC file, via the Groq API."""
    kwargs = {"file": (upload.name, upload.read_bytes()), "model": GROQ_MODEL}
    if language:
        kwargs["language"] = language
    if prompt:
        kwargs["prompt"] = prompt
    return groq_client().audio.transcriptions.create(**kwargs).text.strip()


# ── orchestration ─────────────────────────────────────────────────────────

@dataclass
class Engines:
    """The engines this run may use, decided once before any work starts."""
    elevenlabs: bool
    groq: bool


def choose_engines(engine: str) -> Engines:
    use_el = engine in ("auto", "elevenlabs") and elevenlabs_available()
    use_groq = engine in ("auto", "groq") and groq_available()
    install_groq = f"python3 -m venv {VENV} && {VENV}/bin/pip install groq, and {GROQ_KEY_HINT}"
    if engine == "elevenlabs" and not use_el:
        fail(f"--engine elevenlabs, but the bridge is not reachable: {ELEVENLABS_HINT}.")
    if engine == "groq" and not use_groq:
        fail(f"--engine groq, but GROQ_API_KEY is unset or the groq package is missing. Run: {install_groq}.")
    if not use_el and not use_groq:
        fail(f"No transcription engine available. Either {ELEVENLABS_HINT}, or for Groq run: {install_groq}.")
    return Engines(elevenlabs=use_el, groq=use_groq)


def transcribe_chunk(path: Path, args: argparse.Namespace, available: Engines, work: Path) -> tuple[str, str, str]:
    """Transcribe one file, returning (text, engine used, language code or "")."""
    try:
        upload = to_flac(path, work)
    except RuntimeError as e:
        fail(f"Transcription failed: {e}")
    try:
        if available.elevenlabs:
            try:
                text, lang = transcribe_elevenlabs(upload, args.model, args.language)
                return text, f"elevenlabs:{args.model}", lang
            except Exception as e:
                if not available.groq:
                    fail(f"ElevenLabs transcription failed and no fallback is configured: {e}")
                if isinstance(e, BridgeRefused):
                    # Asking again for every chunk would only be refused again.
                    available.elevenlabs = False
                log(f"ElevenLabs failed ({e}); falling back to Groq")
        try:
            return transcribe_groq(upload, args.language, args.prompt), f"groq:{GROQ_MODEL}", ""
        except Exception as e:
            fail(f"Groq transcription failed: {e}")
    finally:
        upload.unlink(missing_ok=True)


def build_filename(text: str, when: str) -> str:
    """Make a readable, sortable stem from the start of the transcript."""
    summary = re.sub(r'[/\\:*?"<>|\r\n]', " ", text[:100])
    summary = " ".join(summary.split())

    # A near-silent recording transcribes to punctuation like "." or "...",
    # which would produce filenames such as "2026-01-15 - ..txt". Anything
    # without a letter or digit is not a usable summary.
    if not re.search(r"\w", summary, re.UNICODE):
        return f"{when} - transcript"

    if len(summary) > 60:
        # Trailing dots double up against the file extension, so trim them
        # before adding the single-character ellipsis.
        summary = summary[:59].rstrip(". ") + "…"

    # A leading dot would make the file hidden; trailing dots double up against
    # the extension. The "…" added above is neither, so it survives this.
    summary = summary.strip(". ")

    return f"{when} - {summary}"


def media_suffix_of(source: Path) -> str:
    """The extension for the media copy; never .txt, which is the transcript's."""
    suffix = source.suffix
    return suffix if suffix and suffix.lower() != ".txt" else ".audio"


def claim_paths(output_dir: Path, stem: str, media_suffix: str | None) -> tuple[Path, Path | None]:
    """Create the transcript file, and the media copy's, under a stem nothing uses yet.

    Short or near-silent notes from the same day share a stem ("2026-01-15 -
    Okay"), and writing to a fixed name would replace an earlier recording's
    transcript and media. Try "stem", then "stem (2)", "stem (3)", …; each
    file is created with O_EXCL, so checking a name and taking it is one step
    even when two transcriptions finish at once.
    """
    n = 0
    while True:
        n += 1
        candidate = stem if n == 1 else f"{stem} ({n})"
        transcript = output_dir / f"{candidate}.txt"
        media = output_dir / f"{candidate}{media_suffix}" if media_suffix else None
        try:
            transcript.open("x").close()
        except FileExistsError:
            continue
        if media is not None:
            try:
                media.open("xb").close()
            except FileExistsError:
                transcript.unlink()
                continue
        return transcript, media


def main() -> None:
    ap = ArgumentParser(
        description="Transcribe an audio or video file to text.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=__doc__,
    )
    ap.add_argument("file", help="audio or video file to transcribe")
    ap.add_argument("--output-dir", default="transcripts",
                    help="where to write the transcript and a copy of the media "
                         "(default: transcripts in the current folder, which is the "
                         "brain's own folder when a brain runs this)")
    ap.add_argument("--engine", choices=["auto", "elevenlabs", "groq"], default="auto",
                    help="auto (default) uses ElevenLabs through the bridge and falls back to Groq per chunk")
    ap.add_argument("--model", default=ELEVENLABS_MODEL,
                    help=f"ElevenLabs speech-to-text model (default: {ELEVENLABS_MODEL})")
    ap.add_argument("--language", default=os.environ.get("TRANSCRIBE_LANGUAGE"),
                    help="ISO language code, e.g. en, de, fr. Omit to auto-detect per file.")
    ap.add_argument("--prompt", default=None,
                    help="hint for Groq's Whisper only — names, jargon, or the dialect "
                         "spoken; ElevenLabs takes none")
    ap.add_argument("--chunk-seconds", type=int, default=DEFAULT_CHUNK_SECONDS,
                    help=f"split longer files into chunks of this size (default: {DEFAULT_CHUNK_SECONDS})")
    ap.add_argument("--keep-original", action=argparse.BooleanOptionalAction, default=True,
                    help="copy the source media next to the transcript")
    ap.add_argument("--move-original", action="store_true",
                    help="move the source media next to the transcript instead of copying it, "
                         "such as a file out of the bridge's media inbox")
    args = ap.parse_args()
    if args.move_original and not args.keep_original:
        ap.error("--move-original keeps the original next to the transcript; it cannot go with --no-keep-original")
    # The one exception boundary: whatever goes wrong, stdout is a JSON error
    # the assistant can read, never just a traceback on stderr.
    try:
        run(args)
    except Exception as e:
        traceback.print_exc()
        fail(f"Transcription failed: {type(e).__name__}: {e}")


def run(args: argparse.Namespace) -> None:
    source = Path(args.file).expanduser()
    if not source.exists():
        fail(f"File not found: {source}")

    output_dir = Path(args.output_dir).expanduser()
    output_dir.mkdir(parents=True, exist_ok=True)

    # Before any slow work, so a missing engine fails fast.
    available = choose_engines(args.engine)

    # The files the bridge reads go here: in the output directory, which is
    # in the brain's folder by default, where the bridge may read them (it
    # does not read the system's temp folder outside the sandbox).
    work = Path(tempfile.mkdtemp(prefix=".transcribe-", dir=output_dir))
    used: set[str] = set()  # the engine labels that produced text
    languages: set[str] = set()
    duration = 0.0

    try:
        # Video needs its audio track pulled out first.
        working = source
        if source.suffix.lower() in VIDEO_EXTS:
            require_binary("ffprobe")
            log("Extracting the audio track…")
            working = extract_audio(source, work)

        if shutil.which("ffprobe"):
            duration = probe_duration(working)

        # The 1.1 factor avoids splitting a file that is only just over the
        # limit into one large chunk and one tiny one.
        chunks = [working]
        if duration > args.chunk_seconds * 1.1:
            chunks = split_audio(working, args.chunk_seconds, work)
            if not chunks:
                fail("Splitting produced no chunks")

        segments = []
        for i, chunk in enumerate(chunks, 1):
            if len(chunks) > 1:
                log(f"Chunk {i}/{len(chunks)}…")
            seg_text, engine, lang = transcribe_chunk(chunk, args, available, work)
            segments.append(seg_text)
            used.add(engine)
            if lang:
                languages.add(lang)
        text = " ".join(s for s in segments if s).strip()
    finally:
        shutil.rmtree(work, ignore_errors=True)

    if not text:
        fail("Transcription produced no text")

    stem = build_filename(text, date.today().strftime("%Y-%m-%d"))
    media_suffix = media_suffix_of(source) if args.keep_original else None
    transcript_path, audio_dest = claim_paths(output_dir, stem, media_suffix)

    transcript_path.write_text(text, encoding="utf-8")
    if audio_dest is not None and args.move_original:
        # Over the empty file claim_paths made: a rename on one file system,
        # else a copy, then the original is removed.
        shutil.move(str(source), str(audio_dest))
    elif audio_dest is not None:
        shutil.copy2(source, audio_dest)

    emit_json({
        "transcript": text,
        "transcript_file": str(transcript_path),
        "audio_file": str(audio_dest) if audio_dest else None,
        "language": args.language or "+".join(sorted(languages)) or "auto-detected",
        "engine": "+".join(sorted(used)),
        "duration_seconds": round(duration, 1) if duration else None,
    })


if __name__ == "__main__":
    main()
