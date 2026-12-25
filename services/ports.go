// services/ports.go
//
// Citadel owns host-port allocation for the pre-packaged service/module compose
// files under services/compose/*.yml. Before this registry existed, each
// compose template hardcoded the HOST side of its `ports:` publish, so
// containers dictated host ports and collided with one another and with
// citadel's own listeners (gateway 8080, gateway-HTTPS 8443, status server 8080,
// the apps catalog's dynamic 8100-8199 range, and the TEI embedding upstream
// 8102).
//
// The fix: templates defer the host port to an env var that citadel supplies
// (e.g. `127.0.0.1:${CITADEL_LLAMACPP_HOST_PORT}:8080`). This file is the single
// authoritative source of those host ports. Every `docker compose up` site that
// can bring up one of these services must inject these variables into the
// process environment (see EnvVars) so `${CITADEL_*_HOST_PORT}` substitution
// resolves. Container ports are unchanged — only the host publish moves.
//
// Host ports for these services live in a dedicated 8200+ block, deliberately
// clear of BOTH citadel's own reserved ports AND the apps catalog's dynamic
// 8100-8199 allocation range (internal/apps/state.go), so a dynamically
// allocated app can never collide with a module's fixed port.
package services

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
)

// Host-port env-var names referenced by services/compose/*.yml. Kept as
// exported constants so consumers (Go code that reaches these services) and the
// compose templates share one spelling.
const (
	// EnvVLLMHost carries the local host address of an externally managed vLLM
	// endpoint. Unlike the compose bind address, this is a dial target for the
	// citadel process itself.
	EnvVLLMHost           = "CITADEL_VLLM_HOST"
	EnvLlamacppHostPort   = "CITADEL_LLAMACPP_HOST_PORT"
	EnvLlamAmpereHostPort = "CITADEL_LLAMAMPERE_HOST_PORT"
	EnvVLLMHostPort       = "CITADEL_VLLM_HOST_PORT"
	EnvExtractionHostPort = "CITADEL_EXTRACTION_HOST_PORT"
	EnvDiffusersHostPort  = "CITADEL_DIFFUSERS_HOST_PORT"
	// EnvClaudecodeHostPort carries the host port for the claudecode
	// agent-runtime module (aceteam-ai/citadel-cli#458). Unlike the four inference
	// services above, claudecode ships as an installable catalog MODULE (its
	// compose lives in aceteam-ai/citadel-services, not the embedded ServiceMap),
	// but it is registered here so its host port is injected by the same
	// HostPortEnv() mechanism. That is what let the second agent-runtime module
	// (Hermes, aceteam#8170, see EnvHermesHostPort below) claim the next slot in
	// the 8200 block instead of hardcoding a literal 8204 and colliding.
	EnvClaudecodeHostPort = "CITADEL_CLAUDECODE_HOST_PORT"
	// EnvHermesHostPort carries the host port for the Hermes (Nous Research)
	// agent-runtime module (aceteam#8170), the second agent-runtime harness after
	// claudecode. Same shape as claudecode: it claims the 8205 slot the comments
	// above earmarked for it, and its module compose lives in
	// aceteam-ai/citadel-services, not the embedded ServiceMap.
	EnvHermesHostPort = "CITADEL_HERMES_HOST_PORT"
	// EnvMeetingdHostPort / EnvMeetingCDPHostPort carry the two host ports for the
	// meeting media-stack MODULE (aceteam-ai/citadel-cli#514). Like claudecode, the
	// meeting module's compose lives in aceteam-ai/citadel-services (not the
	// embedded ServiceMap), but both ports are registered here so the module's two
	// loopback listeners -- the meetingd control API and the Chromium CDP endpoint
	// -- claim fixed slots in the 8200 block and no future module hardcodes over
	// them. Fable's design named 8102/9223, but 8102 is already TEIEmbeddingPort;
	// the container-internal ports stay 8102/9223 while the HOST publish moves into
	// the 8200 registry block below.
	EnvMeetingdHostPort   = "CITADEL_MEETINGD_HOST_PORT"
	EnvMeetingCDPHostPort = "CITADEL_MEETING_CDP_HOST_PORT"
	// EnvGotenbergHostPort carries the host port for the gotenberg
	// document-conversion module (aceteam-ai/citadel-services#10). Like
	// claudecode and meeting, gotenberg's compose lives in
	// aceteam-ai/citadel-services (not the embedded ServiceMap), but it is
	// registered here so `citadel module install gotenberg` injects the port via
	// the same HostPortEnv() mechanism.
	EnvGotenbergHostPort = "CITADEL_GOTENBERG_HOST_PORT"
	// EnvBonsaiHostPort carries the host port for the bonsai inference service
	// (PrismML Bonsai-27B via the llama.cpp fork). Unlike claudecode/meeting/
	// gotenberg, bonsai is an EMBEDDED ServiceMap compose (services/compose/
	// bonsai.yml), so its compose defers the host publish to this var exactly
	// like llamacpp/vllm.
	EnvBonsaiHostPort = "CITADEL_BONSAI_HOST_PORT"
	// EnvTTSHostPort carries the host port for the kokoro text-to-speech service
	// (Kokoro-82M via an OpenAI-compatible HTTP API). Like bonsai it is an
	// EMBEDDED ServiceMap compose (services/compose/kokoro.yml), so its compose
	// defers the host publish to this var. The var is spelled CITADEL_TTS_HOST_PORT
	// (the generic engine name, `tts`) rather than CITADEL_KOKORO_HOST_PORT because
	// the citadel-services catalog module's compose already reads it under that
	// name; the registry KEY stays "kokoro" (the implementation name), mirroring
	// meeting's key/env-var split (key "meeting" / EnvMeetingdHostPort).
	EnvTTSHostPort = "CITADEL_TTS_HOST_PORT"
	// EnvFrigateHostPort carries the host port for Frigate's web UI/API in the nvr
	// camera-NVR module (aceteam-ai/citadel-cli#597). Like claudecode/meeting/
	// gotenberg, the nvr module's compose lives in the catalog repo
	// (aceteam-ai/citadel-services), NOT the embedded ServiceMap, but the port is
	// registered here so no other module can hardcode over it and so
	// `citadel module install nvr` injects it via the same HostPortEnv() mechanism.
	// The registry KEY is the module name "nvr" while the env var is spelled for the
	// container it maps to (frigate) — the same key/env split as meeting.
	EnvFrigateHostPort = "CITADEL_FRIGATE_HOST_PORT"
	// EnvUnlimitedOCRHostPort carries the host port for the unlimited-ocr service
	// (Baidu Unlimited-OCR served by vLLM). Like vllm/bonsai it is an embedded
	// ServiceMap compose whose container serves the OpenAI API on :8000; this env
	// var supplies the HOST publish so `${CITADEL_UNLIMITED_OCR_HOST_PORT}`
	// resolves at `docker compose up`.
	EnvUnlimitedOCRHostPort = "CITADEL_UNLIMITED_OCR_HOST_PORT"
	// EnvOmniVoiceHostPort carries the host port for the omnivoice text-to-speech
	// service (k2-fsa/OmniVoice, served by the citadel inference server --
	// citadel-cli#1007, docs/design-generic-inference-server.md). Like bonsai/
	// kokoro/unlimited-ocr it is an EMBEDDED ServiceMap compose (services/compose/
	// omnivoice.yml), so its compose defers the host publish to this var.
	EnvOmniVoiceHostPort = "CITADEL_OMNIVOICE_HOST_PORT"
	// EnvSanottsHostPort carries the host port for the sanotts text-to-speech
	// service (ampixa/sanoTTS, GPL-3.0, served by the citadel inference server
	// -- citadel-cli#1027, the second CIS-backed TTS engine after omnivoice).
	// Like kokoro/omnivoice it is an EMBEDDED ServiceMap compose
	// (services/compose/sanotts.yml), so its compose defers the host publish to
	// this var. The SYNTHESIZE_SPEECH `backend` selector is "sano".
	EnvSanottsHostPort = "CITADEL_SANOTTS_HOST_PORT"
	// EnvVoiceCloneHostPort carries the host port for the voice-clone TTS service
	// (Chatterbox default + opt-in OmniVoice voice cloning/design,
	// aceteam-ai/citadel-services#28/#29). Unlike kokoro/omnivoice its compose
	// lives in citadel-services as a catalog MODULE (not the embedded ServiceMap),
	// like gotenberg/hermes, so this env var supplies the host publish
	// `${CITADEL_VOICE_CLONE_HOST_PORT}` the module's compose defers to.
	EnvVoiceCloneHostPort = "CITADEL_VOICE_CLONE_HOST_PORT"
	// Radiology is a catalog module, not an embedded inference engine.
	EnvRadiologyHostPort = "CITADEL_RADIOLOGY_HOST_PORT"
	// PAW compile is a loopback-only catalog module, separate from OmniVoice.
	EnvPAWCompileHostPort = "CITADEL_PAW_COMPILE_HOST_PORT"
	// EnvGraniteDoclingHostPort carries the host port for the granite-docling
	// document_parse engine (an embedded ServiceMap compose serving the OpenAI
	// API on :8000), so `${CITADEL_GRANITE_DOCLING_HOST_PORT}` resolves at
	// `docker compose up`.
	EnvGraniteDoclingHostPort = "CITADEL_GRANITE_DOCLING_HOST_PORT"
	// EnvBasaltHostPort carries the host port for the basalt engine (an embedded
	// ServiceMap compose serving the OpenAI API on :8080).
	EnvBasaltHostPort = "CITADEL_BASALT_HOST_PORT"
)

