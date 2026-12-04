"""meetingd -- the in-container session/media supervisor for the Citadel meeting
module (aceteam-ai/citadel-cli#514).

This is the sidecar control API that packages the meeting media stack
(Chromium + Xvfb + PulseAudio null sink + ffmpeg) as an installable citadel
module. The MEETING_JOIN job handler on the host is UNCHANGED; a later PR wires
it to drive this API over loopback CDP. For the first PR this proves the vertical
slice: a real health gate that guarantees non-silent audio capture, and a
session endpoint that launches Chromium on the managed Xvfb with a live CDP port.

Endpoints (all loopback only -- the compose binds the published ports to
127.0.0.1):

    GET    /health                       canary-tone audio probe (the point of
                                          this PR): loads a null sink, plays a
                                          generated tone into it, records the
                                          sink monitor, and asserts non-silence.
                                          200 when audio capture works, 503 when
                                          it does not (5xx so catalog.ProbeHealth
                                          treats it as unhealthy, never a 4xx
                                          which that prober counts as healthy).
    POST   /sessions                      launch Chromium on Xvfb :99 routed into
                                          a per-meeting null sink; returns the
                                          live CDP port.
    POST   /sessions/{id}/record          start ffmpeg recording the session sink
                                          monitor into a WAV under /workspace.
    POST   /sessions/{id}/record/stop     SIGINT ffmpeg so the WAV trailer is
                                          finalized (valid WAV), same semantics as
                                          the host NullSinkRecorder.
    DELETE /sessions/{id}                 kill Chromium, unload the sink.
    GET    /sessions/{id}                 session status.

The chrome launch flags mirror the host builder (internal/platform/cobrowse.go
buildChromeArgs + meeting_browser.go buildMeetingChromeArgs) so the container and
host record identically. Two flags are load-bearing and MUST NOT drift:
  --autoplay-policy=no-user-gesture-required  (#5098: without it the bot joins but
                                               records pure silence)
  --password-store=basic                      (#5122: build-independent cookie
                                               crypto for the seeded profile)
One flag is a container-specific delta from the host builder, documented inline:
  --remote-debugging-address=0.0.0.0          (host uses 127.0.0.1; a docker port
                                               publish cannot reach a container
                                               loopback bind, so CDP binds all
                                               interfaces INSIDE the container and
                                               the compose publish restricts it to
                                               host loopback)
The renderer sandbox is opt-in (citadel-cli#1788): by default --no-sandbox stays
and nothing is checked. With MEETING_REQUIRE_SANDBOX=1 (set by the run contract,
which also passes a pinned seccomp profile) there is no --no-sandbox and
start_session refuses to hand out a session until sandbox_check verifies the
renderer is sandboxed.
"""

from __future__ import annotations

import array
import math
import os
import shutil
import signal
import stat
import subprocess
import tempfile
import threading
import time
import uuid
import wave
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager, contextmanager
from dataclasses import dataclass, field
from typing import BinaryIO, Iterator

from fastapi import FastAPI, Request, Response
from fastapi.responses import JSONResponse, StreamingResponse
from pydantic import BaseModel
from starlette.concurrency import run_in_threadpool

import sandbox_check


def _truthy(val: str | None) -> bool:
    return (val or "").strip().lower() in {"1", "true", "yes", "on"}

# --- configuration (env, with the same defaults the service.yaml declares) ---

MEETINGD_PORT = int(os.environ.get("MEETINGD_PORT", "8102"))
# The CDP port meetingd reports and the compose publishes (via socat). Chromium
# itself binds MEETING_CDP_INTERNAL_PORT on 127.0.0.1; a socat forwarder bridges
# the container-external port to it (see the Dockerfile note).
MEETING_CDP_PORT = int(os.environ.get("MEETING_CDP_PORT", "9223"))
MEETING_CDP_INTERNAL_PORT = int(os.environ.get("MEETING_CDP_INTERNAL_PORT", "9222"))
DISPLAY = os.environ.get("DISPLAY", ":99")
PROFILE_DIR = os.environ.get("MEETING_PROFILE_DIR", "/profile")
WORKSPACE = os.environ.get("CITADEL_WORKSPACE", "/workspace")

# Browser choice (citadel-cli#1788). The run contract passes MEETING_BROWSER; only
# stock chromium exists today, and an unknown value is refused rather than
# silently falling back, so adding a kind later is one entry here plus its binary
# lookup in _browser_binary.
SUPPORTED_BROWSERS = ("chromium",)
BROWSER_KIND = os.environ.get("MEETING_BROWSER", "chromium") or "chromium"

# Renderer sandbox (citadel-cli#1788). OFF by default so the image behaves exactly
# as it always has for callers that predate it (the catalog meeting module pulls
# :latest and runs under the engine's default seccomp, where Chromium's sandbox
# cannot start): it keeps --no-sandbox and runs no check. The browser-runtime run
# contract passes MEETING_REQUIRE_SANDBOX=1, which drops --no-sandbox, runs
# sandbox_check on every session and refuses sessions that fail it.
REQUIRE_SANDBOX = _truthy(os.environ.get("MEETING_REQUIRE_SANDBOX"))
SANDBOX_VERIFY_TIMEOUT = float(os.environ.get("MEETING_SANDBOX_VERIFY_TIMEOUT", "20"))

# Silence floor for the canary probe, in dBFS. A 440 Hz tone captured through the
# null-sink monitor lands well above -30 dBFS; pure silence (the failure mode that
# recorded nothing in the live crash) is near the WAV noise floor around
# -90 dBFS. -50 dBFS is a wide margin either side.
CANARY_FLOOR_DBFS = -50.0

# The mono/16 kHz WAV format faster-whisper wants; identical to the host
# buildAudioFFmpegArgs so the transcribe sidecar reads it unchanged.
WAV_CHANNELS = "1"
WAV_RATE = "16000"

