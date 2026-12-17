# Brisvox voice-agent call engine as a Citadel catalog module

Status: **UNACCEPTED DESIGN, PARTIAL DELIVERABLE** for #1994, related to #1216,
#1376 and epic #1214. Upstream source inspected 2026-12-09 at Brisvox
[`8d1b4687b2d33474865fd8af74acc9b278885fa3`][src] (release 0.1.4, CHANGELOG
dated 2026-11-17). Citadel baseline `98d40477`. No runtime, compose, port,
catalog or image change is part of this document.

What is **not** done, so this is not a completed feasibility result:

- No measurement was run for this document. The only measured numbers are the
  maintainer's spike quoted from #1994 (section 2), which used upstream's own
  local stack, a WebSocket caller and a stock voice. They do not show that the
  phone targets (first audio under 1 s, real-time factor under 0.8, gaps under
  400 ms, barge-in under 200 ms) are met on a carrier call.
- No CPU-only measurement exists beyond the spike's note that Kokoro on a
  loaded CPU host returned no reply audio.
- The phone-audio STT comparison (sherpa-onnx against a hosted transcription
  model on 8 kHz mu-law), the cloned-voice real-time factor and the
  bridge-to-node hop latency are **NOT RUN** (section 14).

Build requires owner approval of this design. No implementation child issues
are filed by it.

## 1. Recommendation

1. **Package Brisvox as a citadel-services catalog module**, rebuilt from the
   pinned source into AceTeam GHCR and pinned by digest, not as an embedded
   node service. It is an optional, separately versioned engine with its own
   supply chain, which is what catalog modules are for.
2. **Phone calls, first phase: Brisvox is only the voice pipeline** (VAD,
   turn-taking, STT, LLM, TTS) behind the existing AceTeam carrier bridge. The
   bridge keeps the carrier connection, outbound approval, recording consent,
   the AI disclosure, field captures and the per-call voice-grant check. Audio
   reaches the node over the mesh through a Citadel-owned, authenticated route.
   No new public node listener.
3. **Later phase: evaluate Brisvox as the full call engine.** Even then the
   carrier's `wss://` terminates at an AceTeam public edge, not on the node
   (section 5.2).
4. **Tools never get a standing credential inside Brisvox.** Tool calls go over
   Brisvox's agent link to a node-local Citadel broker that holds a call-scoped
   key per session (section 8).
5. **Keep the existing discrete STT/LLM/TTS handlers and the hosted realtime
   path unchanged.** Brisvox is a cascade orchestrator. It is the near-term
   phone path; the full-duplex candidates in #1216 and #1376 stay comparison
   candidates (section 11).

Three source findings change the work from "deploy the image":

- **Our `kokoro-service` sidecar cannot feed Brisvox's `kokoro` preset.** The
  preset requests `response_format: "pcm"` with `stream: true` and expects
  chunked raw 24 kHz PCM16. Our sidecar synthesizes a whole utterance, encodes
  it to opus, mp3 or wav, and rejects any other format with a 400. The spike
  used upstream's Kokoro-FastAPI server, not ours (section 4.2).
- **Brisvox has no per-session LLM model or TTS voice.** Providers are built
  once per process from one agent file; a session token's `agent` claim is
  metadata only. A per-agent brain or cloned voice means one engine profile per
  (brain, voice) pair, or an upstream change (section 6). The prompt, tools and
  greeting, by contrast, are per call through the agent link.
- **Brisvox's MCP client uses one static bearer per server, shared by every
  call.** It cannot carry a call-scoped key. The agent link (one WebSocket per
  call, from the engine to an agent server) can, so a Citadel-owned agent
  server is the tool and prompt seam (sections 8 and 9).

## 2. Evidence tiers

| Tier | Source | How to read it |
| --- | --- | --- |
| Maintainer spike | #1994 body, 2026-11-29, upstream local compose on a 24 GB RTX 3090 lab node | Measured, not reproduced here. WebSocket caller, Kokoro and Ollama (qwen2.5:1.5b) on GPU, sherpa-onnx on CPU, stock voice |
| Upstream claims | Brisvox docs and `bench/results` at the pinned commit | Self-reported by a single maintainer, about seven weeks old at inspection |
| Source reading | Brisvox source and docs; citadel-services `kokoro` and `voice-clone` at [`1530fdfa`][svc]; this repo | Verified by reading, not by running |
| NOT RUN | Everything in section 14 | No numbers exist |