// Citadel-assigned host ports for the pre-packaged compose services. These are
// the ports the containers publish ON THE HOST; the in-container ports are
// unchanged and defined by each compose file's command/args.
//
// Only services whose old hardcoded host port collided are managed here.
// Services that already sat on a unique, well-known host port (ollama 11434,
// sglang 30000, transcribe 8101) keep their native port and are
// still covered by the collision guard test so future edits can't reintroduce a
// clash.
const (
	// llamacpp: was host 8080 (collided with gateway + status server). Bound
	// to 127.0.0.1 only (aceteam-ai/aceteam#9523; services/compose/llamacpp.yml),
	// an OpenAI-compatible server with no auth of its own. Mesh reach is via
	// the gateway's model-routed /v1/chat/completions, not this port directly.
	LlamacppHostPort = 8200
	// vllm's host port is NOT a const in this block: unlike every other
	// 8200-block port it resolves from CITADEL_VLLM_HOST_PORT at process init
	// (see VLLMHostPort / resolveVLLMHostPort below). It keeps 8201 as its
	// default, so a node with the env var unset is unaffected.
	//
	// extraction: was host 8100 (collided with vllm and the apps range).
	ExtractionHostPort = 8202
	// diffusers: was host 8102 (collided with the TEI embedding upstream).
	DiffusersHostPort = 8203
	// claudecode: the first agent-runtime MODULE (#458). Next free slot in the
	// 8200 block, above the apps 8100-8199 range. The wrapper's internal contract
	// port is 8787; this is the host publish. Kept in this registry so the second
	// agent-runtime module (Hermes, aceteam#8170) is allocated 8205 rather than
	// re-hardcoding 8204.
	ClaudecodeHostPort = 8204
	// hermes: the second agent-runtime MODULE (Nous Research Hermes Agent,
	// aceteam#8170), claiming the 8205 slot claudecode's registration earmarked
	// for it. Same shape as claudecode: the wrapper's internal contract port is
	// 8787; this is the host publish. Its module compose lives in
	// aceteam-ai/citadel-services, not the embedded ServiceMap.
	HermesHostPort = 8205
	// storage: the on-node S3-compatible object store (VersityGW, #469). It is
	// NOT a compose service and has no ${CITADEL_*_HOST_PORT} env var -- the
	// `citadel storage` command constructs its `docker run` publish directly from
	// this constant (internal/storage). It sits above hermes's 8205 slot so a
	// fixed, reboot-stable port is signed into S3 presigned URLs without a
	// persisted-port crash-loop risk. Kept in the registry so future allocations
	// skip it and the collision guard covers it.
	StorageHostPort = 8206
	// meeting: the meeting media-stack module (#514) publishes TWO loopback
	// listeners, so it takes the next two free slots after hermes's 8205 and
	// storage's 8206. The container-internal ports are 8102 (meetingd) and 9223
	// (CDP); these are the HOST publish. Both are bound to 127.0.0.1 by the
	// compose -- the only consumer is the co-located citadel process.
	MeetingdHostPort   = 8207
	MeetingCDPHostPort = 8208
	// gotenberg: the document-conversion module (LibreOffice + Chromium -> PDF,
	// citadel-services#10) that unblocks Sovereign Sign P2 (aceteam#5793) --
	// sovereign DOCX->PDF conversion on the customer's own node. Next free slot
	// in the 8200 block after meeting's 8207/8208. The container-internal port
	// is 3000; this is the HOST publish, bound to 127.0.0.1 only (Gotenberg has
	// no auth of its own).
	GotenbergHostPort = 8209
	// bonsai: PrismML Bonsai-27B (1-bit Qwen3.6-27B) served by an
	// OpenAI-compatible llama-server built from the PrismML llama.cpp fork
	// (services/compose/bonsai.yml). Next free slot in the 8200 block after
	// gotenberg's 8209 (8205 is hermes's, see above). It is an embedded
	// ServiceMap compose, so its container serves on :8080 and this is the HOST
	// publish, bound to 127.0.0.1 only (aceteam-ai/aceteam#9523); the service
	// has no auth of its own, and mesh reach is via the gateway's model-routed
	// /v1/chat/completions, not this port directly.
	BonsaiHostPort = 8210
	// kokoro: Kokoro-82M text-to-speech served over an OpenAI-compatible HTTP API
	// (services/compose/kokoro.yml), the synthesis counterpart to the whisper
	// transcribe sidecar. Next free slot in the 8200 block after bonsai's 8210
	// (8205 is hermes's, see above). It is an embedded ServiceMap compose, so its
	// container serves on :8080 and this is the HOST publish, bound to
	// 127.0.0.1 only (the service has no auth of its own and its sole consumer
	// is the co-located citadel worker).
	//
	// NOTE: the citadel-services kokoro module (README, service.yaml ports.host
	// and health_check.port) still names 8210 for this service, written before
	// bonsai claimed 8210 here. citadel-cli's registry is authoritative for the
	// injected host port; aligning citadel-services to 8211 is a follow-up in
	// that repo.
	TTSHostPort = 8211
	// frigate: the Frigate web UI/API for the nvr camera-NVR module (#597). Next
	// free slot in the 8200 block after kokoro's 8211. host 8212 -> container 5000
	// (Frigate's native web port); this is the HOST publish. The nvr module's
	// compose lives in citadel-services (like meeting/gotenberg), so this registry
	// is the only thing stopping a future module from hardcoding over 8212.
	FrigateHostPort = 8212
	// unlimited-ocr: Baidu Unlimited-OCR (a 3B vision-language OCR model) served by
	// an OpenAI-compatible vLLM server (services/compose/unlimited-ocr.yml). Next
	// free slot in the 8200 block after frigate's 8212 (8205 is hermes's, see
	// above). It is an embedded ServiceMap compose, so its container serves on
	// :8000 and this is the HOST publish, bound to 127.0.0.1 only
	// (aceteam-ai/aceteam#9523); the service has no auth of its own, and mesh
	// reach is via the gateway's model-routed /v1/chat/completions, not this
	// port directly.
	UnlimitedOCRHostPort = 8213
	// omnivoice: k2-fsa/OmniVoice (0.6B zero-shot TTS diffusion-LM), the first
	// consumer of the citadel inference server (CIS, citadel-cli#1007). Next
	// free slot in the 8200 block after unlimited-ocr's 8213 (8205 is hermes's,
	// see above). It is an embedded ServiceMap compose, so its container serves
	// on :8000 and this is the HOST publish, bound to 127.0.0.1 only (like
	// kokoro, the service has no auth of its own and its sole consumer is the
	// co-located citadel worker).
	OmniVoiceHostPort = 8214
	// sanotts: ampixa/sanoTTS (tiny edge-class TTS, 294K-2.27M params,
	// GPL-3.0, served by the citadel inference server -- citadel-cli#1027). Next
	// free slot in the 8200 block after granite-docling's 8218 (8205 is hermes's,
	// see above). It is an embedded ServiceMap compose, so its container serves
	// on :8000 and this is the HOST publish, bound to 127.0.0.1 only (like
	// kokoro/omnivoice, the service has no auth of its own and its sole consumer
	// is the co-located citadel worker). CPU-only: no NVIDIA runtime needed.
	SanottsHostPort = 8219
	// llamampere: the llama.cpp fork for NVIDIA Ampere (services/compose/
	// llamampere.yml, citadel-cli#2612). Next free slot in the 8200 block after
	// basalt's 8220. host 8221 -> container 8080, loopback by default like
	// llamacpp.
	LlamAmpereHostPort = 8221
	// voice-clone: the voice-cloning TTS module (Resemble AI Chatterbox, MIT, the
	// default; opt-in k2-fsa OmniVoice CC-BY-NC voice design) --
	// aceteam-ai/citadel-services#28/#29. Next free slot in the 8200 block after
	// omnivoice's 8214 (8205 is hermes's, see above). UNLIKE kokoro/omnivoice its
	// compose lives in citadel-services as a catalog module (like
	// gotenberg/hermes/nvr), NOT the embedded ServiceMap -- so this registry, and
	// TestVoiceCloneHostPortRegistered, are the only thing stopping a future module
	// from hardcoding over 8215. The container serves :8080 -> this HOST publish,
	// bound to 127.0.0.1 only: enrolled voices are biometric data, the service has
	// no auth of its own, and its sole consumer is the co-located citadel worker.
	VoiceCloneHostPort = 8215
	// Orthanc's authenticated HTTP API is loopback-only. DICOM has its separate
	// well-known LAN port below; neither port is an automatic gateway exposure.
	RadiologyHostPort  = 8216
	RadiologyDICOMPort = 4242
	// PAW compile keeps container port 8100; its catalog host publish uses the
	// next slot after radiology. See aceteam-ai/aceteam-aep#135 S1.
	PAWCompileHostPort = 8217
	// granite-docling: IBM Granite Docling V2 (document_parse engine, DocLang
	// output) served by an OpenAI-compatible vLLM server
	// (services/compose/granite-docling.yml, citadel-cli#2298). Next free slot
	// in the 8200 block after paw-compile's 8217. An embedded ServiceMap
	// compose, so its container serves on :8000 and this is the HOST publish,
	// bound to 127.0.0.1 only: no auth of its own, and its consumer is the
	// node's own docparse adapter.
	GraniteDoclingHostPort = 8218
	// basalt: the Basalt engine for Blackwell GPUs (services/compose/basalt.yml,
	// citadel-cli#2613). Next free slot after sanotts's 8219. Published on
	// 127.0.0.1 only: no auth of its own, mesh reach is via the gateway.
	BasaltHostPort = 8220
)