# --- virtual microphone (bot -> room speaking path, aceteam#7079) ---
#
# The container boots (citadel.pa) a null sink MIC_SINK whose monitor is remapped
# to a real capture source MIC_SOURCE, set as the default source so the Chromium
# tab publishes it as its mic. Audio played INTO MIC_SINK is therefore heard by the
# meeting. This is strictly ADDITIVE to the capture path (the per-meeting sinks and
# the canary both name `<sink>.monitor` EXPLICITLY, so making MIC_SOURCE the default
# source cannot touch them): a bot that never calls /mic/play publishes silence,
# exactly as before.
MIC_SINK = os.environ.get("MEETING_MIC_SINK", "citadel_mic")
MIC_SOURCE = os.environ.get("MEETING_MIC_SOURCE", "citadel_virtmic")
# By default a missing virtual mic is REPORTED in /health (never fails it): a node
# that pulls the new image but hits a remap-source hiccup must keep its existing
# meeting-CAPTURE capability, which works today. Set MEETING_MIC_REQUIRED truthy on
# a speaking node to make an absent mic a hard 503.
MIC_REQUIRED = _truthy(os.environ.get("MEETING_MIC_REQUIRED"))
# Upper bound on a single /mic/play or /mic/play/pcm playback. A TTS clip is
# seconds-to-a-minute; this is a safety cap, not the expected duration.
MIC_PLAY_TIMEOUT = int(os.environ.get("MEETING_MIC_PLAY_TIMEOUT", "120"))
# Default raw-PCM format for /mic/play/pcm when the caller omits the query params.
MIC_PCM_RATE = int(os.environ.get("MEETING_MIC_PCM_RATE", "24000"))
MIC_PCM_CHANNELS = int(os.environ.get("MEETING_MIC_PCM_CHANNELS", "1"))
# Bound the loopback control surface even though it is not mesh-exposed. Twenty-four
# MiB covers 120 seconds of the largest accepted stream (48 kHz stereo s16le is
# 23,040,000 bytes), while keeping a local peer from pinning unbounded memory.
MIC_PCM_MAX_BYTES = max(1, int(os.environ.get("MEETING_MIC_PCM_MAX_BYTES", str(24 << 20))))
MIC_PCM_MIN_RATE = 8000
MIC_PCM_MAX_RATE = 48000
MIC_PCM_MAX_CHANNELS = 2
# Room-monitor capture uses the realtime engine's PCM16 format by default and is
# bounded to the same sane format range as microphone playback.
CAPTURE_PCM_RATE = int(os.environ.get("MEETING_CAPTURE_PCM_RATE", "24000"))
CAPTURE_PCM_CHANNELS = int(os.environ.get("MEETING_CAPTURE_PCM_CHANNELS", "1"))
CAPTURE_CHUNK_BYTES = max(2, int(os.environ.get("MEETING_CAPTURE_CHUNK_BYTES", "1920")))
# Decode one second past the accepted duration so a longer source cannot hide
# behind ffmpeg's output truncation. Mono 48 kHz s16le is 96,000 bytes/second;
# the small allowance covers the WAV container header and metadata chunks.
MIC_DECODE_LIMIT_SECONDS = MIC_PLAY_TIMEOUT + 1
MIC_DECODE_MAX_BYTES = MIC_DECODE_LIMIT_SECONDS * 48000 * 2 + 4096

# Serializes injection so two overlapping clips never garble the mic. One clip at
# a time; a second concurrent request gets 409. The session-scoped mic-stop route
# terminates the tracked child for realtime barge-in without ending the session.
_mic_lock = threading.Lock()


def _chromium_binary() -> str | None:
    for name in ("chromium", "chromium-browser", "chrome", "google-chrome"):
        path = shutil.which(name)
        if path:
            return path
    return None


def _browser_binary() -> str | None:
    """Path of the selected browser, or None. Unknown kinds find nothing."""
    if BROWSER_KIND == "chromium":
        return _chromium_binary()
    return None


def build_chrome_args(cdp_port: int, profile_dir: str) -> list[str]:
    """Chromium command line for a meeting-bot launch inside the container.

    Mirrors internal/platform buildChromeArgs(meeting options) EXCEPT for the
    container delta (--no-sandbox unless MEETING_REQUIRE_SANDBOX; see REQUIRE_SANDBOX). CDP binds 127.0.0.1 exactly
    like the host builder; a socat forwarder (not a chrome flag) is what exposes it
    on the published port. Pure function so the flag set -- especially the two
    load-bearing flags -- is unit-testable without launching a browser.
    """
    args = [
        f"--remote-debugging-port={cdp_port}",
        # Loopback CDP bind, identical to the host builder. Modern Chromium refuses
        # a non-loopback debugging bind, so exposure is done by socat, not here.
        "--remote-debugging-address=127.0.0.1",
        f"--user-data-dir={profile_dir}",
        "--no-first-run",
        "--no-default-browser-check",
        # Session-local only; restored profiles must not enroll the node browser.
        "--allow-browser-signin=false",
        "--disable-sync",
        "--start-maximized",
        # stealth (on by default on the host)
        "--disable-blink-features=NavigationApi,AutomationControlled",
        "--lang=en-US",
        # merged disable-features, emitted once (host builder note)
        "--disable-features=Translate",
        # softwareGL: managed Xvfb has no GPU
        "--disable-gpu",
        # load-bearing (#5122): build-independent cookie crypto for the profile
        "--password-store=basic",
        # load-bearing (#5098): let incoming WebRTC audio play with no user gesture
        "--autoplay-policy=no-user-gesture-required",
    ]
    if not REQUIRE_SANDBOX:
        # Historical behaviour, kept unless the run contract requires the sandbox.
        args.append("--no-sandbox")
    # Bounded disk cache (aceteam-ai/citadel-cli#1760): the container runner sets
    # MEETING_DISK_CACHE_MB so a long session cannot grow the profile mount.
    cache_mb = os.environ.get("MEETING_DISK_CACHE_MB", "")
    if cache_mb.isdigit() and int(cache_mb) > 0:
        args.append(f"--disk-cache-size={int(cache_mb) * 1024 * 1024}")
    return args


def _pactl_env() -> dict[str, str]:
    """Environment for pulse client tools. PULSE_SERVER / XDG_RUNTIME_DIR are set
    on the meetingd process by supervisord and inherited here; passing os.environ
    keeps that wiring intact for every subprocess."""
    return dict(os.environ)


def pulse_ready() -> bool:
    """True when a PulseAudio-protocol server answers (`pactl info`), the same
    pre-flight the host audio stack uses before advertising the meeting tag."""
    if not shutil.which("pactl"):
        return False
    try:
        r = subprocess.run(
            ["pactl", "info"],
            env=_pactl_env(),
            capture_output=True,
            timeout=5,
        )
        return r.returncode == 0
    except (subprocess.SubprocessError, OSError):
        return False


