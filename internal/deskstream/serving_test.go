package deskstream

import "testing"

// TestServingTracksRunningServers pins citadel-cli#2440: Serving is true only
// while a stream server in this process is running, so the heartbeat never
// advertises H.264 with nothing listening.
func TestServingTracksRunningServers(t *testing.T) {
	if Serving() {
		t.Fatal("Serving() true before any server started")
	}
	s := NewServer(Config{Host: "127.0.0.1", Port: 1})
	s.SetSilent()
	// Bypass the ffmpeg probe: the test needs a listener, not an encoder.
	s.encoderOnce.Do(func() { s.selectedEncoder = EncoderSoftware })
	s.port = 0
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !Serving() {
		t.Fatal("Serving() false while a server runs")
	}
	if err := s.Start(); err == nil {
		t.Fatal("second Start should fail")
	}
	s.Stop()
	if Serving() {
		t.Fatal("Serving() true after Stop")
	}
	s.Stop()
	if Serving() {
		t.Fatal("a repeated Stop must not drive the count negative or positive")
	}
}

// TestServingFalseWhenStartFails covers a failed Start (no encoder): the
// server never counts as live.
func TestServingFalseWhenStartFails(t *testing.T) {
	s := NewServer(Config{})
	s.SetSilent()
	s.encoderOnce.Do(func() { s.encoderErr = errNoEncoderForTest })
	if err := s.Start(); err == nil {
		t.Fatal("Start should fail without an encoder")
	}
	if Serving() {
		t.Fatal("Serving() true after a failed Start")
	}
}

type testErr string

func (e testErr) Error() string { return string(e) }

const errNoEncoderForTest = testErr("no encoder")

// TestGatewayOnlyServerCountsSeparately pins citadel-cli#501: a work-mode
// server reached only through the gateway route must light GatewayServing and
// never Serving, which tells clients a raw mesh listener exists.
func TestGatewayOnlyServerCountsSeparately(t *testing.T) {
	if Serving() || GatewayServing() {
		t.Fatal("a server counted as live before any started")
	}
	s := NewServer(Config{Host: "127.0.0.1", GatewayOnly: true})
	s.SetSilent()
	s.encoderOnce.Do(func() { s.selectedEncoder = EncoderSoftware })
	s.port = 0
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !GatewayServing() {
		t.Fatal("GatewayServing() false while a gateway-only server runs")
	}
	if Serving() {
		t.Fatal("Serving() true for a gateway-only server")
	}
	s.Stop()
	if GatewayServing() || Serving() {
		t.Fatal("a server counted as live after Stop")
	}
}