Spike results, quoted from #1994:

| Measure | Result |
| --- | --- |
| One call, end of caller speech to first reply audio | median 0.30 s, max 0.36 s; engine-reported about 0.26 s (end of turn 0.14 s, first LLM token 0.03 s, first TTS bytes 0.10 s) |
| Four concurrent calls | 16 of 16 turns succeeded; median 0.34 s, p90 0.44 s, max 0.49 s; a fifth call refused cleanly at the configured cap |
| Barge-in | both interruptions registered; playback stopped mid-sentence |
| Resources | engine container about 290 MB RAM; VRAM about 2.3 GB (Ollama, 1.5B model) plus about 1 GB (Kokoro) |
| CPU-only stack, heavily loaded host | Kokoro slower than real time; no reply audio came back |

What the spike does not cover: a carrier leg, 8 kHz mu-law input, a cloned
voice, our own TTS sidecars, a hosted or larger LLM, and the bridge-to-node hop.

## 3. Upstream shape at the pinned commit

| Area | Finding | Source |
| --- | --- | --- |
| Licence | MIT or Apache-2.0 per crate; `deny.toml` allows only permissive licences, denies unknown registries and git sources, and ignores four RustSec advisories (RUSTSEC-2026-0374, -0387, -0441, -0543) | [Cargo.toml][cargo], `deny.toml` |
| Image | `ghcr.io/bilal07karadeniz/brisvox-server`, amd64 and arm64; the local stack pins `v0.1.4@sha256:88cd4751...` | [local compose][local-compose] |
| Base images | `rust:1.99.0-slim-trixie`, `python:3.12-slim-trixie`, `debian:trixie-slim`, by tag only | [Dockerfile][dockerfile] |
| glibc | Source says glibc 2.38 or newer and GCC 13 libstdc++ (bookworm fails to link). The issue says 2.39; confirm on the built image | [Dockerfile][dockerfile] |
| Release features | Reported as `all-providers,call-control,smart-turn-ort,mcp,webrtc` for the release image, no `sip`; the Dockerfile default omits `webrtc`. Confirm against the release workflow | `.github/workflows/release.yml` (to verify) |
| Build-time models | Smart Turn v3.2 CPU ONNX from a mutable `main` ref, guarded by sha256 `2bb02631...`; Silero VAD v6.2.3 compiled in. The ONNX Runtime binaries fetched by the `ort` crate had no URL or checksum in what was read | `scripts/models/fetch_models.py` |
| Runtime downloads | None found | |

### 3.1 Listeners

From upstream [OPERATIONS][ops] and [SECURITY][sec]:

| Listener | Default | Off-loopback auth |
| --- | --- | --- |
| Generic WebSocket `BRISVOX_WS_ADDR` | `127.0.0.1:8080` when no other listener is set, otherwise off | `BRISVOX_SESSION_SECRET` (signed tokens) or `BRISVOX_WS_TOKEN` |
| Health `BRISVOX_HEALTH_ADDR` (`/healthz`, `/readyz`, `/metrics`, `/admin/reload`) | **`0.0.0.0:8081`** | Probes: none. `/metrics`: 404 off loopback unless `BRISVOX_METRICS_TOKEN` is set. `/admin/reload`: `BRISVOX_ADMIN_TOKEN`, else loopback only |
| Twilio `BRISVOX_TWILIO_ADDR` | off | `X-Twilio-Signature` (HMAC-SHA1 over the public URL); optional per-call single-use URLs via `BRISVOX_TWILIO_STREAM_SECRET` |
| Telnyx, RTVI, WebRTC, SIP, callback | off | Static tokens or session secret; SIP needs a source allowlist or digest credentials |

**No listener terminates TLS**, except SIPS on `BRISVOX_SIP_TLS_ADDR`, which
the release image does not build. `BRISVOX_INSECURE_LISTENERS=1` lets
unauthenticated listeners start and serves `/metrics` without a token.

### 3.2 Session tokens

