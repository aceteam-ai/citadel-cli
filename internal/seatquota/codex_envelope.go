package seatquota

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const codexQuotaReadMethod = "account/rateLimits/read"

// CodexQuotaRead correlates one supplied string-ID read exchange. It does not
// initialize a process, send a request, establish identity/isolation or prove
// provenance. No production caller exists. Copies share the single-use state.
type CodexQuotaRead struct {
	state *quotaReadState
}

type quotaReadState struct {
	mu               sync.Mutex
	seat, id         string
	issued, finished bool
}

func (CodexQuotaRead) String() string               { return "supplied quota exchange (redacted)" }
func (CodexQuotaRead) GoString() string             { return "supplied quota exchange (redacted)" }
func (CodexQuotaRead) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

// NewCodexQuotaRead binds a supplied seat alias and request ID, each limited to
// 64 ASCII alias characters. Numeric RPC IDs are outside this candidate subset.
// Aliases are content, not trusted identity. The caller must use a fresh ID for
// every exchange within one initialized, isolated transport incarnation.
func NewCodexQuotaRead(seat, requestID string) (*CodexQuotaRead, error) {
	if !seatPattern.MatchString(seat) || !seatPattern.MatchString(requestID) {
		return nil, ErrInput
	}
	return &CodexQuotaRead{state: &quotaReadState{seat: strings.Clone(seat), id: strings.Clone(requestID)}}, nil
}

// Request returns owned JSON bytes once. It has no method or parameter input:
// only the quota read is representable. Reset-credit details and optional
// reserve support are explicitly disabled in this supported 0.163.0 subset.
// Returning bytes is not proof of delivery. A failed write needs a new exchange.
func (x *CodexQuotaRead) Request() ([]byte, error) {
	if x == nil || x.state == nil {
		return nil, ErrInput
	}
	s := x.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issued || s.finished || !CollectionMethodAllowed(codexQuotaReadMethod) {
		return nil, ErrInput
	}
	s.issued = true
	request := struct {
		ID     string `json:"id"`
		Method string `json:"method"`
		Params struct {
			ExcludeResetCreditDetails bool `json:"excludeResetCreditDetails"`
			SupportsLunaReserve       bool `json:"supportsLunaReserve"`
		} `json:"params"`
	}{ID: s.id, Method: codexQuotaReadMethod}
	request.Params.ExcludeResetCreditDetails = true
	return json.Marshal(request)
}

// Complete consumes an issued exchange once, including malformed/unmatched
// replies. A future transport must demultiplex other messages before calling.
// Only the correlated result object reaches Codex with source vendor_read;
// errors never become zero allowance, retries, fallback reads or diagnostics.
// Receipt time is caller-supplied, not an authenticated freshness assertion.
func (x *CodexQuotaRead) Complete(raw []byte, observed time.Time) ([]Observation, error) {
	if x == nil || x.state == nil {
		return nil, ErrInput
	}
	s := x.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.issued || s.finished {
		return nil, ErrInput
	}
	s.finished = true
	frame, err := quotaEnvelope(raw)
	if err != nil || len(frame) != 2 || !quotaObject(frame["result"]) {
		return nil, ErrInput
	}
	var id string
	if json.Unmarshal(frame["id"], &id) != nil || id != s.id {
		return nil, ErrInput
	}
	return Codex(frame["result"], s.seat, VendorRead, observed)
}

// CodexQuotaPush projects only the supported quota notification envelope. It
// accepts no RPC response or action request. The supplied seat and transport
// provenance still need independent identity/isolation checks before live use.
func CodexQuotaPush(raw []byte, seat string, observed time.Time) ([]Observation, error) {
	frame, err := quotaEnvelope(raw)
	if err != nil || len(frame) != 2 || !quotaObject(frame["params"]) {
		return nil, ErrInput
	}
	var method string
	if json.Unmarshal(frame["method"], &method) != nil || method != "account/rateLimits/updated" {
		return nil, ErrInput
	}
	return Codex(frame["params"], seat, VendorPush, observed)
}

// Envelopes are closed after removing an optional exact JSON-RPC version. The
// existing bounded structural walk also rejects duplicates in optional detail.
// Unknown fields within the result/params remain the projector's responsibility.
func quotaEnvelope(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > MaxInputBytes || !utf8.Valid(raw) {
		return nil, ErrInput
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	budget := 8192
	if checkJSON(d, 0, &budget) != nil {
		return nil, ErrInput
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrInput
	}
	var frame map[string]json.RawMessage
	if json.Unmarshal(raw, &frame) != nil || frame == nil {
		return nil, ErrInput
	}
	if version, exists := frame["jsonrpc"]; exists {
		var value string
		if json.Unmarshal(version, &value) != nil || value != "2.0" {
			return nil, ErrInput
		}
		delete(frame, "jsonrpc")
	}
	return frame, nil
}

func quotaObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}