def _load_null_sink(sink_name: str) -> str:
    """Load a null sink and return its pactl module id. Mirrors the host
    NullSinkRecorder.LoadSink pactl invocation."""
    out = subprocess.check_output(
        [
            "pactl",
            "load-module",
            "module-null-sink",
            f"sink_name={sink_name}",
            f"sink_properties=device.description={sink_name}",
        ],
        env=_pactl_env(),
        timeout=10,
    )
    module_id = out.decode().strip()
    if not module_id:
        raise RuntimeError(f"pactl returned no module id for sink {sink_name}")
    return module_id


def _unload_module(module_id: str) -> None:
    try:
        subprocess.run(
            ["pactl", "unload-module", module_id],
            env=_pactl_env(),
            capture_output=True,
            timeout=10,
        )
    except (subprocess.SubprocessError, OSError):
        pass


def _pactl_short(kind: str) -> list[str]:
    """Names of the pulse objects of `kind` ("sinks"/"sources") via `pactl list
    short`. Column 1 is the object name (tab-separated). Returns [] on any failure
    so a probe treats 'pactl unavailable' the same as 'object absent'."""
    if not shutil.which("pactl"):
        return []
    try:
        r = subprocess.run(
            ["pactl", "list", "short", kind],
            env=_pactl_env(),
            capture_output=True,
            timeout=5,
            text=True,
            check=False,
        )
    except (subprocess.SubprocessError, OSError):
        return []
    if r.returncode != 0:
        return []
    names: list[str] = []
    for line in r.stdout.splitlines():
        parts = line.split("\t")
        if len(parts) >= 2:
            names.append(parts[1])
    return names


def virtual_mic_present() -> bool:
    """True when BOTH the virtual-mic null sink and its remapped source exist, i.e.
    citadel.pa's mic topology loaded. Cheap (two `pactl list short` calls), so it is
    safe to call on every /health."""
    return MIC_SINK in _pactl_short("sinks") and MIC_SOURCE in _pactl_short("sources")


def build_mic_decode_ffmpeg_args(out_path: str) -> list[str]:
    """Decode a streamable audio file from stdin into a bounded plain WAV.

    ``pipe`` is the only allowed protocol, so playlist/container content cannot
    make ffmpeg fetch a URL or open another local file. The output is mono 48 kHz
    s16le and is capped one second beyond the accepted playback duration; the
    caller inspects the decoded WAV and rejects anything over the real limit.
    """
    return [
        "ffmpeg",
        "-hide_banner",
        "-loglevel",
        "error",
        "-protocol_whitelist",
        "pipe",
        "-i",
        "pipe:0",
        "-t",
        str(MIC_DECODE_LIMIT_SECONDS),
        "-ac",
        "1",
        "-ar",
        "48000",
        "-c:a",
        "pcm_s16le",
        "-f",
        "wav",
        "-fs",
        str(MIC_DECODE_MAX_BYTES),
        "-y",
        out_path,
    ]


def build_paplay_mic_args(sink: str, wav_path: str) -> list[str]:
    """paplay args to play a WAV into `sink` (the virtual-mic null sink). Mirrors the
    canary's `paplay --device=<sink> <file>` invocation, which is proven to work."""
    return ["paplay", f"--device={sink}", wav_path]


def build_pacat_mic_args(sink: str, rate: int, channels: int) -> list[str]:
    """pacat args to play raw signed-16-bit little-endian PCM (read from stdin) into
    `sink`. This is the low-latency path a realtime TTS engine would stream to. Pure
    so the format flags are unit-testable."""
    return [
        "pacat",
        "--playback",
        f"--device={sink}",
        "--format=s16le",
        f"--rate={int(rate)}",
        f"--channels={int(channels)}",
    ]


def build_pacat_capture_args(source: str, rate: int, channels: int) -> list[str]:
    """Record a session monitor as raw s16le PCM on stdout."""
    return [
        "pacat",
        "--record",
        f"--device={source}",
        "--format=s16le",
        f"--rate={int(rate)}",
        f"--channels={int(channels)}",
        "--latency-msec=20",
    ]


class MicMediaError(ValueError):
    """The requested media violates the bounded speaking contract."""


class MicPlaybackCancelled(RuntimeError):
    """The owning meeting session ended while its audio was being processed."""


def _run_mic_process(
    session: Session,
    args: list[str],
    *,
    timeout: float,
    input_bytes: bytes | None = None,
    input_stream: BinaryIO | None = None,
    capture_output: bool = False,
) -> bytes:
    """Run and track one mic subprocess so session teardown can cancel it.

    The process is registered without holding the lock while waiting. Teardown
    marks the session ending and terminates the registered child, which prevents
    meeting-A audio from continuing into a later meeting-B session.
    """
    with session.lock:
        if session.ending:
            raise MicPlaybackCancelled("meeting session ended")
        # Check + spawn + registration are one critical section. Starting the
        # child before this lock would leave a narrow stale-session race where
        # teardown could finish and a later meeting could start just before the
        # old child connected to the node-wide mic.
        if input_bytes is not None and input_stream is not None:
            raise ValueError("mic process accepts only one stdin source")
        proc = subprocess.Popen(
            args,
            env=_pactl_env(),
            stdin=subprocess.PIPE if input_bytes is not None else input_stream,
            stdout=subprocess.PIPE if capture_output else None,
            stderr=subprocess.PIPE if capture_output else None,
        )
        session.mic_process = proc
    try:
        stdout, stderr = proc.communicate(input=input_bytes, timeout=timeout)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()
        raise
    finally:
        with session.lock:
            if session.mic_process is proc:
                session.mic_process = None
    if proc.returncode != 0:
        with session.lock:
            cancelled = session.ending
        if cancelled:
            raise MicPlaybackCancelled("meeting session ended")
        raise subprocess.CalledProcessError(proc.returncode, args, output=stdout, stderr=stderr)
    return stdout or b""


