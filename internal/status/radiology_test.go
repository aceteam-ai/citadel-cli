package status

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The synthetic secret must never appear in any heartbeat rendering.
const radiologyTestSecret = "synthetic-secret-do-not-leak"

func radiologyTestServer(t *testing.T, h http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func radiologyPasswordOK() (string, bool, error) { return radiologyTestSecret, true, nil }

func runRadiologyProbe(t *testing.T, port int, pw func() (string, bool, error)) *RadiologyHealth {
	t.Helper()
	m := NewRadiologyMonitor(RadiologyMonitorConfig{Port: port, Password: pw})
	if m.Snapshot() != nil {
		t.Fatal("snapshot before the first probe must be nil")
	}
	m.Reconcile(context.Background())
	h := m.Snapshot()
	if h == nil {
		t.Fatal("no snapshot after Reconcile")
	}
	if h.Bridge.State != RadiologyStateAbsent || h.Bridge.Reason != RadiologyReasonNotInModule {
		t.Errorf("bridge = %+v, want explicit absent", h.Bridge)
	}
	if _, ok := radiologyReasons[h.Orthanc.Reason]; !ok {
		t.Errorf("reason %q is outside the closed set", h.Orthanc.Reason)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{radiologyTestSecret, "127.0.0.1", "orthanc:", "Version", "9.9.9"} {
		if strings.Contains(string(b), forbidden) {
			t.Errorf("heartbeat block carries %q: %s", forbidden, b)
		}
	}
	return h
}

func TestRadiologyProbeHealthyRequiresAuthenticated200(t *testing.T) {
	var sawAuth atomic.Bool
	port := radiologyTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if r.URL.Path != "/system" || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if !ok || user != "orthanc" || pass != radiologyTestSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sawAuth.Store(true)
		_, _ = w.Write([]byte(`{"Name":"synthetic","Version":"9.9.9"}`))
	})
	h := runRadiologyProbe(t, port, radiologyPasswordOK)
	if !sawAuth.Load() {
		t.Fatal("probe did not authenticate")
	}
	if h.Orthanc.State != RadiologyStateHealthy || h.Orthanc.Reason != RadiologyReasonOK {
		t.Fatalf("orthanc = %+v", h.Orthanc)
	}
}

func TestRadiologyProbeFailureReasons(t *testing.T) {
	cases := []struct {
		name   string
		h      http.HandlerFunc
		reason string
	}{
		{"unauthorized", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, RadiologyReasonAuthRejected},
		{"forbidden", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, RadiologyReasonAuthRejected},
		{"server error", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(radiologyTestSecret))
		}, RadiologyReasonHTTPStatus},
		{"oversized", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"Version":"` + strings.Repeat("x", radiologyMaxBody) + `"}`))
		}, RadiologyReasonBodyTooLarge},
		{"not json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, RadiologyReasonInvalidBody},
		{"array", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[1]`)) }, RadiologyReasonInvalidBody},
		{"no version", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"Name":"x"}`)) }, RadiologyReasonInvalidBody},
		{"empty version", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"Version":""}`)) }, RadiologyReasonInvalidBody},
		{"numeric version", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"Version":1}`)) }, RadiologyReasonInvalidBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := runRadiologyProbe(t, radiologyTestServer(t, tc.h), radiologyPasswordOK)
			if h.Orthanc.State != RadiologyStateUnhealthy || h.Orthanc.Reason != tc.reason {
				t.Fatalf("orthanc = %+v, want unhealthy/%s", h.Orthanc, tc.reason)
			}
		})
	}
}

func TestRadiologyProbeNeverFollowsRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	port := radiologyTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/system", http.StatusFound)
	})
	h := runRadiologyProbe(t, port, radiologyPasswordOK)
	if h.Orthanc.Reason != RadiologyReasonRedirectRefused {
		t.Fatalf("orthanc = %+v", h.Orthanc)
	}
	if elsewhere.Load() != 0 {
		t.Fatal("redirect was followed with the credential")
	}
}

func TestRadiologyProbeIgnoresProxyEnvironment(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	port := radiologyTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Version":"1"}`))
	})
	if h := runRadiologyProbe(t, port, radiologyPasswordOK); h.Orthanc.State != RadiologyStateHealthy {
		t.Fatalf("orthanc = %+v", h.Orthanc)
	}
	if proxied.Load() != 0 {
		t.Fatal("probe went through the ambient proxy")
	}
}