`v1.<base64url(payload)>.<base64url(HMAC-SHA256(secret, payload))>`. Claims:
`aud` (`brisvox-ws`, `brisvox-rtvi` or `brisvox-webrtc`), integer `exp` (at
most 24 h ahead), optional `nbf`, `sid` (single use), optional `agent`, `max_s`
and `meta`. The secret is at least 32 bytes; `BRISVOX_SESSION_SECRET_PREV`
allows rotation. Rust, Python and TypeScript minters share golden vectors, so
**AceTeam can mint them**.

Two limits matter for us ([SECURITY][sec], "Session tokens"):

- Single use is an **in-memory, per-process** set. A restart, or a second
  instance, accepts an unexpired spent token once more. Upstream advises TTLs
  of 30 to 120 s.
- `max_s` is enforced only on the WebRTC signaling port. The standalone
  WebSocket listener reports it and does not enforce it.

## 4. Placement and fit on the node (question 1)

### 4.1 Catalog module, not node service

A citadel-services module with one engine container, built from the pinned
source by AceTeam CI into GHCR and pinned by per-platform digest. The module
owns its exact containers and a private compose network. Nothing in it is
published off-host:

- The engine's WebSocket listener binds the container network only. The host
  publish, if any, is loopback and its port comes from `services/ports.go`
  under the collision test, not a hard-coded upstream 8080.
- `BRISVOX_HEALTH_ADDR` must be set explicitly to a non-published address,
  because the upstream default is `0.0.0.0:8081`. Citadel probes `/readyz`
  over loopback. `/metrics` stays off the mesh: either loopback only, or
  `BRISVOX_METRICS_TOKEN` with the token held by Citadel.
- `BRISVOX_INSECURE_LISTENERS` is never set. A module test should refuse a
  compose file that sets it.
- No Twilio, Telnyx, SIP, RTVI or WebRTC listener in the first phase.

**Container networking is an open choice.** The engine must reach the node
gateway (LLM), the TTS sidecar and the Citadel agent server, which listen on
host loopback, and a container on a private compose network cannot reach host
loopback. Options:

1. **Per-module forwarder:** Citadel serves loopback-equivalent endpoints for
   exactly those three targets on the module network's gateway address, and
   admits only the module's container. Most contained; new Citadel code.
2. **Shared network:** put the TTS sidecar and STT in the module's network and
   reach them by service name; only the gateway and agent server need the
   forwarder. Note the gateway would see a bridge source address, not
   loopback, so its `/v1` gate would not admit the engine without a
   credential.
3. **Host network:** simplest, but every Brisvox default bind becomes a real
   host bind, including the `0.0.0.0:8081` health listener, and the engine can
   reach every loopback service on the node. Not recommended.

Recommendation: option 1, decided in the build design with the port and
admission details.

### 4.2 TTS

Brisvox's `openai_speech` provider posts to `{base_url}/audio/speech`. With the
`kokoro` preset it sends
`{"model":"kokoro","input":...,"voice":...,"response_format":"pcm","stream":true}`
and expects headerless PCM16 mono at 24 kHz in chunks
([openai-speech][tts-doc]). Upstream verified this against
[Kokoro-FastAPI][kokoro-fastapi], which its local stack runs
(`ghcr.io/remsky/kokoro-fastapi-cpu:v0.9.0`, digest-pinned).

Our sidecar does not match, from source ([kokoro `server.py`][kokoro-src]):

- `POST /v1/audio/speech` synthesizes the whole input, encodes it, and returns
  one response body. There is no streaming route.
- Formats are `opus`, `mp3` and `wav`; anything else is `400 unsupported
  format`. There is no `pcm`.
- Responses go through a content-addressed cache, which is right for batch
  synthesis and irrelevant for live turns.

The voice-clone module ([`server.py`][voice-clone-src]) has the same shape:
wav, mp3 or opus after full synthesis. Upstream documents its `chatterbox`
preset as WAV, not streamed.

Options, in order of preference:

1. **Add a streaming `pcm` path to our `kokoro-service`** (chunked raw PCM16
   at 24 kHz, no cache, honours client disconnect), in citadel-services. One
   TTS sidecar per node keeps one licence and one model cache.