@contextmanager
def _open_workspace_audio(src_path: str) -> Iterator[BinaryIO]:
    """Open a regular workspace file without following its final symlink.

    The post-open ``/proc/self/fd`` check validates the inode actually opened, so
    replacing an intermediate directory between path validation and ``open`` does
    not turn the request into a read outside the workspace.
    """
    flags = os.O_RDONLY | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(src_path, flags)
    except OSError as exc:
        raise MicMediaError("audio file could not be opened safely") from exc
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise MicMediaError("audio input must be a regular file")
        workspace_root = os.path.realpath(WORKSPACE)
        opened_path = os.path.realpath(f"/proc/self/fd/{fd}")
        try:
            confined = os.path.commonpath([workspace_root, opened_path]) == workspace_root
        except ValueError:
            confined = False
        if not confined:
            raise MicMediaError("audio input escapes the workspace")
        with os.fdopen(fd, "rb") as stream:
            fd = -1
            yield stream
    finally:
        if fd >= 0:
            os.close(fd)


def _validate_decoded_mic_wav(wav_path: str) -> None:
    try:
        size = os.path.getsize(wav_path)
        with wave.open(wav_path, "rb") as decoded:
            rate = decoded.getframerate()
            frames = decoded.getnframes()
    except (OSError, wave.Error) as exc:
        raise MicMediaError("decoded audio is not a valid WAV") from exc
    if size > MIC_DECODE_MAX_BYTES:
        raise MicMediaError("decoded audio is too large")
    if rate <= 0 or frames / rate > MIC_PLAY_TIMEOUT:
        raise MicMediaError(f"audio duration exceeds {MIC_PLAY_TIMEOUT} seconds")


def _play_file_into_mic(session: Session, src_path: str) -> None:
    """Decode `src_path` to a scratch WAV and play it into MIC_SINK, so it is
    published on the virtual mic into the live meeting. Blocks until playback
    finishes (pulse paces the null sink at wall-clock rate)."""
    tmpdir = tempfile.mkdtemp(prefix="mic_")
    wav = os.path.join(tmpdir, "play.wav")
    # ONE budget shared across decode + playback (not MIC_PLAY_TIMEOUT each), so
    # meetingd's total worst case stays under MIC_PLAY_TIMEOUT and never holds
    # _mic_lock past the Go client's (larger) timeout -- otherwise the next call
    # gets a confusing 409 while a runaway clip is still "playing".
    start = time.monotonic()
    try:
        with _open_workspace_audio(src_path) as source:
            try:
                _run_mic_process(
                    session,
                    build_mic_decode_ffmpeg_args(wav),
                    input_stream=source,
                    timeout=MIC_PLAY_TIMEOUT,
                )
            except subprocess.CalledProcessError as exc:
                raise MicMediaError("audio could not be decoded safely") from exc
        _validate_decoded_mic_wav(wav)
        remaining = max(1.0, MIC_PLAY_TIMEOUT - (time.monotonic() - start))
        _run_mic_process(
            session,
            build_paplay_mic_args(MIC_SINK, wav),
            timeout=remaining,
        )
    finally:
        shutil.rmtree(tmpdir, ignore_errors=True)


def _play_pcm_into_mic(session: Session, pcm: bytes, rate: int, channels: int) -> None:
    """Play raw s16le PCM bytes into MIC_SINK via pacat. Blocks until done."""
    _run_mic_process(
        session,
        build_pacat_mic_args(MIC_SINK, rate, channels),
        input_bytes=pcm,
        timeout=MIC_PLAY_TIMEOUT,
    )


def build_record_ffmpeg_args(monitor_source: str, out_path: str) -> list[str]:
    """ffmpeg args to record a pulse monitor to mono/16 kHz WAV. Identical to the
    host buildAudioFFmpegArgs so the recorded file is byte-for-byte the format the
    whisper sidecar already consumes."""
    return [
        "ffmpeg",
        "-hide_banner",
        "-loglevel",
        "error",
        "-f",
        "pulse",
        "-i",
        monitor_source,
        "-ac",
        WAV_CHANNELS,
        "-ar",
        WAV_RATE,
        "-y",
        out_path,
    ]


def _wav_rms_dbfs(path: str) -> float:
    """RMS of a 16-bit PCM WAV in dBFS. -120 for empty/silent so the caller can
    treat 'no samples' the same as 'flat silence'."""
    with wave.open(path, "rb") as w:
        if w.getsampwidth() != 2:
            raise ValueError("canary WAV is not 16-bit PCM")
        frames = w.readframes(w.getnframes())
    if not frames:
        return -120.0
    samples = array.array("h")
    samples.frombytes(frames)
    if len(samples) == 0:
        return -120.0
    sum_sq = 0.0
    for s in samples:
        sum_sq += float(s) * float(s)
    rms = math.sqrt(sum_sq / len(samples))
    if rms < 1e-9:
        return -120.0
    return 20.0 * math.log10(rms / 32768.0)


class CanaryResult(BaseModel):
    ok: bool
    rms_dbfs: float
    floor_dbfs: float = CANARY_FLOOR_DBFS
    detail: str = ""


def _generate_tone(path: str) -> None:
    """Render a 1 s 440 Hz tone to a WAV with ffmpeg's lavfi sine source."""
    subprocess.run(
        [
            "ffmpeg",
            "-hide_banner",
            "-loglevel",
            "error",
            "-f",
            "lavfi",
            "-i",
            "sine=frequency=440:duration=1",
            "-ac",
            "2",
            "-ar",
            "44100",
            "-y",
            path,
        ],
        env=_pactl_env(),
        check=True,
        timeout=15,
    )


