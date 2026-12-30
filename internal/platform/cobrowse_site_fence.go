// The expected_site fence (citadel-cli#2655): type, select, key and scroll can
// name the site they were approved for, and the node compares it with the page's
// own site right before the input. Without it, a redirect between the caller's
// check and the action lands the input on another site.
package platform

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// WriteSiteFenceV1 is the capability value reported in status: type, select,
// key and scroll accept expected_site and refuse unless the page is on it.
const WriteSiteFenceV1 = "expected_site_v1"

// ErrExpectedSiteInvalid refuses an expected_site that is not a site key, so a
// caller that sends an empty or malformed one never runs unfenced.
var ErrExpectedSiteInvalid = errors.New("expected_site must be a site key such as https://example.com")

// treeOnSite reads the page's URL from a Page.getFrameTree result, which the
// browser owns and page script cannot change, and refuses unless it is on site.
// The page is always the top document, also for an action inside an iframe. An
// empty site is no fence. The URL is never put in an error or a log.
func treeOnSite(tree map[string]any, site string) error {
	if site == "" {
		return nil
	}
	pageURL, _ := frameURLFromTree(tree, rootFrameID(tree))
	pageURL, _, _ = strings.Cut(pageURL, "#")
	if !browserurl.OnSite(pageURL, site) {
		return ErrTargetChanged
	}
	return nil
}

// checkSite is treeOnSite over a fresh read on the action's own page
// connection. A page that cannot be read is refused like a page on another site.
func checkSite(c cdpCaller, site string) error {
	if site == "" {
		return nil
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return ErrTargetChanged
	}
	return treeOnSite(tree, site)
}

// siteFence is the last step before an input event: the page's site, then the
// live driver again, because a human can take control during the site read.
func (r *actionRun) siteFence() error {
	if r.site == "" {
		return nil
	}
	if err := checkSite(r.conn, r.site); err != nil {
		return err
	}
	return r.s.driverFence(r.p)
}

// offSiteRefusal turns an edit that failed before any text or key was sent into
// ErrTargetChanged when the page has left the site. A redirect can land inside
// one of the edit's own steps, which then fails with an error of its own.
func (r *actionRun) offSiteRefusal(err error) error {
	if err == nil || r.site == "" || isActionRefusal(err) || errors.Is(err, errNativeDialog) ||
		r.eff.TypedLength > 0 || r.eff.ClearedUnconfirmed || r.ctx.Err() != nil {
		return err
	}
	if checkSite(r.conn, r.site) != nil {
		return ErrTargetChanged
	}
	return err
}

// SelectOnSite is SelectFrame with an expected site; an empty site is no fence.
// With one, the option is set from an isolated world created before the site is
// read. That world dies with its document, so a page that navigates after the
// read is never changed.
func (m *CobrowseSessionManager) SelectOnSite(id, frame, selector, value, label, site string) (SelectResult, error) {
	if frame == "" && site == "" {
		return m.Select(id, selector, value, label)
	}
	if err := validateActionFrame(frame); err != nil {
		return SelectResult{}, err
	}
	s, err := m.sessionForEffectAction(id)
	if err != nil {
		return SelectResult{}, err
	}
	p, err := s.pinAction()
	if err != nil {
		return SelectResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := openCDPConn(ctx, p)
	if err != nil {
		return SelectResult{}, err
	}
	defer conn.Close()
	if err := checkSite(conn, site); err != nil {
		return SelectResult{}, err
	}
	frameRef, err := prepareActionFrame(conn, frame)
	if err != nil {
		return SelectResult{}, err
	}
	if err := p.check(); err != nil {
		return SelectResult{}, err
	}
	if site != "" {
		if err := checkSite(conn, site); err != nil {
			return SelectResult{}, err
		}
		if err := s.driverFence(p); err != nil {
			return SelectResult{}, err
		}
	}
	result, err := evaluateOn(frameCaller{conn, frameRef.contextID}, selectExpression(selector, value, label), false)
	if err != nil {
		if site != "" && strings.Contains(err.Error(), "Cannot find context") {
			return SelectResult{}, ErrTargetChanged // the document is gone; nothing ran
		}
		return SelectResult{}, err
	}
	if frame != "" {
		if err := frameRef.check(conn); err != nil {
			return SelectResult{}, err
		}
		if err := p.check(); err != nil {
			return SelectResult{}, err
		}
	}
	return decodeSelectResult(result)
}