2. Run a pinned Kokoro-FastAPI container inside the Brisvox module. Faster to
   reach, but a second Kokoro server on the same GPU and a second supply
   chain.

Whichever is chosen, measure first audio and real-time factor on the target
GPU and on CPU before committing (section 14). Streaming for the cloned voice
is the same dependency as citadel-services#41.

### 4.3 STT

Our transcription sidecar is batch only (faster-whisper over a finished file),
so Brisvox needs a streaming STT. Two candidates:

- **sherpa-onnx streaming on CPU**, as upstream ships it. The documented
  English model is `sherpa-onnx-streaming-zipformer-en-2023-06-26`, run at
  16 kHz; the adapter resamples 8 kHz phone audio up. End of turn is decided
  by Brisvox's VAD and Smart Turn, not by the STT. The upstream Python server
  binds all interfaces with no auth, so it must sit on the module's private
  network with no host publish. ([sherpa-onnx][stt-doc])
- **A hosted streaming transcription model** through `openai_realtime_stt`,
  which supports OpenAI and self-hosted dialects. Upstream marks this provider
  "not yet verified against a real server".

Which one is primary is a measurement decision (section 10).

### 4.4 LLM

`openai_compatible` with a `base_url` and `model`. Two sources per the owner's
input:

- A local engine (Ollama or vLLM) through the node gateway's
  `/v1/chat/completions`, which resolves the model to the local engine and can
  swap one in. The gateway admits a loopback caller without credentials, but
  the engine runs in a container, so it arrives through the forwarder in
  section 4.1 and must be admitted there, not by source address.
- A hosted model through the AceTeam gateway. That needs an API key in the
  engine's environment (`api_key_env`). The key must be scoped to inference
  for that org only, never a device token or a broad key.

### 4.5 CPU-only nodes

The engine itself is light (upstream: about 0.24% of a core per call for VAD,
about 0.7% for Smart Turn while talking, 512 KB per session). The models are
the limit. The spike showed Kokoro on a loaded CPU missing real time entirely.
Proposed rule:

- A CPU-only node may serve calls only if it has a measured TTS real-time
  factor under 0.8 on dedicated cores, a streaming STT that keeps up, and an
  LLM source that meets the first-token budget (usually hosted).
- Otherwise the module does not advertise call capacity, and calls route to a
  GPU node or stay on the hosted realtime path. A silently slow call is worse
  than a refusal.
- Smart Turn's int8 model gives different end-of-turn verdicts on CPUs without
  VNNI (upstream RISKS R19, section 13). A CPU-only node's CPU features must be
  in the acceptance record.

## 5. Phone calls: the seam (owner input, questions (b) and (e))

The owner's choice was "1 then 2": first Brisvox as the voice pipeline behind
the existing AceTeam carrier bridge, later evaluate it as the full call engine.
The two option lists number these differently, so this document names them by
description only.

### 5.1 First phase: voice pipeline behind the bridge

```
carrier ==wss==> AceTeam bridge --(mesh, verified peer + per-call token)--> Citadel route --(module network ws)--> Brisvox WS listener
                    |                                                            |
                    +-- approvals, consent, disclosure, captures, voice grant    +-- tool calls -> Citadel broker (section 8)
```

- **Who terminates the carrier's `wss://`:** the AceTeam bridge, as today.
- **Transport to the node:** Brisvox's generic WebSocket protocol, not its
  Twilio listener. One connection is one call; binary frames carry audio,
  text frames carry JSON control. The `start` message accepts
  `encoding: "mulaw"` at 8000 Hz, so the bridge can pass carrier audio through
  without transcoding, and the engine resamples TTS output to the call rate
  ([WEBSOCKET_PROTOCOL][ws-doc]). The token goes in the `Authorization`
  header, never the `?token=` query form, so it stays out of access logs.
- **Mesh origin is not an identity.** Repo rule: a mesh source address is not
  a credential. The node-side route must verify the caller. Two options:
  1. Register the route on the status server's mTLS control listener behind
     `requireCoordinator`. That needs the fabric CA bundle on the node, and
     the coordinator client-certificate flow is not active fleet-wide. Verify
     before relying on it.
  2. A gateway route that verifies the peer through WhoIs (stable device and
     owner id) the way `v1AuthMiddleware` does, plus the token below.

  WhoIs identifies the mesh peer that connected, which may be a relay rather
  than the bridge itself. The per-call token is what binds the connection to
  one call.
