package serviceborrow

import (
	"strconv"
	"strings"
)

// Wire contract shared by the requester client and the serving gateway route.
//
// Routes (served on the peer gateway's mesh VPN listener, under one namespace so
// the gateway can always-allow the prefix in categoryForPath and hand sole
// gating to the borrow gate — exactly as /cache/ does):
//
//	GET  /borrow/<kind>/identity  -> Advertisement JSON (gated)
//	POST /borrow/<kind>/<subpath> -> proxied to the loopback service (gated),
//	                                 with a signed serving receipt + work record
const (
	// RoutePrefix is the borrow route namespace.
	RoutePrefix = "/borrow/"

	// HeaderJobID carries the per-borrow-call unique job id from requester to
	// peer. It becomes the serving receipt's JobID AND one entry in the
	// requester's receipt lineage, so the two ledgers reference the same unit of
	// work by id. It MUST be unique per call (see MintJobID): a FILE_INDEX job
	// that makes 100 embedding borrows must send 100 distinct ids, or the
	// serving ledger (INSERT OR IGNORE on job_id) collapses them to one row.
	HeaderJobID = "X-Borrow-Job-Id"
	// HeaderServingNodeID is the serving receipt's node_id, echoed to the
	// requester so its usage record's delegated_node_id == the serving receipt's
	// node_id (joinable with no translation).
	HeaderServingNodeID = "X-Borrow-Serving-Node-Id"
	// HeaderReceiptID is an identifier for the signed serving receipt, echoed so
	// the requester can carry it in its usage record's receipt_ids.
	HeaderReceiptID = "X-Borrow-Receipt-Id"

	// HeaderPriority carries the caller's self-declared request class. The only
	// recognised value is PriorityBatch. A caller can only lower its own
	// priority with it: an unmarked request is served exactly as before, so the
	// header is a courtesy signal, never a credential.
	HeaderPriority = "X-Citadel-Priority"
	// PriorityBatch marks lowest-priority background work (backfill, digests).
	// A serving gateway sheds batch-class requests first: it answers 429 with
	// Retry-After and HeaderQueueDepth while other work is in flight.
	PriorityBatch = "batch"
	// HeaderQueueDepth reports how many requests the serving gateway had in
	// flight when it admitted or shed this one. A batch caller paces its next
	// request on it.
	HeaderQueueDepth = "X-Citadel-Queue-Depth"

	// maxJobIDLen bounds the job id. It becomes a signed receipt field, so it
	// must also contain no newline (aep refuses to sign newlines).
	maxJobIDLen = 256
)

// IdentityPath is the advertisement route for a service kind.
func IdentityPath(kind string) string { return RoutePrefix + kind + "/identity" }

// ValidJobID reports whether s is a usable per-borrow-call job id: non-empty,
// bounded, and free of newline/carriage-return and other control characters (it
// is signed into an AEP receipt's JobID field, which refuses newlines). The
// serving side rejects a request whose job id fails this, rather than minting a
// server-side id the requester's ledger can never see.
func ValidJobID(s string) bool {
	if s == "" || len(s) > maxJobIDLen {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// MintJobID derives a per-borrow-call job id from the requester's originating
// job id and a per-call sequence number: "<originating>.<seq>". Lineage stays
// human-readable (the originating id is the prefix) while every call is unique,
// which keeps both ledgers' counts matching. originating is trimmed; a blank
// originating yields "borrow.<seq>" so the id is still valid and unique.
func MintJobID(originating string, seq int) string {
	originating = strings.TrimSpace(originating)
	if originating == "" {
		originating = "borrow"
	}
	return originating + "." + strconv.Itoa(seq)
}

// IsBatchPriority reports whether a HeaderPriority value marks batch class.
func IsBatchPriority(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), PriorityBatch)
}