// defaultVLLMHostPort is the vLLM host port when CITADEL_VLLM_HOST_PORT is unset.
// It stays 8201 (its long-standing 8200-block slot) so an unset node behaves
// byte-identically to before this became env-resolvable.
const defaultVLLMHostPort = 8201

// defaultVLLMHost is the vLLM dial host when CITADEL_VLLM_HOST is unset or
// invalid. Keep this an IPv4 literal: managed vLLM publishes on 127.0.0.1, and
// resolving "localhost" to ::1 first can add a refused IPv6 connection before
// the dialer falls back to the IPv4-only listener (citadel-cli#1186).
const defaultVLLMHost = "127.0.0.1"

// VLLMHost is the effective, process-level vLLM dial host. Only localhost or a
// canonical IP literal assigned to this node is accepted. Invalid, remote,
// wildcard, multicast, and link-local values fail closed to loopback.
//
// VLLMHostConfigured reports whether a non-empty environment override passed
// validation. Callers use it to distinguish the explicit external-engine
// adoption path from the default managed-engine path without re-reading the
// environment after process initialization.
var VLLMHost, VLLMHostConfigured = resolveVLLMHost()

func resolveVLLMHost() (string, bool) {
	return resolveVLLMHostValue(os.Getenv(EnvVLLMHost), net.InterfaceAddrs)
}

