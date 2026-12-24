package services

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

// TestMeetingHostPortsRegistered pins the meeting media-stack module's two
// loopback host ports (aceteam-ai/citadel-cli#514): they must be registered,
// distinct from each other and from every other managed/reserved port, and above
// the apps auto-allocation range. The module compose lives in citadel-services
// (not the embedded ServiceMap), so this registry is the only thing that stops a
// future module from hardcoding over 8207/8208.
func TestMeetingHostPortsRegistered(t *testing.T) {
	if MeetingdHostPort == MeetingCDPHostPort {
		t.Fatalf("meetingd (%d) and CDP (%d) host ports must differ", MeetingdHostPort, MeetingCDPHostPort)
	}
	for name, want := range map[string]int{"meeting": MeetingdHostPort, "meeting-cdp": MeetingCDPHostPort} {
		got, ok := ServiceHostPorts[name]
		if !ok || got != want {
			t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", name, got, ok, want)
		}
		if _, ok := serviceHostPortEnv[name]; !ok {
			t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", name)
		}
	}
	for _, port := range []int{MeetingdHostPort, MeetingCDPHostPort} {
		if port >= AppsPortRangeStart && port <= AppsPortRangeEnd {
			t.Errorf("meeting host port %d sits inside the apps auto-allocation range %d-%d", port, AppsPortRangeStart, AppsPortRangeEnd)
		}
		if name, taken := ReservedCitadelPorts[port]; taken {
			t.Errorf("meeting host port %d collides with reserved citadel port %q", port, name)
		}
	}
	// Pairwise-unique against every other managed service.
	for svc, port := range ServiceHostPorts {
		if svc == "meeting" || svc == "meeting-cdp" {
			continue
		}
		if port == MeetingdHostPort || port == MeetingCDPHostPort {
			t.Errorf("meeting host port collides with managed service %q (%d)", svc, port)
		}
	}
	// HostPortEnv must emit both meeting vars so a compose that defers to them
	// resolves.
	env := HostPortEnv()
	wantVars := map[string]bool{
		EnvMeetingdHostPort + "=8207":   false,
		EnvMeetingCDPHostPort + "=8208": false,
	}
	for _, kv := range env {
		if _, ok := wantVars[kv]; ok {
			wantVars[kv] = true
		}
	}
	for kv, seen := range wantVars {
		if !seen {
			t.Errorf("HostPortEnv() did not emit %q", kv)
		}
	}
}

