package localcobrowse

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// A start that loads a page counts toward the owner-wide page-load budget, so
// it must be refused at the cap: a start/stop loop must not load pages without
// limit (citadel-cli#1583).
func TestStartRefusedAtPageLoadBudget(t *testing.T) {
	svc, fb, _ := newTestService(t, func(c *Config) { c.NavigationsPerHour = 2 })
	st, err := svc.Start(ctx, "http://one.test/", "g", "") // 1 page load
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.ApproveDomain(st.SessionID, "two.test", 0)
	if _, err := svc.Navigate(ctx, st.SessionID, "http://two.test/", "g"); err != nil {
		t.Fatal(err) // 2 page loads
	}

	// The budget is full: a start that loads a page is refused and launches no
	// browser, so the loop cannot run.
	before := len(fb.sessions)
	if _, err := svc.Start(ctx, "http://three.test/", "g", ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("start at the cap: %v", err)
	}
	if len(fb.sessions) != before {
		t.Fatalf("a refused start launched a browser: %d sessions", len(fb.sessions))
	}

	// A start that loads no page still works at the cap.
	b, err := svc.Start(ctx, "", "g", "")
	if err != nil {
		t.Fatalf("about:blank start at the cap: %v", err)
	}
	_ = svc.Stop(ctx, b.SessionID)
}

// A click that navigates loads a page like any other navigation, so it must be
// refused at the cap instead of running up to the write rate (citadel-cli#1583).
func TestNavigatingClickRefusedAtPageLoadBudget(t *testing.T) {
	svc, fb, _ := newTestService(t, func(c *Config) { c.NavigationsPerHour = 2 })
	st, err := svc.Start(ctx, "http://one.test/", "g", "") // 1 page load
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.ApproveDomain(st.SessionID, "one.test", 0)
	fb.target = &platform.TargetInfo{
		Resolved: true, Tag: "a", Name: "next",
		Href: "http://one.test/next", PageURL: "http://one.test/", Actionable: true,
	}
	fb.clickNavigatesTo = "http://one.test/next"
	if _, err := svc.Click(ctx, st.SessionID, "a", nil, nil, "g"); err != nil {
		t.Fatal(err) // 2 page loads
	}

	calls := len(fb.calls)
	if _, err := svc.Click(ctx, st.SessionID, "a", nil, nil, "g"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("navigating click at the cap: %v", err)
	}
	if len(fb.calls) != calls {
		t.Fatalf("a refused click reached the browser: %v", fb.calls[calls:])
	}
}

// A click classified as a fill can still navigate through page script, which
// loads a page like any other navigation. At the cap it must be refused before
// the input goes out (citadel-cli#2370).
func TestScriptedNavigationRefusedAtPageLoadBudget(t *testing.T) {
	svc, fb, _ := newTestService(t, func(c *Config) { c.NavigationsPerHour = 2 })
	st, err := svc.Start(ctx, "http://one.test/", "g", "") // 1 page load
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.ApproveDomain(st.SessionID, "one.test", 0)
	_ = svc.ApproveDomain(st.SessionID, "two.test", 0)
	if _, err := svc.Navigate(ctx, st.SessionID, "http://two.test/", "g"); err != nil {
		t.Fatal(err) // 2 page loads
	}

	// The target reads as a plain element (a fill), but the page script
	// navigates when it is clicked.
	fb.target = &platform.TargetInfo{Resolved: true, Tag: "div"}
	fb.clickNavigatesTo = "http://two.test/next"
	calls := len(fb.calls)
	if _, err := svc.Click(ctx, st.SessionID, "#x", nil, nil, "g"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("a fill click that navigates at the cap: %v", err)
	}
	if len(fb.calls) != calls {
		t.Fatalf("a refused click reached the browser: %v", fb.calls[calls:])
	}
}

// A write that reserves a page-load slot but stays on the page must give the
// slot back, so it does not use up the owner's budget (citadel-cli#2370).
func TestNonNavigatingWriteReleasesPageLoadReservation(t *testing.T) {
	svc, fb, _ := newTestService(t, func(c *Config) { c.NavigationsPerHour = 2 })
	st, err := svc.Start(ctx, "http://one.test/", "g", "") // 1 page load
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.ApproveDomain(st.SessionID, "one.test", 0)
	_ = svc.ApproveDomain(st.SessionID, "two.test", 0)
	fb.target = &platform.TargetInfo{Resolved: true, Tag: "div"}
	if _, err := svc.Click(ctx, st.SessionID, "#x", nil, nil, "g"); err != nil {
		t.Fatal(err)
	}
	// The click did not navigate, so the second page load is still available.
	if _, err := svc.Navigate(ctx, st.SessionID, "http://two.test/", "g"); err != nil {
		t.Fatalf("navigate after a fill click: %v", err)
	}
}

// The page-load budget is shared by every session, so actions that run at the
// same time must not all pass the cap check and then load a page each. The
// budget is reserved under the lock before dispatch (citadel-cli#2370).
func TestParallelWritesCannotExceedPageLoadBudget(t *testing.T) {
	const cap, agents = 3, 8
	svc, fb, _ := newTestService(t, func(c *Config) {
		c.NavigationsPerHour = cap
		c.MaxSessions = agents
	})
	ids := make([]string, agents)
	for i := range ids {
		st, err := svc.Start(ctx, "", "g", "") // about:blank loads no page
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = st.SessionID
		for _, d := range []string{"about:blank", "one.test"} {
			if err := svc.ApproveDomain(st.SessionID, d, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	fb.target = &platform.TargetInfo{Resolved: true, Tag: "div"}
	fb.clickNavigatesTo = "http://one.test/next"

	start := make(chan struct{})
	errs := make(chan error, agents)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			_, err := svc.Click(ctx, id, "#x", nil, nil, "g")
			errs <- err
		}(id)
	}
	close(start)
	wg.Wait()
	close(errs)

	loaded := 0
	for err := range errs {
		if err == nil {
			loaded++
			continue
		}
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("parallel click: %v", err)
		}
	}
	if loaded != cap {
		t.Fatalf("%d parallel clicks loaded pages, cap is %d", loaded, cap)
	}
}

// A resume must not take the browser back from the user whose handover is
// under way: the check that the user is not driving and the resume are one
// step (citadel-cli#1583).
func TestResumeWaitsForTheUsersHandover(t *testing.T) {
	svc, fb, _ := newTestService(t, nil)
	st, err := svc.Start(ctx, "", "g", "")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	fb.preHandoff = func() { close(started); <-release }
	takeErr := make(chan error, 1)
	go func() { takeErr <- svc.HumanTakeControl(st.SessionID) }()
	<-started

	resumeErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := svc.Resume(ctx, st.SessionID)
		resumeErr <- err
	}()
	select {
	case <-done:
		close(release)
		<-takeErr
		t.Fatal("the resume ran while the user was taking control")
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	if err := <-takeErr; err != nil {
		t.Fatalf("take control: %v", err)
	}
	<-done
	if err := <-resumeErr; !errors.Is(err, ErrOnlyUserHandsBack) {
		t.Fatalf("resume after the user took control: %v", err)
	}
}