// resolveVLLMHostValue is the injectable core used by tests. A non-loopback
// address must be present on a local interface so this host-only escape hatch
// cannot turn citadel's unauthenticated local engine client into an arbitrary
// network client.
func resolveVLLMHostValue(value string, localAddrs func() ([]net.Addr, error)) (string, bool) {
	if value == "" {
		return defaultVLLMHost, false
	}
	if value == "localhost" {
		return defaultVLLMHost, true
	}

	addr, err := netip.ParseAddr(value)
	if err != nil || addr.Zone() != "" || addr.String() != value || addr.Is4In6() ||
		addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || (!addr.IsLoopback() && !addr.IsGlobalUnicast()) {
		return defaultVLLMHost, false
	}
	if addr.IsLoopback() {
		return value, true
	}

	ifaces, err := localAddrs()
	if err != nil {
		return defaultVLLMHost, false
	}
	for _, iface := range ifaces {
		prefix, err := netip.ParsePrefix(iface.String())
		if err == nil && prefix.Addr().Unmap() == addr {
			return value, true
		}
	}
	return defaultVLLMHost, false
}

// VLLMHostPort is the effective vLLM host port. It is the ONE 8200-block port
// that is a var rather than a const, because some nodes serve vLLM on a
// non-default port -- notably the RM-01 (Jetson AGX Orin) demo node on :58000
// (aceteam-ai/citadel-cli#1076). resolveVLLMHostPort reads CITADEL_VLLM_HOST_PORT
// at process init, defaulting to 8201. Every consumer reads this var (directly at
// call time, or via ServiceHostPorts/InferenceMetricsPorts/HostPortEnv, which are
// built from it), so the resolved value flows to the compose publish, the native
// heartbeat probe, and every Go dialer automatically -- keeping the published
// port, the probed port, and the advertised port in agreement.
//
// Do NOT "restore" this to a const for symmetry with its siblings: that
// reintroduces the RM-01 blocker (a node serving vLLM off 8201 is never reached
// or advertised).
var VLLMHostPort = resolveVLLMHostPort()

