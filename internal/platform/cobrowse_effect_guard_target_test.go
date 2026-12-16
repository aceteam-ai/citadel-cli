package platform

import "testing"

func TestBrowserInternalServiceWorkerTarget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		targetType string
		url        string
		want       bool
	}{
		{name: "browser extension worker", targetType: "service_worker", url: "chrome-extension://example/background.js", want: true},
		{name: "page service worker", targetType: "service_worker", url: "https://example.test/sw.js"},
		{name: "page dedicated worker", targetType: "worker", url: "https://example.test/worker.js"},
		{name: "unknown service worker", targetType: "service_worker"},
		{name: "extension page", targetType: "page", url: "chrome-extension://example/page.html"},
		{name: "malformed extension URL", targetType: "service_worker", url: "chrome-extension://"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := browserInternalServiceWorker(tc.targetType, tc.url); got != tc.want {
				t.Fatalf("browserInternalServiceWorker(%q, %q) = %t, want %t", tc.targetType, tc.url, got, tc.want)
			}
		})
	}
}
