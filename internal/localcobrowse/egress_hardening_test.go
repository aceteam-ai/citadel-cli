package localcobrowse

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A read whose page address cannot be checked is refused, not allowed.
func TestReadRefusedWhenPageStateFails(t *testing.T) {
	svc, fb, _ := newTestService(t, nil)
	st, err := svc.Start(ctx, "http://a.test/", "g", "")
	if err != nil {
		t.Fatal(err)
	}
	cdp := errors.New("cdp gone")
	fb.mu.Lock()
	fb.pageStateErr = cdp
	fb.mu.Unlock()
	if _, err := svc.Extract(ctx, st.SessionID, "body", nil, 100, "g"); !errors.Is(err, cdp) {
		t.Fatalf("extract with an unreadable page: %v, want the page-state error", err)
	}
	if _, err := svc.Screenshot(ctx, st.SessionID, "g"); !errors.Is(err, cdp) {
		t.Fatalf("screenshot with an unreadable page: %v, want the page-state error", err)
	}
	fb.mu.Lock()
	fb.pageStateErr = nil
	fb.mu.Unlock()
	if _, err := svc.Extract(ctx, st.SessionID, "body", nil, 100, "g"); err != nil {
		t.Fatalf("extract once the page reads again: %v", err)
	}
}

// refuseScheme refuses anything that is not http(s), as the real filter does.
func refuseScheme(_ context.Context, u string) error {
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return nil
	}
	return refusal{errors.New("scheme refused")}
}

// A failed load lands on the browser's error page. That is reported as a
// failed load, not as a redirect to a refused address.
func TestFailedLoadHasItsOwnMessage(t *testing.T) {
	svc, fb, _ := newTestService(t, func(c *Config) { c.URLPolicy = refuseScheme })
	fb.startLandsOn = "chrome-error://chromewebdata/"
	_, err := svc.Start(ctx, "http://a.test/", "g", "")
	if !errors.Is(err, ErrPageLoadFailed) {
		t.Fatalf("start that failed to load: %v, want ErrPageLoadFailed", err)
	}
	if strings.Contains(err.Error(), "redirected") {
		t.Fatalf("a failed load is reported as a redirect: %v", err)
	}

	svc, fb, _ = newTestService(t, func(c *Config) { c.URLPolicy = refuseScheme })
	fb.startLandsOn = "file:///etc/hosts"
	_, err = svc.Start(ctx, "http://a.test/", "g", "")
	if err == nil || errors.Is(err, ErrPageLoadFailed) || !strings.Contains(err.Error(), "redirected to a refused address") {
		t.Fatalf("start that redirected to a refused address: %v", err)
	}
}

func TestLandingErrorKeepsThePolicyError(t *testing.T) {
	base := errors.New("policy")
	if err := landingError("CHROME-ERROR://chromewebdata/", "refused", "closed", base); !errors.Is(err, ErrPageLoadFailed) || !errors.Is(err, base) {
		t.Fatalf("error page: %v", err)
	}
	if err := landingError("http://10.0.0.1/", "refused", "closed", base); errors.Is(err, ErrPageLoadFailed) || !errors.Is(err, base) {
		t.Fatalf("refused address: %v", err)
	}
}