// resolveVLLMHostPort returns the vLLM host port from CITADEL_VLLM_HOST_PORT,
// falling back to defaultVLLMHostPort (8201) when the var is unset, empty, or not
// a valid TCP port (non-numeric, zero, negative, or above 65535). It never
// returns a broken 0.
func resolveVLLMHostPort() int {
	if v := os.Getenv(EnvVLLMHostPort); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	return defaultVLLMHostPort
}

// WyzeBridgeRTSPPort is docker-wyze-bridge's RTSP server port in the nvr module
// (#597). wyze-bridge MUST run with host networking (TUTK P2P needs LAN broadcast
// + UDP hole-punching; Docker bridge NAT breaks camera discovery), so it binds
// this port directly ON THE HOST — outside Docker's publish bookkeeping and
// outside the env-var-substitution registry above, exactly like the LiveKit SFU.
// It is reserved below (ReservedCitadelPorts) so no app allocation or module
// publish can claim the port wyze-bridge will bind and that Frigate pulls RTSP
// from (via host.docker.internal:8554).
const WyzeBridgeRTSPPort = 8554

// ServiceHostPorts maps service name -> citadel-assigned host port. Most entries
// are compose services whose host publish citadel owns via env-var substitution;
// "storage" is the exception -- it has no compose file and is consumed directly
// by the storage command's `docker run` construction. The collision guard test
// unions this with the apps catalog and the parsed compose files to prove no two
// host ports clash.
var ServiceHostPorts = map[string]int{
	"llamacpp":        LlamacppHostPort,
	"vllm":            VLLMHostPort,
	"extraction":      ExtractionHostPort,
	"diffusers":       DiffusersHostPort,
	"claudecode":      ClaudecodeHostPort,
	"hermes":          HermesHostPort,
	"storage":         StorageHostPort,
	"meeting":         MeetingdHostPort,
	"meeting-cdp":     MeetingCDPHostPort,
	"gotenberg":       GotenbergHostPort,
	"llamampere":      LlamAmpereHostPort,
	"bonsai":          BonsaiHostPort,
	"kokoro":          TTSHostPort,
	"nvr":             FrigateHostPort,
	"unlimited-ocr":   UnlimitedOCRHostPort,
	"omnivoice":       OmniVoiceHostPort,
	"sanotts":         SanottsHostPort,
	"voice-clone":     VoiceCloneHostPort,
	"radiology":       RadiologyHostPort,
	"paw-compile":     PAWCompileHostPort,
	"granite-docling": GraniteDoclingHostPort,
	"basalt":          BasaltHostPort,
}