- **Per call:** the backend mints a Brisvox session token
  (`aud: brisvox-ws`, `sid` = random per call, TTL 30 to 120 s, `agent` = the
  engine profile, `max_s` = the call cap) and sends it with the connection.
  The HMAC secret is shared between the backend and the module only; it is
  delivered sealed, never in a compose file or agent file.
- **The Citadel route enforces what Brisvox does not:** the call duration cap
  (`max_s` is unenforced on this listener), a durable single-use record of
  `sid` across engine restarts, per-org admission, frame and message size
  bounds, and an idle timeout.
- **Reachability is not automatic.** Embedded tsnet does not forward mesh
  traffic to a host-bound port. The module's loopback port is not reachable
  over the mesh until Citadel serves a route on a listener it opened with
  `ListenVPN`. The gateway's `proxyWebSocket` is a byte tunnel, so it is not
  the place for the checks above.
- **Latency budget.** The bridge-to-node hop is backend to node, which may be
  relayed rather than direct. It sits inside both the first-audio and the gap
  budgets and is unmeasured.

The owner's note that "headscale already does isolation, and we have citadel
TLS already" holds for confidentiality of the hop (WireGuard). It does not
authenticate the caller on its own, and the Citadel TLS listener is
conditional, as above.

### 5.2 Later phase: Brisvox as the full call engine

