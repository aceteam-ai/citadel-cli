# Whisper sidecar dependency attestation

The runtime image installs `requirements.txt` with `pip --require-hashes`.
That lock resolves 107 packages for CPython 3.12 on Linux x86-64. Torch and
Torchaudio are matching 2.11.0 CPU wheels referenced by their exact official
PyTorch URLs and SHA-256 digests. No model weights are part of the image.

The lock also pins PyAV 18.1.0. PyAV 19.0.0 removed the
`metadata_encoding` and `metadata_errors` arguments to `av.open`, while the
released faster-whisper 1.2.1 decoder still passes `metadata_errors`. The
upstream adaptation was merged on 2026-09-30 but is not part of 1.2.1, so an
unbounded `av>=11` resolution currently makes every transcription fail before
model inference. The image build runs `decode_smoke.py` against a WAV generated
with Python's standard library, exercising the installed decoder without model
weights, credentials, or private audio. Revisit the pin after a faster-whisper
release containing the merged adaptation is selected.

Pyannote's file-path input delegates audio decoding to TorchCodec. The locked
CPU TorchCodec wheel cannot load its native image library in this container,
so speaker diarization passes pyannote its documented in-memory input instead:
a mono `(channel, time)` float32 Torch tensor and a 16 kHz sample rate. The
tensor is produced from the same locked faster-whisper/PyAV decoder boundary
covered by the image-build smoke. This avoids a second decoder stack without
weakening the fail-soft speaker fallback.

Primary references:

- <https://github.com/PyAV-Org/PyAV/releases/tag/v19.0.0>
- <https://github.com/SYSTRAN/faster-whisper/pull/1495>

The HTTP sidecar remains published on host loopback by default and has no
independent bearer-auth lifecycle. Gated model access is authenticated with a
Hugging Face read token. Adding inbound HTTP auth requires a separate design
for shared-secret generation, storage, rotation, and worker injection; this
change does not pretend that model authentication supplies transport auth.
Pyannote's optional anonymous telemetry is disabled in the application,
container, and compose environment unless an operator explicitly opts in.

Regenerate the lock from `requirements.in` with the command in the generated
header, then run:

```sh
pip-audit -r requirements.txt --no-deps --disable-pip \
  --ignore-vuln GHSA-rrmf-rvhw-rf47 \
  --ignore-vuln GHSA-h35f-9h28-mq5c \
  --ignore-vuln GHSA-rr9w-vmjp-9cg9
```

The first two exceptions are narrow and currently unavoidable with the newest
matching CPU Torch/Torchaudio ABI published for Python 3.12. The Pillow exception
is temporary because no patched release exists:

- `GHSA-rrmf-rvhw-rf47` is a low-severity `torch.jit.script` memory-corruption
  issue fixed in Torch 2.13. This sidecar never imports or calls TorchScript.
  Torch 2.11 fixes the higher-severity `GHSA-vgrw-7cvw-pwgx` that affected the
  stale implementation's 2.8.0 pin.
- `GHSA-h35f-9h28-mq5c` affects Setuptools only while creating source
  distributions on macOS filesystems. Setuptools is present because Torch
  requires a version below 82. The Linux runtime never builds or publishes an
  sdist.
- `GHSA-rr9w-vmjp-9cg9` is a medium-severity crash in Pillow ImageMath integer
  division and modulo, affecting versions through 13.0.0. This sidecar transcribes
  audio and never imports Pillow or ImageMath; Pillow is present as a matplotlib
  dependency. When a fixed Pillow is released, pin it and remove this exception
  in the same change (#2731).

Pip Audit reports direct URL requirements as unversioned skips, so reviewers
must also verify the two wheel URLs and hashes in both input and lock. CI pins
those exact attestations and rejects a return to Torch 2.8.