// serviceHostPortEnv maps each managed service to the compose env-var that
// carries its host port.
var serviceHostPortEnv = map[string]string{
	"llamacpp":        EnvLlamacppHostPort,
	"vllm":            EnvVLLMHostPort,
	"extraction":      EnvExtractionHostPort,
	"diffusers":       EnvDiffusersHostPort,
	"claudecode":      EnvClaudecodeHostPort,
	"hermes":          EnvHermesHostPort,
	"meeting":         EnvMeetingdHostPort,
	"meeting-cdp":     EnvMeetingCDPHostPort,
	"gotenberg":       EnvGotenbergHostPort,
	"llamampere":      EnvLlamAmpereHostPort,
	"bonsai":          EnvBonsaiHostPort,
	"kokoro":          EnvTTSHostPort,
	"nvr":             EnvFrigateHostPort,
	"unlimited-ocr":   EnvUnlimitedOCRHostPort,
	"omnivoice":       EnvOmniVoiceHostPort,
	"sanotts":         EnvSanottsHostPort,
	"voice-clone":     EnvVoiceCloneHostPort,
	"radiology":       EnvRadiologyHostPort,
	"paw-compile":     EnvPAWCompileHostPort,
	"granite-docling": EnvGraniteDoclingHostPort,
	"basalt":          EnvBasaltHostPort,
}

// HostPortEnv returns "KEY=value" entries for every citadel-managed host port,
// suitable for appending to a docker compose invocation's environment so
// `${CITADEL_*_HOST_PORT}` substitutions in the compose templates resolve.
//
// It returns ALL managed vars unconditionally (not just the one for a given
// service) so any `docker compose up` site can call it once and every managed
// compose file it might bring up will substitute correctly.
func HostPortEnv() []string {
	env := make([]string, 0, len(serviceHostPortEnv))
	for svc, key := range serviceHostPortEnv {
		env = append(env, fmt.Sprintf("%s=%d", key, ServiceHostPorts[svc]))
	}
	return env
}

// ManagedServiceHostPort returns the citadel-assigned host port for a managed
// service (llamacpp/vllm/extraction) and whether it is managed. Consumers that
// reach these services over localhost should route through this so they hit the
// current host port instead of a hardcoded literal.
func ManagedServiceHostPort(name string) (int, bool) {
	port, ok := ServiceHostPorts[name]
	return port, ok
}

// HostPortEnvVarName returns the compose env-var name that carries the given
// service's citadel-assigned host port, and whether one is registered. Exported
// for internal/engine's registry translation (citadel #685 slice 1), which
// needs the per-engine variable name without re-deriving it from
// HostPortEnv()'s flattened "KEY=value" list.
func HostPortEnvVarName(name string) (string, bool) {
	v, ok := serviceHostPortEnv[name]
	return v, ok
}

// SGLangHostPort is sglang's native host port (services/compose/sglang.yml).
// It never collided with anything, so it is not env-var-managed like the 8200
// block; the constant exists so consumers (the heartbeat stats scraper,
// internal/jobs/llm_inference.go) share one spelling instead of hardcoding
// 30000. Bound to 127.0.0.1 only (aceteam-ai/aceteam#9523), an
// OpenAI-compatible server with no auth of its own; mesh reach is via the
// gateway's model-routed /v1/chat/completions, not this port directly.
const SGLangHostPort = 30000

// InferenceMetricsPorts maps the inference engines that expose a Prometheus
// /metrics endpoint on their serving port to the host port citadel publishes
// them on. This is the discovery source for the heartbeat stats scraper
// (internal/pulse, citadel-cli#587): scrape targets come from this registry,
// never from hardcoded literals. Engines without a Prometheus endpoint
// (ollama, llamacpp) are deliberately absent.
func InferenceMetricsPorts() map[string]int {
	return map[string]int{
		"vllm":   VLLMHostPort,
		"sglang": SGLangHostPort,
	}
}

