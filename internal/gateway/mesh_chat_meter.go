// internal/gateway/mesh_chat_meter.go
//
// Metering of model calls the gateway serves to a verified MESH PEER.
//
// A chat or completion call that arrives from a non-loopback address has been
// admitted by v1AuthMiddleware on a WhoIs-verified identity (same owner, or an
// operator-allowlisted login). It is somebody else using this node's GPU, so it
// must be visible to the platform: exactly one usage record per call, naming the
// verified caller. Same-host (loopback) callers are this node's own processes and
// stay unmetered, as before.
//
// The rule that shapes the code: a call whose usage cannot be recorded is not
// served. Token counts only exist after the response, and a stream is already on
// the wire by then, so "write the record after serving" cannot refuse anything.
// Instead the meter is split in two. Begin runs BEFORE the engine is contacted
// and must durably reserve the record (the cmd adapter does this through
// usage.Store.Reserve); if it fails the caller gets a 503 and the engine never
// sees the request. End runs afterwards and completes the reservation with the
// outcome and token counts. A process that dies between the two leaves a
// reservation the adapter releases at the next start, so the call still shows
// up exactly once (with unknown tokens).
//
// Identity is never read from the request: the verified identity is placed in
// the request context by peerReadMiddleware after the gate passes, and this file
// reads only that. A forwarding header or an Authorization header is not a
// credential here.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MeshChatCall is what the meter learns about a call before it is served.
type MeshChatCall struct {
	// Caller is the verified identity of the peer (from WhoIs, via the gate).
	Caller MeshPeerIdentity
	// Path is the OpenAI-compatible path called (/v1/chat/completions or
	// /v1/completions).
	Path string
	// Model is the model the caller asked for, verbatim.
	Model string
	// RequestBytes is the size of the request body.
	RequestBytes int64
	// Started is when the gateway accepted the call.
	Started time.Time
}

// MeshChatResult is the outcome the meter records once the call has finished.
type MeshChatResult struct {
	// Engine is the local engine that served (or would have served) the call;
	// empty when the model resolved to no engine.
	Engine string
	// HTTPStatus is the status the caller received (0 if none was written).
	HTTPStatus int
	// Success is true for a 2xx response that the caller did not abandon.
	Success bool
	// Err is a short fixed code for a failed call ("http_502",
	// "client_disconnected"); never free text from the engine or the caller.
	Err string
	// PromptTokens/CompletionTokens/TotalTokens come from the engine's own usage
	// object, in the JSON body or the final SSE chunk. UsageReported is false
	// when the engine sent none, so a zero is distinguishable from "unknown".
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	UsageReported    bool
	// Streamed is true when the response was text/event-stream.
	Streamed bool
	// ResponseBytes is the number of body bytes written to the caller.
	ResponseBytes int64
	// Completed is when the call finished.
	Completed time.Time
}

// MeshChatSpan completes one reservation. End is called exactly once.
type MeshChatSpan interface {
	End(MeshChatResult) error
}

// MeshChatMeter reserves the usage record for a served mesh call. Begin must not
// return a nil span with a nil error.
type MeshChatMeter interface {
	Begin(ctx context.Context, call MeshChatCall) (MeshChatSpan, error)
}

// SetMeshChatMeter wires the meter that records calls served to mesh peers. With
// no meter set, a non-loopback call to /v1/chat/completions or /v1/completions is
// refused: serving it would make the call invisible. Must be called before Start.
func (s *Server) SetMeshChatMeter(m MeshChatMeter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meshChatMeter = m
}

type meshCallerKey struct{}

// withMeshCaller attaches the gate-verified identity to the request context.
func withMeshCaller(ctx context.Context, id *MeshPeerIdentity) context.Context {
	if id == nil {
		return ctx
	}
	cp := *id
	return context.WithValue(ctx, meshCallerKey{}, &cp)
}

func meshCallerFrom(ctx context.Context) *MeshPeerIdentity {
	id, _ := ctx.Value(meshCallerKey{}).(*MeshPeerIdentity)
	return id
}

