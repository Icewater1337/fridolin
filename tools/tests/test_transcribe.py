"""Tests for transcribe.py. No provider is ever called: the bridge is a fake on loopback."""

from __future__ import annotations

import http.server
import json
import os
import sys
import tempfile
import threading
import types
import unittest
from datetime import date
from pathlib import Path
from unittest import mock

import support  # first: it puts tools/ on sys.path
import transcribe

DAY = "2026-01-15"


class FixedDate(date):
    @classmethod
    def today(cls):
        return cls(2026, 1, 15)


class TempDirTestCase(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)

    def touch(self, *names: str):
        for name in names:
            (self.dir / name).write_text("earlier", encoding="utf-8")

    def names(self) -> list[str]:
        return sorted(p.name for p in self.dir.iterdir())


class FakeEngine:
    """Stands in for transcribe_chunk: no model, no API."""

    def __init__(self, text: str = "Okay.", engine: str = "elevenlabs:fake"):
        self.text, self.engine, self.calls = text, engine, []

    def __call__(self, path, args, available=None, work=None):
        self.calls.append((path, args))
        return self.text, self.engine, ""


class TranscribeTestCase(TempDirTestCase):
    """Runs transcribe.main() on scratch media, with the engine faked."""

    def setUp(self):
        super().setUp()
        self.out = self.dir / "transcripts"
        self.engine = FakeEngine()
        for target, value in [("transcribe_chunk", self.engine), ("date", FixedDate),
                              ("probe_duration", lambda path: 5.0), ("elevenlabs_available", lambda: True)]:
            patcher = mock.patch.object(transcribe, target, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def media(self, name: str, content: bytes) -> Path:
        path = self.dir / name
        path.write_bytes(content)
        return path

    def transcribe(self, *argv: str) -> tuple[int, dict, str]:
        code, out, err = support.run_main(transcribe, [*argv, "--output-dir", str(self.out)])
        return code, json.loads(out), err


class BuildFilenameTest(unittest.TestCase):
    def test_cases(self):
        cases = [
            ("plain sentence", "Notes from the planning call.", f"{DAY} - Notes from the planning call"),
            ("path characters are replaced", 'a/b\\c:d*e?"f"<g>|h', f"{DAY} - a b c d e f g h"),
            ("punctuation only", "...", f"{DAY} - transcript"),
            ("a leading dot would hide the file", ". hello", f"{DAY} - hello"),
            ("long text is cut with an ellipsis", "word " * 30, f"{DAY} - " + ("word " * 12).rstrip() + "…"),
        ]
        for name, text, want in cases:
            with self.subTest(name):
                self.assertEqual(transcribe.build_filename(text, DAY), want)


class ClaimPathsTest(TempDirTestCase):
    def test_picks_a_free_stem(self):
        stem = f"{DAY} - Okay"
        cases = [
            # name, files already there, media suffix, transcript, media
            ("nothing there yet", [], ".ogg", f"{stem}.txt", f"{stem}.ogg"),
            ("an earlier transcript", [f"{stem}.txt", f"{stem}.ogg"], ".ogg",
             f"{stem} (2).txt", f"{stem} (2).ogg"),
            ("two earlier ones", [f"{stem}.txt", f"{stem} (2).txt"], ".ogg",
             f"{stem} (3).txt", f"{stem} (3).ogg"),
            ("only the media name is taken", [f"{stem}.m4a"], ".m4a", f"{stem} (2).txt", f"{stem} (2).m4a"),
            ("no media copy wanted", [f"{stem}.m4a"], None, f"{stem}.txt", None),
        ]
        for name, existing, suffix, want_txt, want_media in cases:
            with self.subTest(name):
                for p in self.dir.iterdir():
                    p.unlink()
                self.touch(*existing)
                txt, media = transcribe.claim_paths(self.dir, stem, suffix)
                self.assertEqual(txt.name, want_txt)
                self.assertEqual(media.name if media else None, want_media)
                for p in existing:
                    self.assertEqual((self.dir / p).read_text(), "earlier", f"{p} must not change")
                # Only the claimed files are new; a half-claimed stem is released.
                new = sorted(set(self.names()) - set(existing))
                self.assertEqual(new, sorted(n for n in (want_txt, want_media) if n))

    def test_the_media_copy_never_takes_the_transcript_name(self):
        self.assertEqual(transcribe.media_suffix_of(Path("notes.TXT")), ".audio")
        self.assertEqual(transcribe.media_suffix_of(Path("recording")), ".audio")
        self.assertEqual(transcribe.media_suffix_of(Path("voice.ogg")), ".ogg")


class OutputFilesTest(TranscribeTestCase):
    def test_same_day_short_notes_keep_their_own_files(self):
        first = self.media("first.ogg", b"first recording")
        second = self.media("second.ogg", b"second recording")

        code, out1, err = self.transcribe(str(first))
        self.assertEqual(code, 0, err)
        self.engine.text = "Okay"  # a different note with the same stem
        code, out2, err = self.transcribe(str(second))
        self.assertEqual(code, 0, err)

        self.assertEqual(Path(out1["transcript_file"]).name, f"{DAY} - Okay.txt")
        self.assertEqual(Path(out2["transcript_file"]).name, f"{DAY} - Okay (2).txt")
        self.assertEqual(Path(out1["transcript_file"]).read_text(encoding="utf-8"), "Okay.")
        self.assertEqual(Path(out2["transcript_file"]).read_text(encoding="utf-8"), "Okay")
        self.assertEqual(Path(out1["audio_file"]).read_bytes(), b"first recording")
        self.assertEqual(Path(out2["audio_file"]).read_bytes(), b"second recording")


class KeepOriginalTest(TranscribeTestCase):
    def test_flag(self):
        cases = [
            ("default", [], True),
            ("--keep-original", ["--keep-original"], True),
            ("--no-keep-original", ["--no-keep-original"], False),
            ("the last one wins", ["--no-keep-original", "--keep-original"], True),
        ]
        for name, flags, kept in cases:
            with self.subTest(name):
                code, out, err = self.transcribe(str(self.media("note.ogg", b"audio")), *flags)
                self.assertEqual(code, 0, err)
                self.assertEqual(out["audio_file"] is not None, kept)
                if kept:
                    self.assertEqual(Path(out["audio_file"]).read_bytes(), b"audio")

    def test_move_original(self):
        # Only on request: the tool never moves a file it was not told to,
        # so one outside the media inbox is not taken from where it was.
        cases = [
            ("copy by default", [], True),
            ("--move-original", ["--move-original"], False),
        ]
        for name, flags, source_stays in cases:
            with self.subTest(name):
                source = self.media("note.ogg", b"audio")
                code, out, err = self.transcribe(str(source), *flags)
                self.assertEqual(code, 0, err)
                self.assertEqual(source.exists(), source_stays)
                self.assertEqual(Path(out["audio_file"]).read_bytes(), b"audio")
                self.assertEqual(Path(out["audio_file"]).parent, self.out)

    def test_move_original_needs_the_original_kept(self):
        source = self.media("note.ogg", b"audio")
        code, out, _ = self.transcribe(str(source), "--move-original", "--no-keep-original")
        self.assertEqual(code, 1)
        self.assertIn("--move-original", out["error"])
        self.assertTrue(source.exists())
        self.assertEqual(self.engine.calls, [], "refused before any work")

    def test_one_documented_switch(self):
        # --keep-original used to be a separate store_true flag that defaulted
        # to on, so passing it did nothing.
        code, out, _ = support.run_main(transcribe, ["--help"])
        self.assertEqual(code, 0)
        self.assertIn("--keep-original, --no-keep-original", out)


class Counter:
    """A stand-in function that counts its calls and returns or raises."""

    def __init__(self, result=None, raises=None):
        self.result, self.raises, self.calls = result, raises, 0

    def __call__(self, *args, **kwargs):
        self.calls += 1
        if self.raises is not None:
            raise self.raises
        return self.result(*args) if callable(self.result) else self.result


class EngineChoiceTest(TempDirTestCase):
    """Engine selection and fallback over a three-chunk recording."""

    def setUp(self):
        super().setUp()
        self.el_available = Counter(True)
        self.groq_available = Counter(True)
        self.el = Counter(lambda path, *rest: (f"el {path.stem}", "deu"))
        self.groq = Counter(lambda path, *rest: f"groq {path.stem}")
        self.extract = Counter(lambda path, work: path)
        self.splits: list[Path] = []
        for target, value in [
            ("elevenlabs_available", self.el_available), ("groq_available", self.groq_available),
            ("transcribe_elevenlabs", self.el), ("transcribe_groq", self.groq),
            ("extract_audio", self.extract), ("to_flac", self.to_flac),
            ("probe_duration", lambda path: 1800.0), ("split_audio", self.split),
            ("date", FixedDate),
        ]:
            patcher = mock.patch.object(transcribe, target, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        # As if ffmpeg were installed, so the recording is split.
        patcher = mock.patch.object(transcribe.shutil, "which", lambda name: f"/usr/bin/{name}")
        patcher.start()
        self.addCleanup(patcher.stop)
        self.out = self.dir / "out"
        self.source = self.dir / "meeting.ogg"
        self.source.write_bytes(b"audio")

    def split(self, path, seconds, work):
        chunks = [work / f"chunk-{i:03d}.wav" for i in range(3)]
        for c in chunks:
            c.write_bytes(b"pcm")
        self.splits = chunks
        return chunks

    def to_flac(self, path, work):
        out = work / f"{path.stem}.flac"
        out.write_bytes(b"flac")
        return out

    def run_tool(self, *flags: str) -> tuple[int, dict, str]:
        code, out, err = support.run_main(transcribe, [str(self.source), "--output-dir", str(self.out), *flags])
        return code, json.loads(out), err

    def test_elevenlabs_by_default(self):
        code, out, err = self.run_tool()
        self.assertEqual(code, 0, err)
        self.assertEqual(out["transcript"], "el chunk-000 el chunk-001 el chunk-002")
        self.assertEqual(out["engine"], "elevenlabs:scribe_v2")
        self.assertEqual(out["language"], "deu", "the language ElevenLabs detected")
        self.assertEqual((self.el_available.calls, self.groq_available.calls), (1, 1))
        self.assertEqual(self.groq.calls, 0)
        # No language unless one is asked for: ElevenLabs detects it per file.
        self.assertEqual(self.el.calls, 3)

    def test_the_work_folder_is_in_the_output_dir_and_removed(self):
        code, _, err = self.run_tool()
        self.assertEqual(code, 0, err)
        self.assertTrue(all(c.parent.parent == self.out for c in self.splits), self.splits)
        self.assertFalse(any(p.name.startswith(".transcribe-") for p in self.out.iterdir()))

    def test_one_failed_chunk_falls_back_for_that_chunk_only(self):
        def flaky(path, *rest):
            if path.stem == "chunk-001":
                raise RuntimeError("ElevenLabs answered 502")
            return f"el {path.stem}", "eng"

        self.el.result = flaky
        code, out, err = self.run_tool()
        self.assertEqual(code, 0, err)
        self.assertEqual(out["transcript"], "el chunk-000 groq chunk-001 el chunk-002")
        self.assertEqual(out["engine"], "elevenlabs:scribe_v2+groq:whisper-large-v3")
        self.assertEqual(self.el.calls, 3, "the next chunk tries ElevenLabs again")

    def test_a_refusing_bridge_is_not_asked_again(self):
        self.el.raises = transcribe.BridgeRefused("the bridge refused: this run has no tool elevenlabs_transcribe")
        code, out, err = self.run_tool()
        self.assertEqual(code, 0, err)
        self.assertEqual((self.el.calls, self.groq.calls), (1, 3))
        self.assertEqual(out["engine"], "groq:whisper-large-v3")
        self.assertEqual(out["language"], "auto-detected")

    def test_engine_errors_are_json(self):
        cases = [
            ("a Groq error", ["--engine", "groq"], self.groq, RuntimeError("401 bad key"),
             "Groq transcription failed: 401 bad key"),
            ("an ElevenLabs error without a fallback", ["--engine", "elevenlabs"], self.el,
             RuntimeError("over the monthly budget"),
             "ElevenLabs transcription failed and no fallback is configured: over the monthly budget"),
        ]
        for name, flags, failing, error, want in cases:
            with self.subTest(name):
                failing.raises = error
                code, out, err = self.run_tool(*flags)
                failing.raises = None
                self.assertEqual(code, 1)
                self.assertEqual(out["error"], want)
                self.assertNotIn("Traceback", err)
                self.assertFalse(any(c.exists() for c in self.splits), "chunks are cleaned up")

    def test_no_engine_at_all(self):
        self.el_available.result = self.groq_available.result = False
        code, out, _ = self.run_tool()
        self.assertEqual(code, 1)
        self.assertIn("No transcription engine available", out["error"])
        self.assertIn("FRIDOLIN_BRAIN_TOKEN_FILE", out["error"])

    def test_groq_hint_installs_into_the_venv(self):
        self.el_available.result = self.groq_available.result = False
        code, out, _ = self.run_tool("--engine", "groq")
        self.assertEqual(code, 1)
        self.assertIn(f"{transcribe.VENV}/bin/pip install groq", out["error"])

    def test_groq_hints_name_child_env_passthrough(self):
        # Brains get GROQ_API_KEY only when the bridge's config names it.
        self.el_available.result = self.groq_available.result = False
        for name, flags in [("--engine groq", ["--engine", "groq"]), ("no engine at all", [])]:
            with self.subTest(name):
                code, out, _ = self.run_tool(*flags)
                self.assertEqual(code, 1)
                self.assertIn("docs/CONFIGURATION.md#child_env_passthrough", out["error"])

    def test_a_missing_engine_fails_before_extracting_video_audio(self):
        self.source = self.dir / "clip.mp4"
        self.source.write_bytes(b"video")
        self.el_available.result = False
        code, out, _ = self.run_tool("--engine", "elevenlabs")
        self.assertEqual(code, 1)
        self.assertIn("--engine elevenlabs, but the bridge is not reachable", out["error"])
        self.assertEqual(self.extract.calls, 0)


class FakeBridge:
    """The bridge's brain API on loopback: answers POST /brain/mcp/call as
    the run's elevenlabs_transcribe tool would, and records each call."""

    def __init__(self, testcase: unittest.TestCase):
        self.calls: list[dict] = []
        self.status, self.answer = 200, None
        fake = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                fake.calls.append({"path": self.path, "auth": self.headers.get("Authorization"), **body})
                # Only the name: the fake reads no file a request names.
                name = body["arguments"]["path"].rsplit("/", 1)[-1]
                answer = fake.answer or {"content": [{"type": "text", "text": json.dumps(
                    {"text": f" text of {name} ", "language": "deu"})}]}
                data = json.dumps(answer).encode()
                self.send_response(fake.status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *args):
                pass

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        testcase.addCleanup(self.server.server_close)
        testcase.addCleanup(self.server.shutdown)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"


class ElevenLabsBridgeTest(TempDirTestCase):
    """The ElevenLabs engine against a fake brain API, with ffmpeg faked."""

    def setUp(self):
        super().setUp()
        token_file = self.dir / "run.token"
        token_file.write_text("run-token\n", encoding="utf-8")
        self.bridge = FakeBridge(self)
        for patcher in (mock.patch.dict(os.environ, {"FRIDOLIN_API": self.bridge.url + "/",
                                                     "FRIDOLIN_BRAIN_TOKEN_FILE": str(token_file),
                                                     # A proxy from the environment is never used.
                                                     "HTTP_PROXY": "http://127.0.0.1:9", "http_proxy": "http://127.0.0.1:9",
                                                     "NO_PROXY": "", "no_proxy": "", "GROQ_API_KEY": ""}),
                        mock.patch.object(transcribe.subprocess, "run", self.ffmpeg),
                        mock.patch.object(transcribe.shutil, "which", lambda name: f"/usr/bin/{name}"),
                        mock.patch.object(transcribe, "probe_duration", lambda path: 5.0),
                        mock.patch.object(transcribe, "date", FixedDate)):
            patcher.start()
            self.addCleanup(patcher.stop)
        self.flac_size = 1000
        self.source = self.dir / "voice.ogg"
        self.source.write_bytes(b"opus")

    def ffmpeg(self, cmd, **kwargs):
        Path(cmd[-1]).write_bytes(b"f" * self.flac_size)
        return types.SimpleNamespace(returncode=0, stdout="", stderr="")

    def run_tool(self, *flags: str) -> tuple[int, dict, str]:
        code, out, err = support.run_main(transcribe, [str(self.source), "--output-dir", str(self.dir / "out"), *flags])
        return code, json.loads(out), err

    def test_the_tool_is_called_with_the_runs_token(self):
        code, out, err = self.run_tool()
        self.assertEqual(code, 0, err)
        self.assertEqual(out["transcript"], "text of voice.flac")
        self.assertEqual((out["engine"], out["language"]), ("elevenlabs:scribe_v2", "deu"))
        (call,) = self.bridge.calls
        self.assertEqual((call["path"], call["auth"], call["name"]), ("/brain/mcp/call", "Bearer run-token", "elevenlabs_transcribe"))
        self.assertEqual(set(call["arguments"]), {"path", "model"}, "no language: ElevenLabs detects it")
        self.assertEqual(call["arguments"]["model"], "scribe_v2")
        upload = Path(call["arguments"]["path"])
        self.assertTrue(upload.is_absolute())
        self.assertEqual(upload.parent.parent, self.dir / "out", "a file the bridge may read")
        self.assertFalse(upload.parent.exists(), "removed afterwards")

    def test_language_and_model_are_passed_on(self):
        code, _, err = self.run_tool("--language", "en", "--model", "scribe_v1")
        self.assertEqual(code, 0, err)
        self.assertEqual(self.bridge.calls[0]["arguments"]["language"], "en")
        self.assertEqual(self.bridge.calls[0]["arguments"]["model"], "scribe_v1")

    def test_errors_from_the_bridge(self):
        cases = [
            ("the tool failed", 200, {"content": [{"type": "text", "text": "ElevenLabs refused: 401"}], "isError": True},
             "ElevenLabs refused: 401"),
            ("no such tool", 404, {"error": "this run has no tool elevenlabs_transcribe"},
             "the bridge refused: this run has no tool elevenlabs_transcribe"),
            ("the bridge broke", 500, {"error": "boom"}, "the bridge answered 500: boom"),
        ]
        for name, status, answer, want in cases:
            with self.subTest(name):
                self.bridge.status, self.bridge.answer = status, answer
                code, out, _ = self.run_tool("--engine", "elevenlabs")
                self.assertEqual(code, 1)
                self.assertEqual(out["error"], f"ElevenLabs transcription failed and no fallback is configured: {want}")

    def test_an_upload_over_the_limit_is_not_sent(self):
        with mock.patch.object(transcribe, "MAX_UPLOAD", 999):
            code, out, _ = self.run_tool()
        self.assertEqual(code, 1)
        self.assertIn("pass a smaller --chunk-seconds", out["error"])
        self.assertEqual(self.bridge.calls, [])


class ChunkSizeTest(unittest.TestCase):
    def test_a_default_chunk_fits_the_limit(self):
        # FLAC is never much larger than the 16-bit 16 kHz mono PCM it codes.
        pcm = transcribe.DEFAULT_CHUNK_SECONDS * 1.1 * 16000 * 2
        self.assertLess(pcm * 1.05, transcribe.MAX_UPLOAD)
        self.assertLessEqual(transcribe.MAX_UPLOAD, 25 << 20, "under the bridge's 25 MiB")


class FakeGroq:
    """Stands in for the groq package: records each client and each upload.

    fail_with, when set, is what every upload raises.
    """

    def __init__(self):
        self.clients: list[dict] = []
        self.uploads: list[dict] = []
        self.fail_with: Exception | None = None
        fake = self

        class Groq:
            def __init__(self, **kwargs):
                fake.clients.append(kwargs)
                self.audio = types.SimpleNamespace(transcriptions=types.SimpleNamespace(create=self.create))

            def create(self, **kwargs):
                fake.uploads.append(kwargs)
                if fake.fail_with is not None:
                    raise fake.fail_with
                return types.SimpleNamespace(text=f" text of {kwargs['file'][0]} ")

        self.module = types.ModuleType("groq")
        self.module.Groq = Groq


class GroqEngineTest(TempDirTestCase):
    """The Groq engine over a three-chunk recording, with the SDK faked."""

    def setUp(self):
        super().setUp()
        self.groq = FakeGroq()
        self.converted: list[Path] = []
        for target, value in [
            ("elevenlabs_available", lambda: False), ("_GROQ", None), ("to_flac", self.to_flac),
            ("probe_duration", lambda path: 1800.0), ("split_audio", self.split),
            ("date", FixedDate),
        ]:
            patcher = mock.patch.object(transcribe, target, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        for patcher in (mock.patch.dict(sys.modules, {"groq": self.groq.module}),
                        mock.patch.dict(os.environ, {"GROQ_API_KEY": "test-groq-key"}),
                        mock.patch.object(transcribe.shutil, "which", lambda name: f"/usr/bin/{name}")):
            patcher.start()
            self.addCleanup(patcher.stop)
        self.source = self.dir / "meeting.ogg"
        self.source.write_bytes(b"audio")

    def split(self, path, seconds, work):
        chunks = [work / f"chunk-{i:03d}.wav" for i in range(3)]
        for c in chunks:
            c.write_bytes(b"pcm")
        return chunks

    def to_flac(self, path: Path, work: Path) -> Path:
        out = work / f"{path.stem}.flac"
        out.write_bytes(b"flac")
        self.converted.append(out)
        return out

    def run_tool(self, *flags: str) -> tuple[int, dict, str]:
        code, out, err = support.run_main(transcribe, [str(self.source), "--output-dir", str(self.dir / "out"), *flags])
        return code, json.loads(out), err

    def test_one_client_whose_sdk_retries(self):
        code, out, err = self.run_tool("--engine", "groq", "--language", "de", "--prompt", "Names: Quoxel")
        self.assertEqual(code, 0, err)
        self.assertEqual(out["transcript"], "text of chunk-000.flac text of chunk-001.flac text of chunk-002.flac")
        self.assertEqual(self.groq.clients, [{"api_key": "test-groq-key", "max_retries": transcribe.GROQ_RETRIES}])
        self.assertEqual([u["file"] for u in self.groq.uploads],
                         [(f"chunk-00{i}.flac", b"flac") for i in range(3)])
        self.assertTrue(all(u["language"] == "de" and u["model"] == "whisper-large-v3" and u["prompt"] == "Names: Quoxel"
                            for u in self.groq.uploads))
        self.assertFalse(any(p.exists() for p in self.converted), "the FLAC copies are removed")

    def test_errors_are_not_retried_again(self):
        # The SDK has retried a rate limit already; a second loop here made
        # one chunk about 15 requests, and took "sample rate" for a limit.
        for msg in ("429 rate limit reached", "unsupported sample rate"):
            with self.subTest(msg):
                self.groq.uploads.clear()
                self.groq.fail_with = RuntimeError(msg)
                code, out, _err = self.run_tool("--engine", "groq")
                self.assertEqual(code, 1)
                self.assertEqual(out["error"], f"Groq transcription failed: {msg}")
                self.assertEqual(len(self.groq.uploads), 1)


class FFmpegTest(TempDirTestCase):
    """What transcribe.py asks ffmpeg for, with ffmpeg itself faked."""

    def setUp(self):
        super().setUp()
        self.calls: list[list[str]] = []
        for patcher in (mock.patch.object(transcribe.subprocess, "run", self.ffmpeg),
                        mock.patch.object(transcribe.shutil, "which", lambda name: f"/usr/bin/{name}")):
            patcher.start()
            self.addCleanup(patcher.stop)

    def ffmpeg(self, cmd, **kwargs):
        self.calls.append(cmd)
        out = Path(cmd[-1])
        if "%03d" in out.name:
            for i in range(2):
                (out.parent / (out.name % i)).write_bytes(b"pcm")
        else:
            out.write_bytes(b"out")
        return types.SimpleNamespace(returncode=0, stdout="", stderr="")

    def test_uploads_are_16khz_mono_flac(self):
        out = transcribe.to_flac(self.dir / "voice.ogg", self.dir)
        (cmd,) = self.calls
        self.assertEqual(cmd[:4], ["ffmpeg", "-y", "-i", str(self.dir / "voice.ogg")])
        self.assertIn("-ac 1 -ar 16000 -c:a flac", " ".join(cmd))
        self.assertEqual(out, self.dir / "voice.flac")

    def test_chunks_are_decoded_not_copied(self):
        chunks = transcribe.split_audio(self.dir / "meeting.m4a", 600, self.dir)
        (cmd,) = self.calls
        self.assertNotIn("copy", cmd)
        self.assertIn("-acodec pcm_s16le -ac 1 -ar 16000", " ".join(cmd))
        self.assertEqual([c.name for c in chunks], ["chunk-000.wav", "chunk-001.wav"])


class SkillTest(unittest.TestCase):
    def test_the_skill_runs_the_tool_with_the_venvs_python(self):
        # The venv the install hints name is the one the skill runs.
        skill = (support.TOOLS_DIR.parent / "examples" / "skills" / "transcription.md").read_text(encoding="utf-8")
        venv_python = transcribe.VENV.replace("~", "$HOME", 1) + "/bin/python"
        self.assertIn(f'py="{venv_python}"; [ -x "$py" ] || py=python3', skill)
        runs = [line for line in skill.splitlines() if '/transcribe.py"' in line and "uv run" not in line]
        self.assertTrue(runs)
        for line in runs:
            self.assertTrue(line.startswith('"$py" '), line)


class ErrorBoundaryTest(TranscribeTestCase):
    def test_anything_unexpected_is_a_json_error(self):
        with mock.patch.object(transcribe, "build_filename", side_effect=KeyError("boom")):
            code, out, err = self.transcribe(str(self.media("note.ogg", b"audio")))
        self.assertEqual(code, 1)
        self.assertEqual(out["error"], "Transcription failed: KeyError: 'boom'")
        self.assertIn("Traceback", err)  # for whoever debugs it, on stderr

    def test_a_usage_mistake_is_a_json_error(self):
        code, out, err = support.run_main(transcribe, ["--engine", "whisper"])
        self.assertEqual(code, 1)
        self.assertIn("invalid choice", json.loads(out)["error"])
        self.assertIn("usage:", err)


if __name__ == "__main__":
    unittest.main()