// Citadel's own listeners. These are NOT module ports; they belong to
// citadel-internal processes and must never be handed to a module compose file
// or dynamically allocated to an app.
const (
	// GatewayPort is the default plain gateway port (cmd/gateway.go) and the
	// default status-server port (citadel work --status-port). Shared across
	// those contexts by design.
	GatewayPort = 8080
	// GatewayHTTPSPort is the default HTTPS gateway port (cmd/serve.go).
	GatewayHTTPSPort = 8443
	// ControlMTLSPort is the coordinator mTLS control listener
	// (internal/status.DefaultControlPort, overridable via CITADEL_CONTROL_PORT).
	// It originally defaulted to 8443 and collided with GatewayHTTPSPort on the
	// mesh IP (#504): the control listener bound first, the gateway's tsnet bind
	// failed ("listener already open"), and every mesh gateway route (/vnc,
	// /terminal, /modules/*) silently went dark fleet-wide. The coordinator
	// (aceteam python-backend routes/fabric_relay.py) dials this port first and
	// falls back to legacy 8443 for nodes that predate the move.
	ControlMTLSPort = 8444
	// TEIEmbeddingPort is the local TEI embedding service, wired as the
	// gateway's /v1/embeddings upstream (cmd/serve.go --embedding-port,
	// internal/jobs/embedding_handler.go). It sits INSIDE the apps
	// auto-allocation range (8100-8199), so app port allocation must skip it.
	TEIEmbeddingPort = 8102
	// TranscribePort is the whisper sidecar's host port (services/compose/
	// transcribe.yml). It also sits inside the apps range, so allocation must
	// skip it. It is left at its native 8101 because it never collided with
	// another compose service.
	TranscribePort = 8101
	// VNCWebsockifyPort is the noVNC websockify bridge (cmd/work.go
	// --gateway-vnc-port).
	VNCWebsockifyPort = 6080
	// VNCPort is the raw RFB VNC port (internal/desktop, internal/platform/vnc).
	VNCPort = 5900
	// DeskstreamPort is the H.264 desktop stream port (internal/deskstream).
	DeskstreamPort = 5910
	// CobrowseStreamPort is the per-session interactive browser stream port
	// (internal/cobrowsestream, citadel-cli#794). It serves a WebSocket that
	// screencasts one co-browse session (#793) and forwards viewer input back,
	// exposed over the tsnet mesh exactly like DeskstreamPort/VNCPort. Chosen
	// adjacent to DeskstreamPort so the desktop/browser stream ports group.
	CobrowseStreamPort = 5911
	// TerminalPort is the local terminal server port (cmd/work.go
	// --terminal-port, internal/terminal/config.go). The platform relay dials
	// ws://<vpn_ip>:7860, so this is a live mesh port a module must not take.
	TerminalPort = 7860
	// LiveKit SFU ports (voice huddles). The livekit catalog module
	// (aceteam-ai/citadel-services services/livekit) runs with
	// `network_mode: host`, so it binds these on the host directly — outside
	// Docker's publish bookkeeping and outside this registry's env-var
	// substitution. They are reserved here so no app allocation or module/
	// payload publish can claim a port the SFU's own config will bind. The
	// platform relay dials ws://<vpn_ip>:7880 for signaling, so 7880 is a live
	// mesh port just like TerminalPort.
	LiveKitWSPort     = 7880
	LiveKitICETCPPort = 7881
	LiveKitUDPMuxPort = 7882
	// EgressRelayPort is the on-node SOCKS5 egress relay listener (citadel
	// #787): a mesh-only TCP port another citadel node dials to tunnel
	// outbound traffic through THIS node's own network egress. Reachable
	// only via network.ListenVPN -- mesh identity (same-org verified peer)
	// is the relay's authorization boundary, so it is never bound to
	// localhost/LAN like citadel socks (#786) is. Adjacent to
	// TerminalPort/CobrowseStreamPort, the other mesh-only TCP listeners in
	// this block.
	EgressRelayPort = 7861
	// ModelHostPort is the preferred loopback port of the per-user local model
	// host (internal/localmodels.Host). It sits in the 8200 block but is
	// citadel's own listener, not a module publish. The host falls back to a
	// free port when this one is taken, so read the live port from its state file.
	ModelHostPort = 8222
)

// ReservedCitadelPorts is the set of host ports owned by citadel's own
// processes. No module compose file and no dynamically allocated app may use
// any of these. The collision guard test asserts the module registry, the apps
// catalog, and the parsed compose files all avoid this set.
var ReservedCitadelPorts = map[int]string{
	GatewayPort:      "gateway/status-server",
	GatewayHTTPSPort: "gateway-https",
	ControlMTLSPort:  "control-mtls",
	// TEIEmbeddingPort (8102) is intentionally NOT here: TEI is now a first-class
	// embedded module (services/compose/tei.yml) that OWNS its host port via its
	// compose, like the transcribe sidecar (8101). The collision guard forbids a
	// module compose from publishing a ReservedCitadelPorts entry, so TEI's port
	// protection lives in fixedComposeHostPorts / ClaimedHostPorts instead.
	VNCWebsockifyPort:  "vnc-websockify",
	VNCPort:            "vnc-rfb",
	DeskstreamPort:     "deskstream-h264",
	CobrowseStreamPort: "cobrowse-stream",
	TerminalPort:       "terminal-server",
	LiveKitWSPort:      "livekit-signaling",
	LiveKitICETCPPort:  "livekit-ice-tcp",
	LiveKitUDPMuxPort:  "livekit-udp-mux",
	WyzeBridgeRTSPPort: "wyze-bridge-rtsp",
	EgressRelayPort:    "egress-relay",
	ModelHostPort:      "local-model-host",
}

// AppsPortRange is the inclusive range apps auto-allocate host ports from
// (internal/apps.AllocatePort). Module ports live above this range.
const (
	AppsPortRangeStart = 8100
	AppsPortRangeEnd   = 8199
)