// TestGotenbergHostPortRegistered pins the gotenberg document-conversion
// module's host port (aceteam-ai/citadel-services#10, unblocking Sovereign
// Sign P2 / aceteam#5793): it must be registered, distinct from every other
// managed/reserved port, and above the apps auto-allocation range. Like
// claudecode and meeting, gotenberg's compose lives in citadel-services (not
// the embedded ServiceMap), so this registry -- and this test -- is the only
// thing that stops a future module from hardcoding over 8209. The union guard
// in internal/apps/hostport_collision_test.go does NOT cover this port: it
// only claims ports from the apps catalog and services.ServiceMap compose
// files, neither of which gotenberg is part of.
func TestGotenbergHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["gotenberg"]
	if !ok || got != GotenbergHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "gotenberg", got, ok, GotenbergHostPort)
	}
	if _, ok := serviceHostPortEnv["gotenberg"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "gotenberg")
	}
	if GotenbergHostPort >= AppsPortRangeStart && GotenbergHostPort <= AppsPortRangeEnd {
		t.Errorf("gotenberg host port %d sits inside the apps auto-allocation range %d-%d", GotenbergHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[GotenbergHostPort]; taken {
		t.Errorf("gotenberg host port %d collides with reserved citadel port %q", GotenbergHostPort, name)
	}
	// Pairwise-unique against every other managed service.
	for svc, port := range ServiceHostPorts {
		if svc == "gotenberg" {
			continue
		}
		if port == GotenbergHostPort {
			t.Errorf("gotenberg host port collides with managed service %q (%d)", svc, port)
		}
	}
	// HostPortEnv must emit the gotenberg var so a compose that defers to it
	// resolves.
	env := HostPortEnv()
	want := EnvGotenbergHostPort + "=8209"
	found := false
	for _, kv := range env {
		if kv == want {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestHermesHostPortRegistered pins the Hermes (Nous Research Hermes Agent)
// agent-runtime module's host port (aceteam#8170), the second agent-runtime
// harness after claudecode (#458). It must be registered, distinct from every
// other managed/reserved port, and above the apps auto-allocation range. Like
// claudecode, Hermes's module compose lives in citadel-services (not the
// embedded ServiceMap), so this registry -- and this test -- is the only thing
// that stops a future module from hardcoding over 8205, the slot claudecode's
// own registration earmarked for it.
func TestHermesHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["hermes"]
	if !ok || got != HermesHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "hermes", got, ok, HermesHostPort)
	}
	if _, ok := serviceHostPortEnv["hermes"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "hermes")
	}
	if HermesHostPort >= AppsPortRangeStart && HermesHostPort <= AppsPortRangeEnd {
		t.Errorf("hermes host port %d sits inside the apps auto-allocation range %d-%d", HermesHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[HermesHostPort]; taken {
		t.Errorf("hermes host port %d collides with reserved citadel port %q", HermesHostPort, name)
	}
	// Pairwise-unique against every other managed service.
	for svc, port := range ServiceHostPorts {
		if svc == "hermes" {
			continue
		}
		if port == HermesHostPort {
			t.Errorf("hermes host port collides with managed service %q (%d)", svc, port)
		}
	}
	// HostPortEnv must emit the hermes var so a compose that defers to it
	// resolves.
	env := HostPortEnv()
	want := EnvHermesHostPort + "=8205"
	found := false
	for _, kv := range env {
		if kv == want {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestReservedCitadelPortsPairwiseDistinct asserts that no two DISTINCT
// citadel-owned listeners are registered on the same port. Reserved ports are
// a set-to-avoid for modules/apps (covered by the apps collision guard), but
// nothing else proved citadel's own listeners avoid EACH OTHER — which is
// exactly how #504 happened: the mTLS control listener and the HTTPS gateway
// both defaulted to mesh :8443, the control listener won the bind, and the
// gateway silently degraded to LAN-only. The map keying by port already makes
// duplicates impossible to EXPRESS, so the load-bearing assertions here are
// membership: every citadel-owned listener port must be present as its own
// entry (an accidental re-merge onto an existing port would silently collapse
// two entries into one).
// TestClaimedHostPortsCoversFixedComposePorts guards that fixed-port compose
// services (transcribe 8101, tei 8102) -- which are intentionally NOT in
// ReservedCitadelPorts so the collision guard lets their compose own them -- are
// still surfaced as citadel-claimed to every dynamic host-port allocator, and
// that tei's in-range port stays off-limits to app allocation. Without this a
// dynamically allocated app or the whatsapp bridge could race TEI for 8102.
func TestClaimedHostPortsCoversFixedComposePorts(t *testing.T) {
	claimed := ClaimedHostPorts()
	for port, name := range map[int]string{TranscribePort: "transcribe", TEIEmbeddingPort: "tei"} {
		if _, ok := claimed[port]; !ok {
			t.Errorf("ClaimedHostPorts missing fixed compose port %d (%s)", port, name)
		}
	}
	if !InRangeReservedHostPorts()[TEIEmbeddingPort] {
		t.Errorf("InRangeReservedHostPorts missing TEIEmbeddingPort %d; apps could allocate it", TEIEmbeddingPort)
	}
	// tei must NOT be in ReservedCitadelPorts (else the collision guard rejects
	// its compose); it belongs only in the claimed union.
	if _, ok := ReservedCitadelPorts[TEIEmbeddingPort]; ok {
		t.Error("TEIEmbeddingPort must not be in ReservedCitadelPorts (its compose owns it)")
	}
}

func TestReservedCitadelPortsPairwiseDistinct(t *testing.T) {
	wantEntries := map[int]string{
		GatewayPort:        "gateway/status-server",
		GatewayHTTPSPort:   "gateway-https",
		ControlMTLSPort:    "control-mtls",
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
	if len(ReservedCitadelPorts) != len(wantEntries) {
		t.Errorf("ReservedCitadelPorts has %d entries, want %d — a port constant collision collapses two listeners onto one port (see #504)",
			len(ReservedCitadelPorts), len(wantEntries))
	}
	for port, name := range wantEntries {
		if got, ok := ReservedCitadelPorts[port]; !ok || got != name {
			t.Errorf("ReservedCitadelPorts[%d] = %q (present=%v), want %q", port, got, ok, name)
		}
	}
}

// TestControlMTLSPortAvoidsKnownSurfaces pins the #504 fix: the control
// listener default must not sit on the HTTPS gateway port (both bind the mesh
// IP), and must stay clear of the apps auto-allocation range and the module
// registry so nothing else can be handed it.
func TestControlMTLSPortAvoidsKnownSurfaces(t *testing.T) {
	if ControlMTLSPort == GatewayHTTPSPort {
		t.Fatalf("ControlMTLSPort (%d) must differ from GatewayHTTPSPort (%d); sharing it silently kills mesh /vnc, /terminal, /modules/* (#504)",
			ControlMTLSPort, GatewayHTTPSPort)
	}
	if ControlMTLSPort >= AppsPortRangeStart && ControlMTLSPort <= AppsPortRangeEnd {
		t.Errorf("ControlMTLSPort (%d) sits inside the apps auto-allocation range %d-%d",
			ControlMTLSPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	for svc, port := range ServiceHostPorts {
		if port == ControlMTLSPort {
			t.Errorf("ControlMTLSPort (%d) collides with managed service %q", ControlMTLSPort, svc)
		}
	}
}

// TestBonsaiHostPortRegistered pins the bonsai inference service's host port
// (PrismML Bonsai-27B via the llama.cpp fork). Unlike claudecode/meeting/
// gotenberg, bonsai IS an embedded ServiceMap compose, so its .yml defers the
// host publish to CITADEL_BONSAI_HOST_PORT and this registry must resolve it.
func TestBonsaiHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["bonsai"]
	if !ok || got != BonsaiHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "bonsai", got, ok, BonsaiHostPort)
	}
	if _, ok := serviceHostPortEnv["bonsai"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "bonsai")
	}
	if BonsaiHostPort >= AppsPortRangeStart && BonsaiHostPort <= AppsPortRangeEnd {
		t.Errorf("bonsai host port %d sits inside the apps auto-allocation range %d-%d", BonsaiHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[BonsaiHostPort]; taken {
		t.Errorf("bonsai host port %d collides with reserved citadel port %q", BonsaiHostPort, name)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "bonsai" && port == BonsaiHostPort {
			t.Errorf("bonsai host port %d collides with managed service %q", BonsaiHostPort, svc)
		}
	}
	// HostPortEnv must emit the bonsai var so its compose resolves.
	want := EnvBonsaiHostPort + "=8210"
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestFrigateHostPortRegistered pins the nvr camera-NVR module's Frigate web
// UI/API host port (aceteam-ai/citadel-cli#597). Like claudecode/meeting/
// gotenberg, the nvr module's compose lives in citadel-services (not the embedded
// ServiceMap), so this registry -- and this test -- is the only thing that stops
// a future module from hardcoding over 8212. The registry KEY is the module name
// "nvr" while the env var is spelled CITADEL_FRIGATE_HOST_PORT (the container it
// maps to), the same key/env split as meeting.
func TestFrigateHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["nvr"]
	if !ok || got != FrigateHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "nvr", got, ok, FrigateHostPort)
	}
	if _, ok := serviceHostPortEnv["nvr"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "nvr")
	}
	if FrigateHostPort >= AppsPortRangeStart && FrigateHostPort <= AppsPortRangeEnd {
		t.Errorf("frigate host port %d sits inside the apps auto-allocation range %d-%d", FrigateHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[FrigateHostPort]; taken {
		t.Errorf("frigate host port %d collides with reserved citadel port %q", FrigateHostPort, name)
	}
	// 8211 is kokoro's; frigate must be the distinct next slot.
	if FrigateHostPort == TTSHostPort {
		t.Errorf("FrigateHostPort %d collides with TTSHostPort; 8211 is taken, frigate must be the next free slot", FrigateHostPort)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "nvr" && port == FrigateHostPort {
			t.Errorf("frigate host port %d collides with managed service %q", FrigateHostPort, svc)
		}
	}
	// HostPortEnv must emit the frigate var so the module compose resolves.
	want := EnvFrigateHostPort + "=8212"
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
	// The wyze-bridge host-net RTSP port must be reserved (frigate depends on it,
	// and it is bound directly on the host like the LiveKit SFU ports).
	if name, ok := ReservedCitadelPorts[WyzeBridgeRTSPPort]; !ok || name != "wyze-bridge-rtsp" {
		t.Errorf("ReservedCitadelPorts[%d] = %q (present=%v), want wyze-bridge-rtsp", WyzeBridgeRTSPPort, name, ok)
	}
}

// TestTTSHostPortRegistered pins the kokoro TTS service's host port (Kokoro-82M,
// the synthesis counterpart to the whisper transcribe sidecar). Like bonsai it
// is an embedded ServiceMap compose, so its .yml defers the host publish to
// CITADEL_TTS_HOST_PORT and this registry must resolve it. The registry KEY is
// "kokoro" (the implementation name / ServiceMap key), while the env var is
// spelled for the generic engine (tts): the same key/env split as meeting.
func TestTTSHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["kokoro"]
	if !ok || got != TTSHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "kokoro", got, ok, TTSHostPort)
	}
	if _, ok := serviceHostPortEnv["kokoro"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "kokoro")
	}
	// 8210 is bonsai's; kokoro must be the distinct next slot, not a re-use.
	if TTSHostPort == BonsaiHostPort {
		t.Errorf("TTSHostPort %d collides with BonsaiHostPort; 8210 is taken, kokoro must be the next free slot", TTSHostPort)
	}
	if TTSHostPort >= AppsPortRangeStart && TTSHostPort <= AppsPortRangeEnd {
		t.Errorf("kokoro host port %d sits inside the apps auto-allocation range %d-%d", TTSHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[TTSHostPort]; taken {
		t.Errorf("kokoro host port %d collides with reserved citadel port %q", TTSHostPort, name)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "kokoro" && port == TTSHostPort {
			t.Errorf("kokoro host port %d collides with managed service %q", TTSHostPort, svc)
		}
	}
	// HostPortEnv must emit the tts var so its compose resolves.
	want := EnvTTSHostPort + "=8211"
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestOmniVoiceHostPortRegistered pins the omnivoice TTS service's host port
// (k2-fsa/OmniVoice, served by the citadel inference server -- citadel-cli#1007).
// Like bonsai/kokoro/unlimited-ocr it is an embedded ServiceMap compose, so its
// .yml defers the host publish to CITADEL_OMNIVOICE_HOST_PORT and this registry
// must resolve it. The registry KEY is "omnivoice" (the implementation name /
// ServiceMap key), the same key/env split kokoro uses for the generic `tts`
// engine name.
func TestOmniVoiceHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["omnivoice"]
	if !ok || got != OmniVoiceHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "omnivoice", got, ok, OmniVoiceHostPort)
	}
	if _, ok := serviceHostPortEnv["omnivoice"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "omnivoice")
	}
	// 8213 is unlimited-ocr's; omnivoice must be the distinct next slot, not a
	// re-use.
	if OmniVoiceHostPort == UnlimitedOCRHostPort {
		t.Errorf("OmniVoiceHostPort %d collides with UnlimitedOCRHostPort; 8213 is taken, omnivoice must be the next free slot", OmniVoiceHostPort)
	}
	if OmniVoiceHostPort >= AppsPortRangeStart && OmniVoiceHostPort <= AppsPortRangeEnd {
		t.Errorf("omnivoice host port %d sits inside the apps auto-allocation range %d-%d", OmniVoiceHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[OmniVoiceHostPort]; taken {
		t.Errorf("omnivoice host port %d collides with reserved citadel port %q", OmniVoiceHostPort, name)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "omnivoice" && port == OmniVoiceHostPort {
			t.Errorf("omnivoice host port %d collides with managed service %q", OmniVoiceHostPort, svc)
		}
	}
	// HostPortEnv must emit the omnivoice var so its compose resolves.
	want := EnvOmniVoiceHostPort + "=8214"
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestSanottsHostPortRegistered pins the sanotts TTS service's host port
// (ampixa/sanoTTS, served by the citadel inference server -- citadel-cli#1027).
// Like kokoro/omnivoice it is an embedded ServiceMap compose, so its .yml
// defers the host publish to CITADEL_SANOTTS_HOST_PORT and this registry must
// resolve it. The registry KEY is "sanotts" (the implementation name /
// ServiceMap key); the SYNTHESIZE_SPEECH `backend` selector is "sano".
func TestSanottsHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["sanotts"]
	if !ok || got != SanottsHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "sanotts", got, ok, SanottsHostPort)
	}
	if _, ok := serviceHostPortEnv["sanotts"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "sanotts")
	}
	// 8218 is granite-docling's; sanotts must be the distinct next slot, not a
	// re-use.
	if SanottsHostPort == GraniteDoclingHostPort {
		t.Errorf("SanottsHostPort %d collides with GraniteDoclingHostPort; 8218 is taken, sanotts must be the next free slot", SanottsHostPort)
	}
	if SanottsHostPort >= AppsPortRangeStart && SanottsHostPort <= AppsPortRangeEnd {
		t.Errorf("sanotts host port %d sits inside the apps auto-allocation range %d-%d", SanottsHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[SanottsHostPort]; taken {
		t.Errorf("sanotts host port %d collides with reserved citadel port %q", SanottsHostPort, name)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "sanotts" && port == SanottsHostPort {
			t.Errorf("sanotts host port %d collides with managed service %q", SanottsHostPort, svc)
		}
	}
	// HostPortEnv must emit the sanotts var so its compose resolves.
	want := EnvSanottsHostPort + "=8219"
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestResolveVLLMHostPort pins the CITADEL_VLLM_HOST_PORT resolution
// (aceteam-ai/citadel-cli#1076). VLLMHostPort is set from resolveVLLMHostPort()
// at package init, which t.Setenv cannot re-trigger, so the resolver is exercised
// directly. Back-compat: an unset var must yield the historical 8201, and any
// invalid value must fall back to 8201 rather than a broken 0.
func TestResolveVLLMHostPort(t *testing.T) {
	// Baseline: the package-init var must equal the default when the test
	// process was started without the override (CI never sets it).
	if _, set := os.LookupEnv(EnvVLLMHostPort); !set {
		if VLLMHostPort != defaultVLLMHostPort {
			t.Fatalf("VLLMHostPort = %d at init, want default %d with the env var unset", VLLMHostPort, defaultVLLMHostPort)
		}
	}

	t.Run("unset", func(t *testing.T) {
		// Register a restore, then genuinely unset (t.Setenv("") is empty, not unset).
		t.Setenv(EnvVLLMHostPort, "")
		os.Unsetenv(EnvVLLMHostPort)
		if got := resolveVLLMHostPort(); got != defaultVLLMHostPort {
			t.Errorf("resolveVLLMHostPort() unset = %d, want %d", got, defaultVLLMHostPort)
		}
	})

	cases := []struct {
		name string
		val  string
		want int
	}{
		{"empty", "", defaultVLLMHostPort},
		{"zero", "0", defaultVLLMHostPort},
		{"negative", "-1", defaultVLLMHostPort},
		{"non-numeric", "abc", defaultVLLMHostPort},
		{"trailing junk", "58000x", defaultVLLMHostPort},
		{"above max port", "65536", defaultVLLMHostPort},
		{"default value", "8201", 8201},
		{"rm-01 port", "58000", 58000},
		{"max port", "65535", 65535},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvVLLMHostPort, tc.val)
			if got := resolveVLLMHostPort(); got != tc.want {
				t.Errorf("resolveVLLMHostPort(%q) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}
}

// TestResolveVLLMHost pins the CITADEL_VLLM_HOST boundary: only loopback or a
// canonical address assigned to this node may become an engine dial target.
// Invalid input fails closed to the managed engine's IPv4 loopback target.
func TestResolveVLLMHost(t *testing.T) {
	if defaultVLLMHost != "127.0.0.1" {
		t.Fatalf("defaultVLLMHost = %q, want IPv4 loopback", defaultVLLMHost)
	}
	if _, set := os.LookupEnv(EnvVLLMHost); !set && VLLMHost != defaultVLLMHost {
		t.Fatalf("VLLMHost = %q at init, want %q with the env var unset", VLLMHost, defaultVLLMHost)
	}

	local := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}

	tests := []struct {
		name       string
		value      string
		want       string
		configured bool
	}{
		{name: "unset", want: defaultVLLMHost},
		{name: "localhost canonicalizes", value: "localhost", want: defaultVLLMHost, configured: true},
		{name: "IPv4 loopback", value: "127.0.0.2", want: "127.0.0.2", configured: true},
		{name: "IPv6 loopback", value: "::1", want: "::1", configured: true},
		{name: "assigned IPv4", value: "192.0.2.10", want: "192.0.2.10", configured: true},
		{name: "assigned IPv6", value: "2001:db8::10", want: "2001:db8::10", configured: true},
		{name: "hostname rejected", value: "engine.example.com", want: defaultVLLMHost},
		{name: "URL rejected", value: "http://192.0.2.10", want: defaultVLLMHost},
		{name: "path rejected", value: "192.0.2.10/v1", want: defaultVLLMHost},
		{name: "unassigned rejected", value: "192.0.2.11", want: defaultVLLMHost},
		{name: "wildcard rejected", value: "0.0.0.0", want: defaultVLLMHost},
		{name: "multicast rejected", value: "224.0.0.1", want: defaultVLLMHost},
		{name: "link local rejected", value: "169.254.169.254", want: defaultVLLMHost},
		{name: "IPv4 mapped rejected", value: "::ffff:127.0.0.1", want: defaultVLLMHost},
		{name: "noncanonical rejected", value: "127.0.0.01", want: defaultVLLMHost},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, configured := resolveVLLMHostValue(tc.value, local)
			if got != tc.want || configured != tc.configured {
				t.Fatalf("resolveVLLMHostValue(%q) = (%q, %v), want (%q, %v)", tc.value, got, configured, tc.want, tc.configured)
			}
		})
	}
}

// TestDefaultVLLMHostReachesIPv4OnlyListener guards the reason the default is
// an IP literal rather than "localhost": managed vLLM publishes only on IPv4
// loopback. A successful connection here proves the fallback is directly
// usable when no IPv6 listener exists.
func TestDefaultVLLMHostReachesIPv4OnlyListener(t *testing.T) {
	listener, err := net.Listen("tcp4", net.JoinHostPort(defaultVLLMHost, "0"))
	if err != nil {
		t.Fatalf("listen on IPv4 loopback: %v", err)
	}
	defer listener.Close()

	host, configured := resolveVLLMHostValue("", nil)
	if configured || host != defaultVLLMHost {
		t.Fatalf("unset host resolved to (%q, %v), want (%q, false)", host, configured, defaultVLLMHost)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)), time.Second)
	if err != nil {
		t.Fatalf("dial IPv4-only vLLM listener via default host: %v", err)
	}
	conn.Close()
}