func TestRadiologyProbeCredentialUnavailableSendsNothing(t *testing.T) {
	var hits atomic.Int32
	port := radiologyTestServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	for name, pw := range map[string]func() (string, bool, error){
		"missing": func() (string, bool, error) { return "", false, nil },
		"empty":   func() (string, bool, error) { return "", true, nil },
		"error":   func() (string, bool, error) { return "", false, errors.New(radiologyTestSecret) },
		"nil":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := runRadiologyProbe(t, port, pw)
			if h.Orthanc.State != RadiologyStateUnknown || h.Orthanc.Reason != RadiologyReasonCredentialUnavailable {
				t.Fatalf("orthanc = %+v", h.Orthanc)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d requests without a credential", hits.Load())
	}
}

func TestRadiologyProbeUnreachableAndTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if h := runRadiologyProbe(t, closedPort, radiologyPasswordOK); h.Orthanc.Reason != RadiologyReasonUnreachable {
		t.Fatalf("closed port: %+v", h.Orthanc)
	}

	release := make(chan struct{})
	defer close(release)
	port := radiologyTestServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	m := NewRadiologyMonitor(RadiologyMonitorConfig{Port: port, Password: radiologyPasswordOK})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	m.Reconcile(ctx)
	if h := m.Snapshot(); h == nil || h.Orthanc.Reason != RadiologyReasonTimeout {
		t.Fatalf("hung server: %+v", h)
	}
}

func TestRadiologyProbeRefusesNonPinnedAddress(t *testing.T) {
	var dialed atomic.Value
	m := NewRadiologyMonitor(RadiologyMonitorConfig{
		Port:     8216,
		Password: radiologyPasswordOK,
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialed.Store(addr)
			return nil, errors.New("synthetic refusal")
		},
	})
	m.Reconcile(context.Background())
	if got, _ := dialed.Load().(string); got != "127.0.0.1:8216" {
		t.Fatalf("dialed %q, want only the pinned loopback address", got)
	}
	// A request naming another host must never reach the dialer.
	dialed.Store("")
	req, _ := http.NewRequest(http.MethodGet, "http://192.0.2.1:8216/system", nil)
	if _, err := m.client.Do(req); err == nil {
		t.Fatal("non-loopback request succeeded")
	}
	if got, _ := dialed.Load().(string); got != "" {
		t.Fatalf("dialer reached for %q", got)
	}
}

func TestRadiologyReconcileOneInFlight(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	port := radiologyTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		entered <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"Version":"1"}`))
	})
	m := NewRadiologyMonitor(RadiologyMonitorConfig{Port: port, Password: radiologyPasswordOK})
	done := make(chan struct{})
	go func() { m.Reconcile(context.Background()); close(done) }()
	<-entered
	for i := 0; i < 3; i++ {
		m.Reconcile(context.Background()) // returns at once
	}
	close(release)
	<-done
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	if h := m.Snapshot(); h == nil || h.Orthanc.State != RadiologyStateHealthy {
		t.Fatalf("snapshot = %+v", h)
	}
}

func TestRadiologySnapshotIsACopy(t *testing.T) {
	port := radiologyTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Version":"1"}`))
	})
	m := NewRadiologyMonitor(RadiologyMonitorConfig{Port: port, Password: radiologyPasswordOK})
	m.Reconcile(context.Background())
	s := m.Snapshot()
	s.Orthanc.State = "tampered"
	if m.Snapshot().Orthanc.State != RadiologyStateHealthy {
		t.Fatal("snapshot aliases the cached state")
	}
	var nilMonitor *RadiologyMonitor
	if nilMonitor.Snapshot() != nil {
		t.Fatal("nil monitor must report nil")
	}
	nilMonitor.Reconcile(context.Background())
}

func TestNodeStatusRadiologyOmittedWhenNil(t *testing.T) {
	b, err := json.Marshal(&NodeStatus{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"radiology"`) {
		t.Fatalf("radiology must be omitted when nil: %s", b)
	}
}