// AppPodPortRange is the inclusive host-port range hosted-app pods
// (aceteam-ai/citadel-cli#9672, CRAM slice A1) publish their loopback port
// from. It is deliberately clear of the apps catalog range
// (AppsPortRangeStart-End), the 8200 module block, citadel's own reserved
// listeners (ReservedCitadelPorts), AND the BYOC instance range the platform
// assigns verbatim (18800-18899), so a hosted-app allocation can never collide
// with any of them. The 100 slots also cap a node at 100 concurrent app pods,
// the v1 cap in the design's port-exhaustion note.
const (
	AppPodPortRangeStart = 18900
	AppPodPortRangeEnd   = 18999
)

// AllocateAppPodPort returns the lowest free host port in the hosted-app pod
// range for which inUse reports false, or an error when the range is
// exhausted. It is pure over the injected predicate: the live caller builds
// inUse from the ports already published by aceapp-* pods plus a loopback bind
// probe, and a test drives it with a fake. Allocation needs no lock because
// APP_DEPLOY runs on the serialized (exec-concurrency-1) worker lane
// (internal/worker/deadline.go serializedLaneJobTypes), so at most one
// allocation is ever in flight on a node.
func AllocateAppPodPort(inUse func(int) bool) (int, error) {
	for p := AppPodPortRangeStart; p <= AppPodPortRangeEnd; p++ {
		if inUse == nil || !inUse(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free hosted-app host port in range %d-%d (node at the %d-app cap)",
		AppPodPortRangeStart, AppPodPortRangeEnd, AppPodPortRangeEnd-AppPodPortRangeStart+1)
}

// InstancePortRange is the host-port range the platform assigns verbatim to
// BYOC instances (internal/jobs instance records); it is documented, not
// allocated here, so it is a constant only for consumers that must stay clear
// of it.
const (
	InstancePortRangeStart = 18800
	InstancePortRangeEnd   = 18899
)

// OllamaHostPort is the native Ollama port (a managed or host-supervised
// Ollama listens here).
const OllamaHostPort = 11434

// fixedComposeHostPorts are embedded compose services that publish a FIXED,
// well-known host port NOT managed through the ${CITADEL_*_HOST_PORT} registry
// and deliberately NOT listed in ReservedCitadelPorts -- they are owned by their
// own compose file (which the collision guard validates), so listing them as
// reserved would make the guard reject the very compose that publishes them.
// They must nonetheless be treated as citadel-claimed so no dynamic host-port
// allocator (apps, the whatsapp bridge) ever hands them out and races the
// service for its port.
var fixedComposeHostPorts = map[int]string{
	TranscribePort:   "transcribe",
	TEIEmbeddingPort: "tei",
	// The radiology catalog module owns this default LAN DICOM publish. A
	// nondefault RADIOLOGY_DICOM_PORT must be reserved by the node operator.
	RadiologyDICOMPort: "radiology-dicom",
}

// ClaimedHostPorts returns every host port citadel claims: its own process
// listeners (ReservedCitadelPorts) plus fixed-port compose services
// (fixedComposeHostPorts). Every dynamic host-port allocator must skip all of
// these, whatever its scan range -- ReservedCitadelPorts alone is insufficient
// because it deliberately omits compose-owned fixed ports like transcribe (8101)
// and tei (8102).
func ClaimedHostPorts() map[int]string {
	out := make(map[int]string, len(ReservedCitadelPorts)+len(fixedComposeHostPorts))
	for p, n := range ReservedCitadelPorts {
		out[p] = n
	}
	for p, n := range fixedComposeHostPorts {
		out[p] = n
	}
	return out
}

// InRangeReservedHostPorts returns the citadel-claimed host ports that fall
// inside the apps auto-allocation range, so app allocation can skip them.
func InRangeReservedHostPorts() map[int]bool {
	reserved := make(map[int]bool)
	for port := range ClaimedHostPorts() {
		if port >= AppsPortRangeStart && port <= AppsPortRangeEnd {
			reserved[port] = true
		}
	}
	return reserved
}

// LaneUnavailableHostPort reports whether port is one a mesh chat loopback lane
// must not use, and what owns it. ClaimedHostPorts alone is not enough for a lane:
// a lane binds a loopback port that must stay free for good, so it also avoids
// every managed engine/module host port (ServiceHostPorts, which resolves any
// operator override), sglang and Ollama's native ports, and the ranges citadel or
// the platform allocate from at run time (catalog apps, hosted-app pods, BYOC
// instances). The module block has no range constant: its registered ports are
// the ServiceHostPorts entries.
func LaneUnavailableHostPort(port int) (string, bool) {
	if owner, ok := ClaimedHostPorts()[port]; ok {
		return owner, true
	}
	for name, p := range ServiceHostPorts {
		if p == port {
			return "managed service " + name, true
		}
	}
	switch {
	case port == SGLangHostPort:
		return "sglang", true
	case port == OllamaHostPort:
		return "ollama", true
	case port >= AppsPortRangeStart && port <= AppsPortRangeEnd:
		return "catalog app port range", true
	case port >= AppPodPortRangeStart && port <= AppPodPortRangeEnd:
		return "hosted-app pod port range", true
	case port >= InstancePortRangeStart && port <= InstancePortRangeEnd:
		return "instance port range", true
	}
	return "", false
}