// errMeshChatMeterUnavailable is the fixed refusal text; it deliberately names
// no storage detail.
const errMeshChatMeterUnavailable = "this node cannot record usage for mesh calls right now, so the call was refused"

// MeshChatHandlerDeadline bounds how long a metered call may run once its usage
// record is reserved: the swap wait, the engine call and the copy of the response
// all share it. The gateway's server WriteTimeout does not bound this (it only
// fails a write, and a call still waiting on its engine writes nothing), so the
// bound is enforced on the request context. The node's sweep of reservations that
// were never finalized waits strictly longer than this (see heldMeshChatBound in
// cmd), so a call that is still running is never released as interrupted.
const MeshChatHandlerDeadline = 10 * time.Minute

// meshChatSession is one metered call in flight.
type meshChatSession struct {
	span   MeshChatSpan
	mw     *meterWriter
	req    *http.Request
	engine string
	// ctx is the deadline-bounded context the call runs under; nil when the
	// session was built without one.
	ctx context.Context
}

// maxMeshChatModelLen bounds the model name of a metered call. Real model ids are
// short; a longer one is refused before anything is stored, so a peer cannot put
// megabytes of its own choosing into the usage record.
const maxMeshChatModelLen = 256

// meshChatAdmission is a metered caller that has passed the cheap checks
// (identity, meter, model bound) but has not reserved a record yet.
type meshChatAdmission struct {
	meter  MeshChatMeter
	caller MeshPeerIdentity
	r      *http.Request
	model  string
}

// admitMeshChat decides whether the call is metered. It returns a nil admission
// for a loopback caller (unmetered). When ok is false the refusal has already been
// written. It reserves nothing: the handler reserves (begin) once it knows the
// call will actually reach an engine.
func (s *Server) admitMeshChat(w http.ResponseWriter, r *http.Request, model string) (*meshChatAdmission, bool) {
	if isLoopbackRemote(r.RemoteAddr) {
		return nil, true
	}
	caller := meshCallerFrom(r.Context())
	if caller == nil {
		// Reached without passing the gate's identity step: never serve it.
		writeChatError(w, http.StatusForbidden, "permission_denied", "verified mesh peer required")
		return nil, false
	}
	s.mu.RLock()
	meter := s.meshChatMeter
	s.mu.RUnlock()
	if meter == nil {
		writeChatError(w, http.StatusServiceUnavailable, "usage_unavailable", errMeshChatMeterUnavailable)
		return nil, false
	}
	if len(model) > maxMeshChatModelLen {
		writeChatError(w, http.StatusBadRequest, "invalid_request_error", "model name too long")
		return nil, false
	}
	return &meshChatAdmission{meter: meter, caller: *caller, r: r, model: model}, true
}

// begin reserves the usage record and wraps the writer. On failure the refusal is
// written and ok is false.
func (a *meshChatAdmission) begin(w http.ResponseWriter, bodyLen int64) (*meshChatSession, http.ResponseWriter, bool) {
	span, err := a.meter.Begin(a.r.Context(), MeshChatCall{
		Caller:       a.caller,
		Path:         a.r.URL.Path,
		Model:        a.model,
		RequestBytes: bodyLen,
		Started:      time.Now(),
	})
	if err != nil || span == nil {
		writeChatError(w, http.StatusServiceUnavailable, "usage_unavailable", errMeshChatMeterUnavailable)
		return nil, w, false
	}
	mw := &meterWriter{ResponseWriter: w}
	return &meshChatSession{span: span, mw: mw, req: a.r}, mw, true
}