The carrier (Twilio) is not on the mesh, so it still needs a public `wss://`.
That entry stays at an AceTeam public edge (the bridge, or the ingress and
relay work in #1099), never a port opened on the node. Consequences:

- Twilio signs a request over the **public URL** it dialled. A request
  forwarded over the mesh no longer matches that URL, so Brisvox's own Twilio
  listener cannot verify it. The edge verifies the signature and forwards over
  the generic WebSocket protocol with a session token, so even this phase
  likely does not use Brisvox's Twilio listener. If it does, the edge must
  preserve the exact public URL and headers, which is fragile.
- What moves into Brisvox in this phase is call control (DTMF in, `end_call`,
  voicemail detection) and turn logic. Twilio cannot send DTMF over a media
  stream, and hang-up goes through the carrier REST API, which needs carrier
  credentials. Carrier credentials stay in AceTeam; hang-up and DTMF out
  remain bridge actions requested by the engine.
- Approvals, consent, disclosure and the voice grant stay in AceTeam in both
  phases.

### 5.3 Browser calls

WebRTC needs HTTPS signaling (the DTLS fingerprint travels in the SDP) and a
reachable UDP path; the server is ICE-lite. A browser outside the mesh cannot
reach a node's UDP without TURN or a relay. Proposal: browser calls keep using
AceTeam's existing authorized media boundary and reach the node over the same
generic WebSocket leg as phone calls. Brisvox's WebRTC listener stays off. Do
not swap the DTLS fingerprint to work around missing HTTPS.

## 6. Per-agent brain and voice (owner input, question (a))

Each agent picks a brain (hosted via the AceTeam gateway, or a local node
model) and a voice (a consented clone, or the default). Brisvox builds its
providers once per process from `BRISVOX_AGENT_FILE`; the token's `agent` claim
does not select an agent file ([CONFIG][config]). Hot reload applies to new
calls, but globally. The system prompt, initial context, greeting and tools
are per call through the agent link's `session.accept` ([AGENT_PROTOCOL][agent-doc]),
so only the LLM provider and model and the TTS voice are per process.

Options:

1. **One engine profile per distinct (brain, voice) pair**, rendered by
   Citadel from AceTeam-supplied agent settings, each a separate container or
   process with its own small session cap. Agents that share a brain and voice
   share a profile and differ only by what the agent link sends. Works with
   upstream as is. Cost: about 290 MB of RAM per profile in the spike, and a
   profile start before the first call that needs a new pair.
2. A Citadel loopback shim as the LLM and TTS `base_url`, routing per session.
   Only possible if Brisvox passes a session identifier on provider requests;
   to verify in source before considering it.
3. An upstream change for per-session provider selection. Best long-term, not
   in our control.

Recommendation: option 1 for the first phase, with an upstream feature request
for option 3.

### 6.1 Voice grant

The per-call check that the speaker allowed this agent to use their cloned
voice stays in AceTeam: the bridge checks it before it mints the session token,
and the token's `agent` names a profile whose voice was approved. Nothing in a
Brisvox config file decides it. The voice-clone module's own enrollment consent
record is a prerequisite, not the per-call grant. A revoked grant must stop new
calls immediately; for a call in progress, the owner must decide whether
revocation ends it.

### 6.2 Default voice

Agents without a clone get the Chatterbox stock voice from the node's
voice-clone module once it streams PCM (citadel-services#41). Until then, they
use the current hosted voice, and the first phase runs on the hosted realtime
path for them. Kokoro stock voices are the fallback if Chatterbox streaming
misses the budget.

## 7. Exposure summary (question 2 and (e))

| Phase | Carrier `wss://` terminated by | Node exposure |
| --- | --- | --- |
| First (pipeline) | AceTeam bridge | Citadel-owned mesh route, verified peer plus per-call token; engine on loopback |
| Later (full engine) | AceTeam public edge (bridge or relay, #1099) | Same; no public node listener |
| Browser | AceTeam media boundary | Same generic WebSocket leg |

Rules in every phase: no plaintext listener off loopback, no
`BRISVOX_INSECURE_LISTENERS`, `/metrics` never on the mesh, session tokens
minted by AceTeam and verified on the node.

## 8. Tool authority (question 3 and (c))

Brisvox offers three tool paths ([TOOLS][tools]): in-process Rust, an agent
link (SDK over WebSocket, `BRISVOX_AGENT_URL`), and MCP with a static
`bearer_env` per server, connected at startup and shared by all calls.

The MCP path cannot carry a call-scoped key, so it is not used. Proposal:

- Brisvox's agent link (`BRISVOX_AGENT_URL`) points at a **Citadel agent
  server**, reached through the forwarder in section 4.1. The engine opens one
  WebSocket per call and sends `session.start` with the session id and agent;
  the agent server answers `session.accept` with that call's prompt, greeting
  and tool declarations (at most 64, each `read_only` or `side_effect`, with
  an optional `confirm`). `BRISVOX_AGENT_TOKEN` authenticates the engine to
  the agent server; it is static, so it proves "this module", not "this call".
- The agent server maps the session to the call-scoped AceTeam key that the
  bridge delivered with the call, resolves each `tool.call` against the
  allowlist for that agent and call phase, and forwards to AceTeam. The key
  expires with the call. The model never sees a URL, credential or path.
- To verify: that `session.start.session_id` is the signed token `sid` (the
  token's claims reach the call's metadata, per [SECURITY][sec]). If it is
  not, the mapping needs another signed value, such as a `meta` claim.
- Brisvox's idempotency key is FNV-1a 64-bit over (session, turn epoch, call
  id), unique per process only. The broker derives its own durable key from
  the AceTeam call id plus Brisvox's key, so a retried side effect after an
  engine restart is still deduplicated.
- Brisvox holds side-effect calls from speculative turns until the turn
  commits. Its confirmation gate (`confirm_tools`, 120 s TTL, epoch-bound)
  is a conversational check only. A caller saying "yes" is not human approval:
  tools that need approval under AceTeam policy stay held in AceTeam and are
  answered by an authorized human out of band.

What a caller can reach: the call tools (capture a field, transfer, hang up
through the bridge) and the agent's attached flows on the allowlist. What a
caller cannot reach: node shell, files, desktop, co-browse, other agents'
tools, device or org credentials, or any tool not on the call's allowlist.
Tool results are untrusted input to the model.

### 8.1 Privacy and secrets

- Brisvox records nothing unless `BRISVOX_RECORDING_DIR` is set. Leave it
  unset. Recording, its consent and its retention stay in AceTeam, as today.
- Brisvox logs carry no transcript text or audio by default; the PII log scrub
  is off by default and should be turned on. Caller identity stays off
  (`caller_identity`), so phone numbers never reach the node.
- Secrets (session HMAC secret, LLM key, metrics token) are delivered sealed
  and never written into agent files or compose files.

## 9. Call phases (question (d))

Brisvox has a flows library (per-node state machine, per-node prompts and
tools, context reset or summary on entry), but it is a Rust API only; no agent
file keys configure it. AceTeam already has Call Flows graphs designed to run
on the realtime bridges behind a transport seam.

Recommendation: **the phase state machine stays in AceTeam.** Brisvox is the
voice pipeline that receives the current phase's prompt and tool allowlist.
The agent link supports this: `context.update` replaces the system prompt
and appends messages, and `tools.set` narrows the offered tools, both applied
at the next safe point before a response starts. The Citadel agent server
relays phase changes from AceTeam as those two commands. What is not
established is the latency of a phase change and how it interacts with a
response already speaking; measure it with the other call tests.

## 10. Phone-audio STT selection (question (f), owner input)

Plan, by measurement on identical audio:

- **Audio:** synthetic or loopback calls through the real carrier path, at
  8 kHz mu-law, with scripted utterances, pauses, backchannels and short final
  turns. Real recorded calls are used only with the owner's explicit approval.
- **Candidates:** sherpa-onnx streaming zipformer on the node (CPU), and a
  current hosted streaming transcription model through `openai_realtime_stt`.
  The incumbent hosted transcription is the baseline.
- **Measure:** word error rate, end-of-turn detection (missed final turns,
  premature cut-offs) with Brisvox's VAD and Smart Turn in the loop, and time
  from end of speech to final transcript.
- **Pick** the better on WER and end-of-turn reliability; keep the other as
  fallback.
- **Risk:** the English zipformer is a 16 kHz model, and upsampled telephone
  audio is out of its training distribution. If it misses, the fallback is the
  hosted model, not a node-side batch transcriber.

## 11. Relation to #1216 and #1376 (question 5)

PersonaPlex (#1216) is a unified speech-to-speech model, and Speakrail (#1376)
is a learned-microturn cascade with its own TTS. Brisvox is an orchestrator
that calls the providers we already run, which is why it fits this
fabric and its tool authority well.

- **Primary near-term phone path:** Brisvox in the first-phase shape above.
- Brisvox has a speech-to-speech mode for hosted realtime providers
  (`docs/S2S.md`). Whether it could front a local PersonaPlex is not
  established: PersonaPlex speaks its own WebSocket protocol, not an OpenAI
  realtime dialect. Treat that as an adapter question for #1216, not a promise.
- Keep #1216 and #1376 as comparison candidates, measured on the same audio.

## 12. Lifecycle (question 4)

- **Admission:** `BRISVOX_MAX_SESSIONS` defaults to 256 per core, which is
  the engine's limit, not the models'. Set it from measured model capacity
  (TTS slots, LLM concurrency, STT streams) per profile, and have the Citadel
  route refuse before the engine does, with a reason the bridge can act on
  (fall back to the hosted path).
- **GPU while calls are live:** a live call must not have its TTS or LLM
  evicted by a model swap or preemption. The reservation primitive (#832) is
  keyed by job id; calls need a session-scoped hold that is taken at admission
  and released when the call ends, with drain rather than cancellation. Pinning
  the call's TTS and LLM services is the simple first step.
- **Health:** Citadel reads `/readyz` over loopback and reports module health
  and live call count in the heartbeat. Counts only, no call content.
- **Update:** a new upstream release is a reviewed source pin bump and rebuilt
  digest. Upgrade only when no call is live, since a restart drops calls and
  clears the in-memory single-use set.

## 13. Supply chain (question 6)

- Rebuild from the pinned source in AceTeam CI; pin base images by digest
  (upstream pins tags only); publish per-platform digests with provenance and
  an SBOM.
- Run `cargo deny` in our build, keep upstream's permissive-only policy, and
  review each of the four ignored advisories (one covers the DTLS path, which
  the first phase does not enable).
- Pin and checksum every model: Smart Turn (from a mutable `main` ref, sha256
  guarded upstream), Silero VAD (compiled in), the sherpa-onnx model files,
  and the ONNX Runtime binaries `ort` fetches, whose source and checksum were
  not found and must be pinned.
- **Smart Turn int8 platform dependence** (upstream RISKS R19): "The int8
  Smart Turn model answers differently per OS and CPU instruction set (up to
  0.66 off with flipped verdicts on an AVX2-only CPU without VNNI, emulated;
  0.007 and 0.096 on 2 of 12 cases on Linux with VNNI), so end-of-turn
  decisions on hosts that differ from the reference machine may differ". Run
  the end-of-turn test on each CPU class we support, record the CPU flags, and
  refuse or flag nodes without VNNI until measured.
- Bus factor: one maintainer, seven weeks old. Keep the hosted realtime path
  as the fallback for every agent, and keep our integration on the documented
  generic WebSocket and agent-link protocols so a fork is cheap.

## 14. Measurements required: NOT RUN

| Evidence | Method | Result |
| --- | --- | --- |
| 24 GB node, phone shape | Generic WS leg through the Citadel route, 8 kHz mu-law input, our streaming TTS, local and hosted LLM; first audio, gaps, barge-in, RTF at 1, 4 and the admission cap | **NOT RUN** |
| CPU-only node | Same with dedicated cores; TTS RTF, STT keep-up, Smart Turn verdict agreement on that CPU | **NOT RUN** (spike: no reply audio on a loaded host) |
| Kokoro streaming | Our sidecar after a `pcm` streaming path exists, against Kokoro-FastAPI; time to first byte and RTF on GPU and CPU | **NOT RUN** (source: our sidecar has no streaming path) |
| Cloned voice | voice-clone streaming (citadel-services#41); first audio and RTF against the 0.8 target | **NOT RUN** |
| Bridge-to-node hop | Round trip and jitter over the mesh path the backend actually uses | **NOT RUN** |
| Phone STT | Section 10 | **NOT RUN** |
| Security | Unauthenticated, replayed-token, oversized and slow clients against the Citadel route; `/metrics` and health not reachable on the mesh; no transcript or audio in logs | **NOT RUN** |

## 15. Decisions needed before build

1. Accept the first-phase seam (pipeline behind the bridge) and the node
   route's authentication choice (mTLS control listener or WhoIs plus token).
2. Choose the TTS path: a streaming `pcm` route in our `kokoro-service`, or a
   pinned Kokoro-FastAPI in the module.
3. Accept one engine profile per (brain, voice) pair for the first phase,
   and the container networking choice (section 4.1).
4. Accept the Citadel agent server with call-scoped keys as the prompt, phase
   and tool seam, and the rule that spoken confirmation is not human approval.
5. Decide whether a grant revoked mid-call ends the call.
6. Ratify the measurement plan in section 14 and its thresholds, and approve
   the hardware it runs on.

Only after this design is accepted should build children be filed: the
module, the Citadel route and broker, streaming TTS, the STT comparison and
the native acceptance run.

[src]: https://github.com/bilal07karadeniz/brisvox/tree/8d1b4687b2d33474865fd8af74acc9b278885fa3
[cargo]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/Cargo.toml
[dockerfile]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/Dockerfile
[local-compose]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/deploy/local/compose.yaml
[ops]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/OPERATIONS.md
[sec]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/SECURITY.md
[config]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/CONFIG.md
[agent-doc]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/AGENT_PROTOCOL.md
[tools]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/TOOLS.md
[ws-doc]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/WEBSOCKET_PROTOCOL.md
[tts-doc]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/providers/openai-speech.md
[stt-doc]: https://github.com/bilal07karadeniz/brisvox/blob/8d1b4687b2d33474865fd8af74acc9b278885fa3/docs/providers/sherpa-onnx.md
[kokoro-fastapi]: https://github.com/remsky/Kokoro-FastAPI
[svc]: https://github.com/aceteam-ai/citadel-services/tree/1530fdfa8c3f9c9a0dd10541d789d5b99867cba1
[kokoro-src]: https://github.com/aceteam-ai/citadel-services/blob/1530fdfa8c3f9c9a0dd10541d789d5b99867cba1/services/kokoro/build/server.py
[voice-clone-src]: https://github.com/aceteam-ai/citadel-services/blob/1530fdfa8c3f9c9a0dd10541d789d5b99867cba1/services/voice-clone/build/server.py