def run_canary() -> CanaryResult:
    """The load-bearing health probe: prove the container can actually capture
    audio. Load a private null sink, play a tone into it, record its monitor, and
    assert the recording is not silent. This converts 'silent WAV discovered after
    a 1-hour meeting' into 'module unhealthy before dispatch'.

    Ordering matters (#5098-class bug): the recorder must be running before the
    tone plays, and pulse must answer before either. run_canary assumes pulse_ready
    was checked by the caller."""
    sink = f"citadel_canary_{uuid.uuid4().hex[:8]}"
    module_id = _load_null_sink(sink)
    tmpdir = tempfile.mkdtemp(prefix="canary_")
    tone = os.path.join(tmpdir, "tone.wav")
    cap = os.path.join(tmpdir, "cap.wav")
    rec: subprocess.Popen[bytes] | None = None
    try:
        _generate_tone(tone)
        # Record ~1.5 s of the sink monitor.
        rec_args = build_record_ffmpeg_args(f"{sink}.monitor", cap)
        rec_args = rec_args[:1] + ["-t", "1.5"] + rec_args[1:]
        rec = subprocess.Popen(rec_args, env=_pactl_env())
        # Let the recorder attach to the monitor before the tone plays.
        time.sleep(0.3)
        subprocess.run(
            ["paplay", f"--device={sink}", tone],
            env=_pactl_env(),
            check=True,
            timeout=10,
        )
        rec.wait(timeout=5)
        rms = _wav_rms_dbfs(cap)
        ok = rms > CANARY_FLOOR_DBFS
        return CanaryResult(
            ok=ok,
            rms_dbfs=round(rms, 2),
            detail="non-silent capture" if ok else "captured silence",
        )
    finally:
        if rec is not None and rec.poll() is None:
            rec.send_signal(signal.SIGINT)
            try:
                rec.wait(timeout=5)
            except subprocess.TimeoutExpired:
                rec.kill()
        _unload_module(module_id)
        shutil.rmtree(tmpdir, ignore_errors=True)


# --- session state ---


@dataclass
class Session:
    session_id: str
    sink_name: str
    sink_module_id: str
    chrome: subprocess.Popen[bytes]
    cdp_port: int
    created_at: float
    max_duration_seconds: int
    recorder: subprocess.Popen[bytes] | None = None
    record_path: str | None = None
    mic_process: subprocess.Popen[bytes] | None = None
    capture_process: subprocess.Popen[bytes] | None = None
    ending: bool = False
    sandboxed: bool = False
    lock: threading.Lock = field(default_factory=threading.Lock)


class StartSessionRequest(BaseModel):
    session_id: str | None = None
    max_duration_seconds: int = 7200


class RecordRequest(BaseModel):
    out: str


class MicPlayRequest(BaseModel):
    # path is a workspace-relative audio file (any format ffmpeg decodes). It is
    # resolved through _safe_workspace_path, so it cannot escape the /workspace
    # mount -- same guard the recorder uses for its output path.
    path: str


@asynccontextmanager
async def _lifespan(_: FastAPI) -> AsyncIterator[None]:
    threading.Thread(target=_reaper, name="session-reaper", daemon=True).start()
    yield


app = FastAPI(title="meetingd", version="0.1.0", lifespan=_lifespan)

_sessions: dict[str, Session] = {}
_sessions_lock = threading.Lock()


def _safe_workspace_path(rel: str) -> str:
    """Resolve a workspace-relative path, rejecting traversal (including through
    a symlink inside the workspace) outside the workspace mount."""
    rel = rel.strip().lstrip("/")
    if not rel:
        raise ValueError("empty output path")
    workspace_root = os.path.realpath(WORKSPACE)
    full = os.path.realpath(os.path.join(workspace_root, rel))
    if full != workspace_root and not full.startswith(workspace_root + os.sep):
        raise ValueError("output path escapes the workspace")
    return full


def _virtual_mic_health() -> dict[str, object]:
    """The virtual-mic block attached to every /health body. Best-effort: a probe
    failure reports present=False rather than raising."""
    try:
        present = virtual_mic_present()
    except Exception:  # noqa: BLE001 -- report, never fail the whole probe
        present = False
    return {
        "present": present,
        "sink": MIC_SINK,
        "source": MIC_SOURCE,
        "required": MIC_REQUIRED,
    }


@app.get("/health")
def health() -> JSONResponse:
    chromium = _browser_binary()
    problems: list[str] = []
    if BROWSER_KIND not in SUPPORTED_BROWSERS:
        problems.append(f"unsupported browser {BROWSER_KIND!r}")
    elif chromium is None:
        problems.append(f"{BROWSER_KIND} not found")
    if not shutil.which("ffmpeg"):
        problems.append("ffmpeg not found")
    if not pulse_ready():
        problems.append("pulse server not ready")
    mic = _virtual_mic_health()
    # The virtual mic is the SPEAKING path; a missing one never breaks CAPTURE, so by
    # default it is only reported. Only a node explicitly required to speak
    # (MEETING_MIC_REQUIRED) treats its absence as unhealthy.
    if MIC_REQUIRED and not mic["present"]:
        problems.append(f"virtual mic not present (sink={MIC_SINK}, source={MIC_SOURCE})")
    if problems:
        return JSONResponse(
            status_code=503,
            content={"status": "unhealthy", "problems": problems, "virtual_mic": mic},
        )
    try:
        canary = run_canary()
    except Exception as exc:  # noqa: BLE001 -- any canary failure is unhealthy
        return JSONResponse(
            status_code=503,
            content={
                "status": "unhealthy",
                "problems": [f"canary error: {exc}"],
                "virtual_mic": mic,
            },
        )
    if not canary.ok:
        # 503 (5xx) so catalog.ProbeHealth classifies this as UNHEALTHY. A 4xx
        # would be read as healthy by that prober.
        return JSONResponse(
            status_code=503,
            content={
                "status": "unhealthy",
                "canary": canary.model_dump(),
                "virtual_mic": mic,
            },
        )
    return JSONResponse(
        status_code=200,
        content={
            "status": "healthy",
            "canary": canary.model_dump(),
            "virtual_mic": mic,
        },
    )


