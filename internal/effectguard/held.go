package effectguard

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"
)

// HeldRequest identifies a request paused by the browser. It never contains
// headers, URL paths, or submitted values.
type HeldRequest struct {
	EffectID  string    `json:"effect_id"`
	Summary   Summary   `json:"summary"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ViewerHeldRequest adds bounded form field names to one attached viewer
// offer. Status and audit continue to use HeldRequest without these names.
type ViewerHeldRequest struct {
	HeldRequest
	FormFieldNames []string `json:"form_field_names,omitempty"`
}

// PausedRequest is the CDP handle needed to resolve one paused request. The
// request bytes remain in the browser, not in this table.
type PausedRequest struct {
	SessionID string
	RequestID string
}

type heldEntry struct {
	public     HeldRequest
	fieldNames []string
	// approval is the viewer-only presentation. It leaves this table only
	// through Approvals and is dropped with the entry.
	approval   Approval
	paused     PausedRequest
	generation uint64
}

// HeldTable bounds pending effects for one browser session. A generation
// change, expiration, or shutdown removes the capability to continue them.
type HeldTable struct {
	mu      sync.Mutex
	key     [32]byte
	session string
	entries map[string]heldEntry
}

const MaxHeldRequests = 8

var ErrHeldUnavailable = errors.New("held browser effect is unavailable or expired")
var ErrHeldCapacity = errors.New("too many held browser effects")

func NewHeldTable(session string) (*HeldTable, error) {
	t := &HeldTable{session: session, entries: make(map[string]heldEntry)}
	if _, err := rand.Read(t.key[:]); err != nil {
		return nil, err
	}
	return t, nil
}

// Hold records a browser-paused request. Only origin-level metadata is exposed
// in status. An opaque HMAC capability binds the browser request handle and
// observed metadata without retaining a URL or body in this table.
func (t *HeldTable) Hold(p PausedRequest, facts RequestFacts, body []byte, generation uint64, now time.Time, attributed bool) (HeldRequest, error) {
	if p.SessionID == "" || p.RequestID == "" || generation == 0 || Classify(facts) != Hold {
		return HeldRequest{}, ErrHeldUnavailable
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return HeldRequest{}, err
	}
	expiry := 30 * time.Second
	if attributed {
		expiry = 5 * time.Minute
	}
	fingerprint := Fingerprint(t.key, t.session, p.RequestID, generation, facts.Method, facts.URL, body)
	mac := hmac.New(sha256.New, t.key[:])
	_, _ = mac.Write(id[:])
	_, _ = mac.Write(fingerprint[:])
	effectID := hex.EncodeToString(mac.Sum(nil)[:16])
	approval := BuildApproval(facts, body)
	approval.EffectID, approval.ExpiresAt = effectID, now.Add(expiry)
	entry := heldEntry{
		public:     HeldRequest{EffectID: effectID, Summary: Summarize(facts), ExpiresAt: now.Add(expiry)},
		approval:   approval,
		fieldNames: previewFormFieldNames(facts.ContentType, body),
		paused:     p,
		generation: generation,
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= MaxHeldRequests {
		return HeldRequest{}, ErrHeldCapacity
	}
	t.entries[entry.public.EffectID] = entry
	return entry.public, nil
}

// Decide consumes a capability once. The caller must still check session
// ownership and browser health before sending Fetch.continueRequest.
func (t *HeldTable) Decide(id string, generation uint64, now time.Time) (PausedRequest, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[id]
	if !ok || generation != e.generation || !now.Before(e.public.ExpiresAt) {
		return PausedRequest{}, ErrHeldUnavailable
	}
	delete(t.entries, id)
	return e.paused, nil
}

// Expire removes timed-out requests so the watcher can fail them in CDP.
func (t *HeldTable) Expire(now time.Time) []PausedRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []PausedRequest
	for id, e := range t.entries {
		if !now.Before(e.public.ExpiresAt) {
			out = append(out, e.paused)
			delete(t.entries, id)
		}
	}
	return out
}

// Drain removes every pending effect on stop, ownership loss, or watcher loss.
func (t *HeldTable) Drain() []PausedRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]PausedRequest, 0, len(t.entries))
	for id, e := range t.entries {
		out = append(out, e.paused)
		delete(t.entries, id)
	}
	return out
}

func (t *HeldTable) List(now time.Time) []HeldRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]HeldRequest, 0, len(t.entries))
	for _, e := range t.entries {
		if now.Before(e.public.ExpiresAt) {
			out = append(out, e.public)
		}
	}
	return out
}

// Approvals returns the viewer-only presentation of every live held request
// of the current browser generation, soonest expiry first. Callers must deliver it only to an attached viewer and
// must not log, audit or store it.
func (t *HeldTable) Approvals(now time.Time, generation uint64) []Approval {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Approval, 0, len(t.entries))
	for _, e := range t.entries {
		if generation == e.generation && now.Before(e.public.ExpiresAt) {
			out = append(out, e.approval)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ExpiresAt.Equal(out[j].ExpiresAt) {
			return out[i].ExpiresAt.Before(out[j].ExpiresAt)
		}
		return out[i].EffectID < out[j].EffectID
	})
	return out
}

// ViewerList returns only current-generation offers for the attached viewer.
// The names are stored with the held request and disappear on every path that
// removes that request, including decision, expiry and drain.
func (t *HeldTable) ViewerList(now time.Time, generation uint64) []ViewerHeldRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]ViewerHeldRequest, 0, len(t.entries))
	for _, e := range t.entries {
		if generation == e.generation && now.Before(e.public.ExpiresAt) {
			out = append(out, ViewerHeldRequest{
				HeldRequest: e.public, FormFieldNames: append([]string(nil), e.fieldNames...),
			})
		}
	}
	return out
}
