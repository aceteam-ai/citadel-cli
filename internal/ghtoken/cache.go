// Package ghtoken holds short-lived GitHub installation tokens for lanes in
// memory only (citadel-cli#1819, first slice).
//
// Cache owns when a lane's token is reused, re-minted or revoked: a token is
// reused until fewer than RefreshBefore of its life remain, then a fresh one
// is minted through the injected Minter; Revoke drops the lane's token from
// memory and asks the Revoker to invalidate it. Nothing here writes a token to
// disk, so a restarted process simply mints again.
//
// The Minter is an interface because the broker's mint route is wired by a
// later slice; GitHubRevoker is the production Revoker.
package ghtoken

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// RefreshBefore is how much remaining life makes a cached token stale.
const RefreshBefore = 10 * time.Minute

// maxLaneLen bounds a lane key so a caller cannot grow the cache with huge keys.
const maxLaneLen = 256

// ErrUnavailable is returned when no usable token can be produced. Callers
// surface it as "github token unavailable" rather than a raw git auth error.
var ErrUnavailable = errors.New("github token unavailable")

// ErrBadLane is returned for an empty or oversized lane key.
var ErrBadLane = errors.New("ghtoken: invalid lane")

// Token is one installation token. Its formatting never prints the secret.
type Token struct {
	Value        string
	ExpiresAt    time.Time
	Repositories []string
}

// String redacts the secret.
func (t Token) String() string {
	return fmt.Sprintf("ghtoken.Token{expires_at=%s repositories=%d value=[redacted]}",
		t.ExpiresAt.UTC().Format(time.RFC3339), len(t.Repositories))
}

// GoString redacts the secret for %#v as well.
func (t Token) GoString() string { return t.String() }

// Minter obtains a fresh token for a lane from the broker.
type Minter interface {
	Mint(ctx context.Context, lane string) (Token, error)
}

// Revoker invalidates a token at GitHub.
type Revoker interface {
	Revoke(ctx context.Context, token string) error
}

// Cache is the in-memory per-lane token store. The zero value is not usable;
// build one with NewCache.
type Cache struct {
	minter  Minter
	revoker Revoker
	now     func() time.Time

	mu    sync.Mutex
	lanes map[string]*laneEntry
}

type laneEntry struct {
	// mu serializes minting for one lane so concurrent callers share a mint.
	mu  sync.Mutex
	tok Token
	ok  bool
	// gone is set by Revoke; a Get that raced it must not mint for a
	// stopped lane.
	gone bool
}

// NewCache builds a cache. now may be nil (time.Now).
func NewCache(m Minter, r Revoker, now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{minter: m, revoker: r, now: now, lanes: map[string]*laneEntry{}}
}

func checkLane(lane string) error {
	if lane == "" || len(lane) > maxLaneLen {
		return ErrBadLane
	}
	return nil
}

func (c *Cache) entry(lane string) *laneEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.lanes[lane]
	if e == nil {
		e = &laneEntry{}
		c.lanes[lane] = e
	}
	return e
}

// fresh reports whether tok has more than RefreshBefore of life left at now.
func fresh(tok Token, now time.Time) bool {
	return tok.ExpiresAt.Sub(now) > RefreshBefore
}

// Get returns the lane's token, minting when none is cached or the cached one
// has RefreshBefore or less of life left. A mint failure, or a minted token
// that is empty or already expired, returns an error wrapping ErrUnavailable;
// the stale token is not served.
func (c *Cache) Get(ctx context.Context, lane string) (Token, error) {
	if err := checkLane(lane); err != nil {
		return Token{}, err
	}
	if c.minter == nil {
		return Token{}, fmt.Errorf("%w: no token broker configured", ErrUnavailable)
	}
	e := c.entry(lane)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gone {
		return Token{}, fmt.Errorf("%w: lane was revoked", ErrUnavailable)
	}
	if e.ok && fresh(e.tok, c.now()) {
		return e.tok, nil
	}
	tok, err := c.minter.Mint(ctx, lane)
	if err != nil {
		return Token{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if tok.Value == "" {
		return Token{}, fmt.Errorf("%w: broker returned an empty token", ErrUnavailable)
	}
	if !tok.ExpiresAt.After(c.now()) {
		return Token{}, fmt.Errorf("%w: broker returned an expired token", ErrUnavailable)
	}
	tok.Repositories = append([]string(nil), tok.Repositories...)
	e.tok, e.ok = tok, true
	return tok, nil
}

// Revoke drops the lane's token from memory and asks GitHub to invalidate
// it. The token is forgotten even when the revoke call fails, so a stopped
// lane never receives it again. A lane with no token is a no-op.
func (c *Cache) Revoke(ctx context.Context, lane string) error {
	if err := checkLane(lane); err != nil {
		return err
	}
	c.mu.Lock()
	e := c.lanes[lane]
	delete(c.lanes, lane)
	c.mu.Unlock()
	if e == nil {
		return nil
	}
	e.mu.Lock()
	tok, ok := e.tok, e.ok
	e.tok, e.ok, e.gone = Token{}, false, true
	e.mu.Unlock()
	if !ok || c.revoker == nil {
		return nil
	}
	if err := c.revoker.Revoke(ctx, tok.Value); err != nil {
		return fmt.Errorf("ghtoken: revoke lane token: %w", err)
	}
	return nil
}

// Lanes lists lanes the cache has served since their last Revoke, for a
// revoke-all on shutdown. Revoking a lane that holds no token is a no-op.
func (c *Cache) Lanes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.lanes))
	for l := range c.lanes {
		out = append(out, l)
	}
	return out
}