func TestResolveVLLMHostFailsClosedWhenInterfacesCannotBeListed(t *testing.T) {
	host, configured := resolveVLLMHostValue("192.0.2.10", func() ([]net.Addr, error) {
		return nil, fmt.Errorf("interface lookup failed")
	})
	if host != defaultVLLMHost || configured {
		t.Fatalf("interface failure resolved to (%q, %v), want (%q, false)", host, configured, defaultVLLMHost)
	}
}

// TestVLLMHostPortFlowsToRegistries proves the resolved var (not a stale copy)
// reaches the maps/registries every consumer reads through, so an operator's
// CITADEL_VLLM_HOST_PORT reaches the compose publish, the native probe, and
// advertising in agreement.
func TestVLLMHostPortFlowsToRegistries(t *testing.T) {
	if ServiceHostPorts["vllm"] != VLLMHostPort {
		t.Errorf("ServiceHostPorts[vllm] = %d, want VLLMHostPort %d", ServiceHostPorts["vllm"], VLLMHostPort)
	}
	if InferenceMetricsPorts()["vllm"] != VLLMHostPort {
		t.Errorf("InferenceMetricsPorts()[vllm] = %d, want VLLMHostPort %d", InferenceMetricsPorts()["vllm"], VLLMHostPort)
	}
	if port, ok := ManagedServiceHostPort("vllm"); !ok || port != VLLMHostPort {
		t.Errorf("ManagedServiceHostPort(vllm) = %d (ok=%v), want VLLMHostPort %d", port, ok, VLLMHostPort)
	}
	// HostPortEnv must emit the same value it would inject at `docker compose up`.
	want := fmt.Sprintf("%s=%d", EnvVLLMHostPort, VLLMHostPort)
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestVoiceCloneHostPortRegistered pins the voice-cloning TTS module's host port
// (aceteam-ai/citadel-services#28/#29, the node-side follow-up #1245): it must be
// registered, distinct from every other managed/reserved port, and above the apps
// auto-allocation range. Like gotenberg/hermes/nvr, voice-clone's compose lives in
// citadel-services (not the embedded ServiceMap), so this registry -- and this
// test -- are the only thing stopping a future module from hardcoding over 8215.
func TestVoiceCloneHostPortRegistered(t *testing.T) {
	got, ok := ServiceHostPorts["voice-clone"]
	if !ok || got != VoiceCloneHostPort {
		t.Errorf("ServiceHostPorts[%q] = %d (present=%v), want %d", "voice-clone", got, ok, VoiceCloneHostPort)
	}
	if _, ok := serviceHostPortEnv["voice-clone"]; !ok {
		t.Errorf("serviceHostPortEnv is missing %q; HostPortEnv() will not inject its host port", "voice-clone")
	}
	if VoiceCloneHostPort >= AppsPortRangeStart && VoiceCloneHostPort <= AppsPortRangeEnd {
		t.Errorf("voice-clone host port %d sits inside the apps auto-allocation range %d-%d", VoiceCloneHostPort, AppsPortRangeStart, AppsPortRangeEnd)
	}
	if name, taken := ReservedCitadelPorts[VoiceCloneHostPort]; taken {
		t.Errorf("voice-clone host port %d collides with reserved citadel port %q", VoiceCloneHostPort, name)
	}
	// Pairwise-unique against every other managed service.
	for svc, port := range ServiceHostPorts {
		if svc == "voice-clone" {
			continue
		}
		if port == VoiceCloneHostPort {
			t.Errorf("voice-clone host port collides with managed service %q (%d)", svc, port)
		}
	}
	// HostPortEnv must emit the voice-clone var so a compose that defers to it
	// resolves.
	want := fmt.Sprintf("%s=%d", EnvVoiceCloneHostPort, VoiceCloneHostPort)
	found := false
	for _, kv := range HostPortEnv() {
		if kv == want {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("HostPortEnv() did not emit %q", want)
	}
}

// TestModelHostPortReserved pins the local model host's preferred port: it is
// citadel's own listener, so no module or dynamic allocation may take it.
func TestModelHostPortReserved(t *testing.T) {
	if ModelHostPort != 8220 {
		t.Errorf("ModelHostPort = %d; agent apps are configured with 8220", ModelHostPort)
	}
	if _, ok := ClaimedHostPorts()[ModelHostPort]; !ok {
		t.Error("ModelHostPort is not claimed")
	}
	for svc, port := range ServiceHostPorts {
		if port == ModelHostPort {
			t.Errorf("ModelHostPort collides with managed service %q", svc)
		}
	}
}