@app.post("/sessions")
def start_session(req: StartSessionRequest) -> JSONResponse:
    if BROWSER_KIND not in SUPPORTED_BROWSERS:
        return JSONResponse(status_code=400, content={"error": f"unsupported browser {BROWSER_KIND!r}"})
    chromium = _browser_binary()
    if chromium is None:
        return JSONResponse(status_code=503, content={"error": f"{BROWSER_KIND} not found"})
    if not pulse_ready():
        return JSONResponse(status_code=503, content={"error": "pulse server not ready"})

    with _sessions_lock:
        # One profile -> one meeting per node, baked in by the fixed CDP port
        # (mirrors the host one-meeting-at-a-time invariant).
        if _sessions:
            return JSONResponse(
                status_code=409,
                content={"error": "a meeting session is already active"},
            )
        sid = req.session_id or uuid.uuid4().hex[:12]
        sink = f"citadel_meeting_{sid}"
        module_id = _load_null_sink(sink)
        os.makedirs(PROFILE_DIR, exist_ok=True)
        env = dict(os.environ)
        env["DISPLAY"] = DISPLAY
        env["PULSE_SINK"] = sink
        # Chromium binds the loopback-internal CDP port; socat forwards the
        # published MEETING_CDP_PORT to it.
        args = build_chrome_args(MEETING_CDP_INTERNAL_PORT, PROFILE_DIR)
        try:
            chrome = subprocess.Popen(
                [chromium, *args],
                env=env,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        except OSError as exc:
            _unload_module(module_id)
            return JSONResponse(status_code=500, content={"error": f"launch chromium: {exc}"})
        _sessions[sid] = Session(
            session_id=sid,
            sink_name=sink,
            sink_module_id=module_id,
            chrome=chrome,
            cdp_port=MEETING_CDP_PORT,
            created_at=time.time(),
            max_duration_seconds=max(60, int(req.max_duration_seconds)),
        )
        session = _sessions[sid]
    # Fail closed: the session is only handed out once the renderer is verified
    # sandboxed. A sandbox that cannot start (blocked syscalls, no seccomp
    # profile) tears the session down instead of running unsandboxed.
    sandboxed = False
    if REQUIRE_SANDBOX:
        report = sandbox_check.wait_for_sandbox(
            chrome.pid, SANDBOX_VERIFY_TIMEOUT, alive=lambda: chrome.poll() is None
        )
        if not report.ok:
            with session.lock:
                session.ending = True
            _teardown(session)
            with _sessions_lock:
                if _sessions.get(sid) is session:
                    _sessions.pop(sid)
            return JSONResponse(
                status_code=500,
                content={"error": "sandbox_unverified", "reason": report.reason},
            )
        sandboxed = True
    session.sandboxed = sandboxed
    return JSONResponse(
        status_code=201,
        content={
            "session_id": sid,
            "cdp_port": MEETING_CDP_PORT,
            "sink": sink,
            "browser": BROWSER_KIND,
            "sandboxed": sandboxed,
        },
    )


def _get_session(session_id: str) -> Session | None:
    with _sessions_lock:
        return _sessions.get(session_id)


@app.get("/sessions/{session_id}")
def session_status(session_id: str) -> JSONResponse:
    s = _get_session(session_id)
    if s is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    return JSONResponse(
        content={
            "session_id": s.session_id,
            "cdp_port": s.cdp_port,
            "sink": s.sink_name,
            "browser": BROWSER_KIND,
            "sandboxed": s.sandboxed,
            "chrome_running": s.chrome.poll() is None,
            "recording": s.recorder is not None and s.recorder.poll() is None,
            "record_path": s.record_path,
            "age_seconds": round(time.time() - s.created_at, 1),
        }
    )


@app.post("/sessions/{session_id}/record")
def start_record(session_id: str, req: RecordRequest) -> JSONResponse:
    s = _get_session(session_id)
    if s is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    try:
        out_path = _safe_workspace_path(req.out)
    except ValueError as exc:
        return JSONResponse(status_code=400, content={"error": str(exc)})
    with s.lock:
        if s.recorder is not None and s.recorder.poll() is None:
            return JSONResponse(status_code=409, content={"error": "already recording"})
        os.makedirs(os.path.dirname(out_path), exist_ok=True)
        rec = subprocess.Popen(
            build_record_ffmpeg_args(f"{s.sink_name}.monitor", out_path),
            env=_pactl_env(),
        )
        s.recorder = rec
        s.record_path = out_path
    return JSONResponse(status_code=201, content={"recording": True, "path": out_path})


@app.post("/sessions/{session_id}/record/stop")
def stop_record(session_id: str) -> JSONResponse:
    s = _get_session(session_id)
    if s is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    with s.lock:
        if s.recorder is None:
            return JSONResponse(status_code=409, content={"error": "not recording"})
        rec = s.recorder
        if rec.poll() is None:
            # SIGINT (not SIGKILL) so ffmpeg writes the WAV trailer -> valid file,
            # same semantics as the host NullSinkRecorder.Stop.
            rec.send_signal(signal.SIGINT)
            try:
                rec.wait(timeout=10)
            except subprocess.TimeoutExpired:
                rec.kill()
        path = s.record_path
        s.recorder = None
    return JSONResponse(content={"recording": False, "path": path})


# --- listening path (room -> bot) --------------------------------------------


def _stop_capture_process(proc: subprocess.Popen[bytes]) -> None:
    """Stop a capture child after its caller atomically claimed ownership."""
    if proc.poll() is not None:
        return
    try:
        proc.terminate()
    except ProcessLookupError:
        pass
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            proc.kill()
        except ProcessLookupError:
            pass
        proc.wait()


def _claim_capture_process(
    session: Session, expected: subprocess.Popen[bytes] | None = None
) -> subprocess.Popen[bytes] | None:
    """Detach one capture child so disconnect and teardown cannot both stop it."""
    with session.lock:
        proc = session.capture_process
        if proc is None or (expected is not None and proc is not expected):
            return None
        session.capture_process = None
        return proc


def _capture_pcm_stream(session: Session, proc: subprocess.Popen[bytes]) -> Iterator[bytes]:
    """Yield PCM until disconnect/teardown and always reap the capture child."""
    try:
        assert proc.stdout is not None
        while True:
            chunk = proc.stdout.read(CAPTURE_CHUNK_BYTES)
            if not chunk:
                break
            yield chunk
    finally:
        owned = _claim_capture_process(session, proc)
        if owned is not None:
            _stop_capture_process(owned)


@app.get("/sessions/{session_id}/capture/pcm")
def capture_pcm(
    session_id: str,
    rate: int = CAPTURE_PCM_RATE,
    channels: int = CAPTURE_PCM_CHANNELS,
) -> Response:
    session = _get_session(session_id)
    if session is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    if not MIC_PCM_MIN_RATE <= rate <= MIC_PCM_MAX_RATE:
        return JSONResponse(
            status_code=400,
            content={"error": f"rate must be between {MIC_PCM_MIN_RATE} and {MIC_PCM_MAX_RATE} Hz"},
        )
    if not 1 <= channels <= MIC_PCM_MAX_CHANNELS:
        return JSONResponse(
            status_code=400,
            content={"error": f"channels must be between 1 and {MIC_PCM_MAX_CHANNELS}"},
        )
    # Reject stale/duplicate session requests before probing Pulse. Re-check under
    # the same lock below after the probe so teardown cannot race the spawn.
    with session.lock:
        if session.ending:
            return JSONResponse(status_code=409, content={"error": "session is ending"})
        if session.capture_process is not None and session.capture_process.poll() is None:
            return JSONResponse(status_code=409, content={"error": "already capturing"})
    if not pulse_ready():
        return JSONResponse(status_code=503, content={"error": "pulse server not ready"})
    with session.lock:
        if session.ending:
            return JSONResponse(status_code=409, content={"error": "session is ending"})
        if session.capture_process is not None and session.capture_process.poll() is None:
            return JSONResponse(status_code=409, content={"error": "already capturing"})
        try:
            proc = subprocess.Popen(
                build_pacat_capture_args(f"{session.sink_name}.monitor", rate, channels),
                env=_pactl_env(),
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
            )
        except OSError as exc:
            return JSONResponse(status_code=500, content={"error": f"start capture: {exc}"})
        session.capture_process = proc
    return StreamingResponse(
        _capture_pcm_stream(session, proc),
        media_type="application/octet-stream",
    )


# --- speaking path (bot -> room, aceteam#7079) ---------------------------------
#
# Two operations, one body shape each (cleaner than content-type switching):
#   POST /sessions/{id}/mic/play
#                         JSON {"path": "<workspace-relative audio file>"}
#                         Decodes a streamable audio file (for example WAV/MP3)
#                         through pipe-only ffmpeg and plays it into the virtual
#                         mic. 200 {"played": true, "source": "file", ...}.
#   POST /sessions/{id}/mic/play/pcm
#                         raw body = signed-16-bit little-endian PCM
#                         query: ?rate=<hz>&channels=<n> (default 24000/1)
#                         Streams the bytes straight into the virtual mic via pacat.
#                         200 {"played": true, "source": "pcm", "bytes": N}.
#
# The mic device is node-wide, so requests are serialized by _mic_lock and return
# 409 while a clip is already playing. The URL is nevertheless session-scoped: a
# stale meeting-A callback cannot speak into a later meeting B, and session teardown
# cancels the active child process. Playback is SYNCHRONOUS (the request returns
# when the clip finishes); POST /sessions/{id}/mic/stop can interrupt it.


def _mic_not_ready() -> JSONResponse | None:
    """Shared pre-flight for the speaking endpoints: pulse up and the virtual mic
    present. Returns a 503 response when not ready, else None."""
    if not pulse_ready():
        return JSONResponse(status_code=503, content={"error": "pulse server not ready"})
    if not virtual_mic_present():
        return JSONResponse(
            status_code=503,
            content={"error": f"virtual mic not present (sink={MIC_SINK}, source={MIC_SOURCE})"},
        )
    return None


@app.post("/sessions/{session_id}/mic/play")
def mic_play(session_id: str, req: MicPlayRequest) -> JSONResponse:
    session = _get_session(session_id)
    if session is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    not_ready = _mic_not_ready()
    if not_ready is not None:
        return not_ready
    try:
        src = _safe_workspace_path(req.path)
    except ValueError as exc:
        return JSONResponse(status_code=400, content={"error": str(exc)})
    if not os.path.isfile(src):
        return JSONResponse(status_code=404, content={"error": f"no such file: {req.path}"})
    if not _mic_lock.acquire(blocking=False):
        return JSONResponse(status_code=409, content={"error": "already speaking"})
    try:
        _play_file_into_mic(session, src)
    except MicMediaError as exc:
        return JSONResponse(status_code=400, content={"error": str(exc)})
    except MicPlaybackCancelled:
        return JSONResponse(status_code=409, content={"error": "meeting session ended"})
    except subprocess.TimeoutExpired:
        return JSONResponse(status_code=504, content={"error": "mic playback timed out"})
    except subprocess.CalledProcessError as exc:
        return JSONResponse(status_code=500, content={"error": f"mic playback failed: {exc}"})
    finally:
        _mic_lock.release()
    # Echo the caller's confined relative name, not an internal absolute mount path.
    return JSONResponse(content={"played": True, "source": "file", "path": req.path})


class MicBodyTooLarge(ValueError):
    pass


async def _read_pcm_body(request: Request, max_bytes: int) -> bytes:
    """Read a request incrementally and stop before an oversized body is retained."""
    body = bytearray()
    async for chunk in request.stream():
        if len(body) + len(chunk) > max_bytes:
            raise MicBodyTooLarge
        body.extend(chunk)
    return bytes(body)


def _mic_play_pcm_response(
    session: Session, pcm: bytes, rate: int, channels: int
) -> JSONResponse:
    not_ready = _mic_not_ready()
    if not_ready is not None:
        return not_ready
    if not _mic_lock.acquire(blocking=False):
        return JSONResponse(status_code=409, content={"error": "already speaking"})
    try:
        _play_pcm_into_mic(session, pcm, rate, channels)
    except MicPlaybackCancelled:
        return JSONResponse(status_code=409, content={"error": "meeting session ended"})
    except subprocess.TimeoutExpired:
        return JSONResponse(status_code=504, content={"error": "mic playback timed out"})
    except subprocess.CalledProcessError as exc:
        return JSONResponse(status_code=500, content={"error": f"mic playback failed: {exc}"})
    finally:
        _mic_lock.release()
    return JSONResponse(content={"played": True, "source": "pcm", "bytes": len(pcm)})


@app.post("/sessions/{session_id}/mic/play/pcm")
async def mic_play_pcm(
    session_id: str,
    request: Request,
    rate: int = MIC_PCM_RATE,
    channels: int = MIC_PCM_CHANNELS,
) -> JSONResponse:
    session = _get_session(session_id)
    if session is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    if not MIC_PCM_MIN_RATE <= rate <= MIC_PCM_MAX_RATE:
        return JSONResponse(
            status_code=400,
            content={
                "error": f"rate must be between {MIC_PCM_MIN_RATE} and {MIC_PCM_MAX_RATE} Hz"
            },
        )
    if not 1 <= channels <= MIC_PCM_MAX_CHANNELS:
        return JSONResponse(
            status_code=400,
            content={"error": f"channels must be between 1 and {MIC_PCM_MAX_CHANNELS}"},
        )
    max_duration_bytes = rate * channels * 2 * MIC_PLAY_TIMEOUT
    max_bytes = min(MIC_PCM_MAX_BYTES, max_duration_bytes)
    try:
        pcm = await _read_pcm_body(request, max_bytes)
    except MicBodyTooLarge:
        return JSONResponse(status_code=413, content={"error": "PCM body is too large"})
    if not pcm:
        return JSONResponse(status_code=400, content={"error": "empty PCM body"})
    frame_bytes = 2 * channels
    if len(pcm) % frame_bytes != 0:
        return JSONResponse(
            status_code=400,
            content={"error": f"PCM body must contain whole {frame_bytes}-byte frames"},
        )
    # Keep the async request reader responsive: the synchronous pacat process runs
    # in Starlette's worker pool, just like the other sync FastAPI handlers.
    return await run_in_threadpool(_mic_play_pcm_response, session, pcm, rate, channels)


@app.post("/sessions/{session_id}/mic/stop")
def mic_stop(session_id: str) -> JSONResponse:
    """Stop this session's active mic child without ending the session."""
    session = _get_session(session_id)
    if session is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    with session.lock:
        proc = session.mic_process
    stopped = proc is not None and proc.poll() is None
    if stopped:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
    with session.lock:
        if session.mic_process is proc:
            session.mic_process = None
    if stopped:
        # Process exit slightly precedes the playback request's finally block,
        # which owns `_mic_lock`. Synchronize with that release so the caller
        # can start its next short TTS immediately instead of racing a stale 409.
        idle = _mic_lock.acquire(timeout=5)
        if not idle:
            return JSONResponse(
                status_code=503,
                content={"error": "mic playback did not release after stop"},
            )
        _mic_lock.release()
    return JSONResponse(content={"stopped": stopped})


@app.delete("/sessions/{session_id}")
def end_session(session_id: str) -> JSONResponse:
    with _sessions_lock:
        s = _sessions.get(session_id)
    if s is None:
        return JSONResponse(status_code=404, content={"error": "no such session"})
    with s.lock:
        if s.ending:
            return JSONResponse(status_code=409, content={"error": "session is ending"})
        s.ending = True
    # Keep the ending session in the map until every child is stopped and its
    # Pulse sink is unloaded. Otherwise POST /sessions can admit meeting B while
    # meeting A's node-wide mic process is still being torn down.
    _teardown(s)
    with _sessions_lock:
        if _sessions.get(session_id) is s:
            _sessions.pop(session_id)
    return JSONResponse(content={"session_id": session_id, "ended": True})


def _teardown(s: Session) -> None:
    # Mark ending before touching the active child. _run_mic_process observes this
    # flag both before registration and after a non-zero exit, so no new decode or
    # playback stage can start while teardown is in progress. Do not hold s.lock
    # while waiting: the request thread clears the same mic_process field in its
    # finally block.
    with s.lock:
        s.ending = True
        mic_process = s.mic_process
    capture_process = _claim_capture_process(s)
    if capture_process is not None:
        _stop_capture_process(capture_process)
    if mic_process is not None and mic_process.poll() is None:
        mic_process.terminate()
        try:
            mic_process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            mic_process.kill()
            mic_process.wait()
    with s.lock:
        if s.mic_process is mic_process:
            s.mic_process = None

    with s.lock:
        if s.recorder is not None and s.recorder.poll() is None:
            s.recorder.send_signal(signal.SIGINT)
            try:
                s.recorder.wait(timeout=10)
            except subprocess.TimeoutExpired:
                s.recorder.kill()
        if s.chrome.poll() is None:
            s.chrome.terminate()
            try:
                s.chrome.wait(timeout=10)
            except subprocess.TimeoutExpired:
                s.chrome.kill()
    _unload_module(s.sink_module_id)


def _reaper() -> None:
    """Minimal session TTL: if citadel dies mid-meeting, chrome/ffmpeg keep
    running in the container; this sweep stops a session past its max duration so
    orphans consolidate into one bounded lifetime. Deliberately small -- richer
    orphan handling is a follow-up PR."""
    while True:
        time.sleep(30)
        now = time.time()
        expired: list[Session] = []
        with _sessions_lock:
            for sid, s in list(_sessions.items()):
                if now - s.created_at > s.max_duration_seconds:
                    with s.lock:
                        if not s.ending:
                            s.ending = True
                            expired.append(s)
        for s in expired:
            _teardown(s)
            with _sessions_lock:
                if _sessions.get(s.session_id) is s:
                    _sessions.pop(s.session_id)


def sandbox_selfcheck() -> int:
    """Launch the selected browser headless exactly as a session would (same
    build_chrome_args, so no --no-sandbox) and exit 0 only if the renderer is
    verified sandboxed. Run inside the container under the run contract's pinned
    seccomp profile:

        docker run --rm --user 10001:10001 --cap-drop ALL \\
          --security-opt no-new-privileges --security-opt seccomp=<profile> \\
          --read-only --tmpfs /tmp --tmpfs /home/bot --tmpfs /profile \\
          --entrypoint python3 <image> /app/meetingd.py --sandbox-selfcheck

    It never stands in for the per-session check in start_session; it exists so
    an image build can prove the sandbox works before the sandbox label is set.
    """
    import json

    binary = _browser_binary()
    if binary is None:
        print(json.dumps({"ok": False, "reason": f"{BROWSER_KIND} not found"}))
        return 1
    global REQUIRE_SANDBOX
    REQUIRE_SANDBOX = True  # the self-check always tests the sandboxed launch
    profile = tempfile.mkdtemp(prefix="sandbox-selfcheck-")
    proc = subprocess.Popen(
        [binary, "--headless=new", *build_chrome_args(MEETING_CDP_INTERNAL_PORT, profile), "about:blank"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    try:
        report = sandbox_check.wait_for_sandbox(
            proc.pid, SANDBOX_VERIFY_TIMEOUT, alive=lambda: proc.poll() is None
        )
    finally:
        proc.kill()
        proc.wait()
        shutil.rmtree(profile, ignore_errors=True)
    print(json.dumps({"ok": report.ok, "reason": report.reason, "renderers": report.renderers}))
    return 0 if report.ok else 1


if __name__ == "__main__":
    import sys

    if "--sandbox-selfcheck" in sys.argv[1:]:
        sys.exit(sandbox_selfcheck())
    print("usage: meetingd.py --sandbox-selfcheck (the service itself runs under uvicorn)", file=sys.stderr)
    sys.exit(2)