// finish ends the span with whatever the response writer observed. It is
// deferred by the handler so a panic in the proxy still completes the record.
func (m *meshChatSession) finish() {
	mw := m.mw
	mw.settle()
	status := mw.status
	res := MeshChatResult{
		Engine:           m.engine,
		HTTPStatus:       status,
		PromptTokens:     int64(mw.usage.PromptTokens),
		CompletionTokens: int64(mw.usage.CompletionTokens),
		TotalTokens:      int64(mw.usage.TotalTokens),
		UsageReported:    mw.haveUsage,
		Streamed:         mw.sse,
		ResponseBytes:    mw.bytes,
		Completed:        time.Now(),
	}
	if mw.haveUsage && res.TotalTokens == 0 {
		res.TotalTokens = res.PromptTokens + res.CompletionTokens
	}
	switch {
	case m.ctx != nil && errors.Is(m.ctx.Err(), context.DeadlineExceeded):
		// Checked first: a stream cut by the deadline already sent a 200.
		res.Err = "deadline_exceeded"
	case status < 200 || status > 299:
		res.Err = "http_" + strconv.Itoa(status)
	case m.req.Context().Err() != nil:
		res.Err = "client_disconnected"
	default:
		res.Success = true
	}
	_ = m.span.End(res) // the cmd adapter logs a failed finalize; the response is already sent
}

const (
	// maxMeterJSONBody bounds how much of a non-streaming response is buffered
	// to read its usage object. A larger body is passed through unparsed and
	// reported as usage-unknown.
	maxMeterJSONBody = 8 << 20
	// maxMeterSSELine bounds one SSE line held while waiting for its newline.
	maxMeterSSELine = 1 << 20
)

// meterWriter passes the response through unchanged while reading the engine's
// usage object out of it. It supports flushing (the reverse proxy streams SSE
// with FlushInterval -1) and never alters a byte.
type meterWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	sse         bool
	skipParse   bool
	jsonBuf     bytes.Buffer
	jsonOverrun bool
	line        []byte
	usage       openAIUsage
	haveUsage   bool
}

func (m *meterWriter) WriteHeader(code int) {
	// A 1xx informational response (for example 103 Early Hints) is forwarded but
	// is not the response: the final status and headers come later.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		m.ResponseWriter.WriteHeader(code)
		return
	}
	if m.status == 0 {
		m.status = code
		h := m.Header()
		ct := strings.ToLower(h.Get("Content-Type"))
		m.sse = strings.HasPrefix(ct, "text/event-stream")
		// A compressed body cannot be parsed here; report usage unknown rather
		// than guess.
		m.skipParse = h.Get("Content-Encoding") != ""
	}
	m.ResponseWriter.WriteHeader(code)
}

func (m *meterWriter) Write(b []byte) (int, error) {
	if m.status == 0 {
		m.WriteHeader(http.StatusOK)
	}
	n, err := m.ResponseWriter.Write(b)
	m.bytes += int64(n)
	if !m.skipParse && n > 0 {
		m.observe(b[:n])
	}
	return n, err
}

func (m *meterWriter) observe(b []byte) {
	if !m.sse {
		if m.jsonOverrun {
			return
		}
		if m.jsonBuf.Len()+len(b) > maxMeterJSONBody {
			m.jsonOverrun = true
			m.jsonBuf.Reset()
			return
		}
		m.jsonBuf.Write(b)
		return
	}
	data := b
	if len(m.line) > 0 {
		data = append(m.line, b...)
		m.line = nil
	}
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		if u, ok := extractUsageFromSSELine(data[:i]); ok {
			m.usage, m.haveUsage = u, true
		}
		data = data[i+1:]
	}
	if len(data) > 0 && len(data) <= maxMeterSSELine {
		m.line = append([]byte(nil), data...)
	}
}

// Flush forwards to the underlying writer so streamed chunks are not held back.
func (m *meterWriter) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (m *meterWriter) Unwrap() http.ResponseWriter { return m.ResponseWriter }

// settle parses the buffered non-streaming body. Called once, before the result
// is read. A usage object counts as reported even when every value is zero.
func (m *meterWriter) settle() {
	if m.sse || m.skipParse || m.jsonOverrun || m.jsonBuf.Len() == 0 {
		return
	}
	var resp openAIResponse
	if err := json.Unmarshal(m.jsonBuf.Bytes(), &resp); err == nil && resp.Usage != nil {
		m.usage, m.haveUsage = *resp.Usage, true
	}
	m.jsonBuf.Reset()
}
