package serve

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/stream/event"
	"github.com/aceteam-ai/citadel-cli/internal/stream/rules"
)

const (
	// DefaultQueueSize bounds every source queue.
	DefaultQueueSize = 10000
	// CheckpointEvery and CheckpointInterval bound how much evaluated input
	// a crash can send back through the engine. An alert commits at once.
	CheckpointEvery    = 5000
	CheckpointInterval = time.Second
	// MaxPendingAlerts bounds alerts held in memory while the outbox cannot
	// be written. Sources stop being read long before it can be reached.
	MaxPendingAlerts = 1000

	tickInterval = 250 * time.Millisecond
	latencyRing  = 1024
)

// Stream states shown in status.
const (
	StateStarting         = "starting"
	StateRunning          = "running"
	StateDegradedNoOutbox = "degraded_no_outbox"
	StateFailed           = "failed"
	StateStopped          = "stopped"
)

// streamClock continues ingest time across restarts. The first start uses
// the wall clock, so alert ids from a fresh stream never collide with an
// earlier deployment's. A restart resumes past the checkpointed clock and
// counts the downtime as elapsed when the wall clock moved forward.
type streamClock struct {
	base  int64
	start time.Time
	now   func() time.Time
	state string
}

func newStreamClock(cp *Checkpoint, now func() time.Time) streamClock {
	t := now()
	c := streamClock{base: t.UnixNano(), start: t, now: now, state: "fresh"}
	if cp == nil {
		return c
	}
	c.base, c.state = cp.ClockNS+1, "continued"
	if gap := t.UnixNano() - cp.WallNS; gap > 0 {
		c.base += gap
	} else {
		c.state = "continued_wall_regressed"
	}
	return c
}

func (c streamClock) mono(t time.Time) int64 { return c.base + int64(t.Sub(c.start)) }

// stamp gives every evaluated event a strictly later ingest time than the
// one before it, so two events can never share a window start and an alert
// id, even on a coarse clock. Ticks reuse the latest stamp at most.
func (r *runner) stamp(t time.Time, event bool) int64 {
	m := r.clock.mono(t)
	if event && m <= r.lastMono {
		m = r.lastMono + 1
	} else if m < r.lastMono {
		m = r.lastMono
	}
	r.lastMono = m
	return m
}

type sourceHandle struct {
	src       Source
	ch        chan item
	stats     *sourceStats
	loss      string
	evaluated uint64
	syslog    *syslogSource
}

type runner struct {
	def      *Definition
	identity Identity
	store    *Store
	dead     *deadLetters
	now      func() time.Time
	logf     func(string, ...any)
	queue    int
	sources  []*sourceHandle
	policy   func(Source) senderPolicy

	engine      *rules.Engine
	clock       streamClock
	lastMono    int64
	positions   map[string]Position
	pending     []OutboxAlert
	readAt      []time.Time
	sinceCommit int
	dirty       bool
	lastCommit  time.Time
	committed   uint64
	latencies   []time.Duration
	state       string
	reason      string
	resets      []string

	mu        sync.Mutex
	published StreamStatus
}

func (r *runner) setState(state, reason string) {
	if r.state != state || r.reason != reason {
		r.logf("[stream] %s: %s %s", r.def.StreamID, state, reason)
	}
	r.state, r.reason = state, reason
}

// prepare loads the checkpoint, restores the engine and positions, and
// records why state was reset. It never misapplies another pack's state.
func (r *runner) prepare() error {
	cp, err := r.store.LoadCheckpoint(r.def.StreamID)
	if err != nil {
		return err
	}
	r.clock = newStreamClock(cp, r.now)
	options := rules.Options{TimeMode: "ingest", StreamID: r.def.StreamID, DefinitionDigest: r.def.Digest}
	r.positions = map[string]Position{}
	if cp != nil {
		switch {
		case cp.PackDigest != r.def.Compiled.Digest:
			r.resets = append(r.resets, "pack_changed")
		default:
			if e, err := rules.RestoreEngine(r.def.Compiled, options, cp.Engine); err == nil {
				r.engine = e
			} else {
				r.resets = append(r.resets, "state_damaged")
			}
		}
		for _, s := range r.def.Sources {
			if p, ok := cp.Sources[s.ID]; ok && p.Path == s.RealPath {
				r.positions[s.ID] = p
			}
		}
	}
	if r.engine == nil {
		e, err := rules.NewEngine(r.def.Compiled, options)
		if err != nil {
			return err
		}
		r.engine = e
	}
	return nil
}

func (r *runner) run(ctx context.Context, settingsSources []string) {
	r.state = StateStarting
	r.lastCommit = r.now()
	if err := r.prepare(); err != nil {
		r.setState(StateFailed, "checkpoint_unreadable")
		r.publish()
		<-ctx.Done()
		return
	}
	srcCtx, stopSources := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i, s := range r.def.Sources {
		h := &sourceHandle{src: s, ch: make(chan item, r.queue), stats: newSourceStats(), loss: LossLossless}
		r.sources = append(r.sources, h)
		var start func(context.Context) error
		switch s.Type {
		case "file":
			var resume *Position
			if p, ok := r.positions[s.ID]; ok {
				resume = &p
			}
			t := &tailer{idx: i, path: s.RealPath, start: resume, maxLine: event.DefaultMaxLineBytes, out: h.ch, stats: h.stats}
			start = t.run
		case "syslog_udp", "syslog_tcp":
			h.syslog = &syslogSource{idx: i, src: s, policy: newSenderPolicy(s.Bind, settingsSources), maxLine: event.DefaultMaxLineBytes, out: h.ch, stats: h.stats}
			if s.Type == "syslog_udp" {
				h.loss = LossLossy
				if _, ok := r.positions[s.ID]; ok {
					h.stats.gap(GapUDPSinceCheckpoint)
				}
				start = h.syslog.runUDP
			} else {
				start = h.syslog.runTCP
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := start(srcCtx); err != nil && !errors.Is(err, context.Canceled) {
				h.stats.setErr("source stopped")
				r.logf("[stream] %s: source %s stopped", r.def.StreamID, s.ID)
			}
		}()
	}
	r.setState(StateRunning, "")
	r.loop(ctx)
	stopSources()
	wg.Wait()
	// A clean stop evaluates what lossless sources already queued, after
	// every source has stopped adding to its queue.
	if r.state != StateFailed {
		r.drainQueues()
	}
	if r.state != StateFailed {
		r.commit()
	}
	if r.state == StateRunning {
		r.setState(StateStopped, "")
	}
	r.publish()
}

func (r *runner) loop(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	cases := []reflect.SelectCase{
		{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
		{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ticker.C)},
	}
	for _, h := range r.sources {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(h.ch)})
	}
	r.publish()
	for {
		active := cases
		if r.state != StateRunning {
			// Backpressure all the way to the files: a stream that cannot
			// write its outbox, or whose engine failed, reads nothing.
			active = cases[:2]
		}
		chosen, value, ok := reflect.Select(active)
		switch chosen {
		case 0:
			return
		case 1:
			r.tick()
		default:
			if ok {
				r.process(value.Interface().(item))
			}
		}
	}
}

func (r *runner) drainQueues() {
	for _, h := range r.sources {
		for {
			select {
			case it := <-h.ch:
				r.process(it)
				if r.state != StateRunning {
					return
				}
				continue
			default:
			}
			break
		}
	}
}

func (r *runner) process(it item) {
	h := r.sources[it.source]
	t := r.now()
	pos := r.positions[h.src.ID]
	if it.positionOnly {
		if pos.Path != it.pos.Path || pos.Inode != it.pos.Inode || pos.Offset != it.pos.Offset || pos.PrefixBytes != it.pos.PrefixBytes || pos.PrefixSHA256 != it.pos.PrefixSHA256 {
			pos.Path, pos.Inode, pos.Offset = it.pos.Path, it.pos.Inode, it.pos.Offset
			pos.PrefixBytes, pos.PrefixSHA256 = it.pos.PrefixBytes, it.pos.PrefixSHA256
			r.positions[h.src.ID] = pos
			r.dirty = true
			r.commit()
		}
		return
	}
	pos.Seq++
	ref := rawRef(h.src.ID, it.ref)
	if h.src.Type != "file" {
		ref += ":" + strconv.FormatUint(pos.Seq, 10)
	}
	env := event.Envelope{Seq: pos.Seq, TMonoNS: r.stamp(t, true), TWallNS: t.UnixNano(), ClockState: r.clock.state, SourceID: h.src.ID, NodeID: r.identity.NodeID, RawRef: ref}
	if it.oversize {
		r.deadLetter(h, env, it.line, DropOversize)
	} else if ev, err := event.Parse(h.src.Parser, it.line, env, r.def.Compiled.ParserOptions()); err != nil {
		reason := DropParseError
		if errors.Is(err, event.ErrOversize) {
			reason = DropOversize
		}
		r.deadLetter(h, env, it.line, reason)
	} else if alerts, err := r.engine.Evaluate(ev); err != nil {
		if r.engine.Failed() != nil {
			r.setState(StateFailed, "engine_failed")
			return
		}
		r.deadLetter(h, env, it.line, DropEvaluateError)
	} else {
		r.accept(alerts, &ev, it.readAt(t))
	}
	if it.pos.Path != "" {
		pos.Path, pos.Inode, pos.Offset = it.pos.Path, it.pos.Inode, it.pos.Offset
		pos.PrefixBytes, pos.PrefixSHA256 = it.pos.PrefixBytes, it.pos.PrefixSHA256
	}
	r.positions[h.src.ID] = pos
	h.evaluated++
	r.sinceCommit++
	r.dirty = true
	// An alert commits as soon as no further input is already waiting, so a
	// burst shares one fsync without delaying a lone alert.
	if r.sinceCommit >= CheckpointEvery || len(r.pending) >= maxAlertBatch || (len(r.pending) > 0 && r.queuesEmpty()) {
		r.commit()
	}
}

const maxAlertBatch = 64

func (r *runner) queuesEmpty() bool {
	for _, h := range r.sources {
		if len(h.ch) > 0 {
			return false
		}
	}
	return true
}

func (it item) readAt(fallback time.Time) time.Time {
	if it.at.IsZero() {
		return fallback
	}
	return it.at
}

func (r *runner) deadLetter(h *sourceHandle, env event.Envelope, raw, reason string) {
	h.stats.drop(reason)
	r.dead.add(DeadLetter{TWallNS: env.TWallNS, StreamID: r.def.StreamID, SourceID: env.SourceID, Seq: env.Seq, RawRef: env.RawRef, Reason: reason}, raw)
}

// accept queues escalating alerts for the outbox. Evidence never exceeds the
// definition: sampled mode adds the triggering line, cut to the per-line
// limit and redacted; digest mode adds nothing beyond the engine's digests.
func (r *runner) accept(alerts []rules.Alert, ev *event.Event, readAt time.Time) {
	wall := r.now().UnixNano()
	for _, a := range alerts {
		if !a.Escalate {
			continue
		}
		if ev != nil && r.def.Evidence.Mode == "sampled" && r.def.Evidence.MaxLines > 0 && r.def.Evidence.MaxBytesPerLine > 0 && containsRef(a.RawRefs, ev.RawRef) && ev.Raw != "" {
			a.Evidence.Mode = "sampled"
			a.Evidence.Samples = []string{redactPrefix(ev.Raw, r.def.Evidence.MaxBytesPerLine)}
		}
		record, err := json.Marshal(a)
		if err != nil {
			continue
		}
		r.pending = append(r.pending, OutboxAlert{AlertID: a.AlertID, StreamID: r.def.StreamID, DefinitionDigest: r.def.Digest, Record: record, CreatedNS: wall})
		r.readAt = append(r.readAt, readAt)
	}
}

// rawRef qualifies a source's own line reference with the source id.
func rawRef(sourceID, ref string) string {
	return sourceID + ":" + ref
}

func containsRef(refs []string, ref string) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}

func (r *runner) tick() {
	t := r.now()
	if r.state == StateRunning {
		alerts, err := r.engine.Advance(r.stamp(t, false))
		if err != nil {
			r.setState(StateFailed, "engine_failed")
			r.publish()
			return
		}
		r.accept(alerts, nil, t)
	}
	if r.state != StateFailed && (len(r.pending) > 0 || (r.dirty && t.Sub(r.lastCommit) >= CheckpointInterval)) {
		r.commit()
	}
	r.publish()
}

// commit writes pending alerts, positions and engine state in one fsynced
// transaction. If that fails the stream stops reading until a retry works.
func (r *runner) commit() bool {
	if len(r.pending) == 0 && !r.dirty {
		return true
	}
	t := r.now()
	data, err := r.engine.Snapshot()
	if err != nil {
		r.setState(StateFailed, "engine_failed")
		return false
	}
	positions := make(map[string]Position, len(r.positions))
	for k, v := range r.positions {
		positions[k] = v
	}
	cp := Checkpoint{StreamID: r.def.StreamID, DefinitionDigest: r.def.Digest, PackDigest: r.def.Compiled.Digest, ClockNS: r.stamp(t, false), WallNS: t.UnixNano(), Sources: positions, Engine: data, UpdatedNS: t.UnixNano()}
	if err := r.store.Commit(cp, r.pending); err != nil {
		r.setState(StateDegradedNoOutbox, "outbox_write_failed")
		return false
	}
	done := r.now()
	for _, at := range r.readAt {
		r.latencies = append(r.latencies, done.Sub(at))
	}
	if len(r.latencies) > latencyRing {
		r.latencies = r.latencies[len(r.latencies)-latencyRing:]
	}
	r.committed += uint64(len(r.pending))
	r.pending, r.readAt = nil, nil
	r.sinceCommit, r.dirty, r.lastCommit = 0, false, t
	if r.state == StateDegradedNoOutbox {
		r.setState(StateRunning, "")
	}
	return true
}

// RuleStatus is one rule's live counters.
type RuleStatus struct {
	Matches      uint64 `json:"matches"`
	ActiveKeys   int    `json:"active_keys"`
	StateEvicted uint64 `json:"state_evicted"`
}

// OutboxStatus is the durable alert backlog. Delivery is a later slice, so
// every alert stays unsynced here.
type OutboxStatus struct {
	Depth               int   `json:"depth"`
	OldestUnsyncedAgeMS int64 `json:"oldest_unsynced_age_ms"`
}

// StreamStatus is one stream in the status API. It carries counts, digests
// and redacted dead-letter prefixes only, never an evaluated line.
type StreamStatus struct {
	StreamID          string                `json:"stream_id"`
	DefinitionDigest  string                `json:"definition_digest"`
	PackDigest        string                `json:"pack_digest"`
	State             string                `json:"state"`
	Reason            string                `json:"reason,omitempty"`
	ClockState        string                `json:"clock_state"`
	CheckpointAgeMS   int64                 `json:"checkpoint_age_ms"`
	AlertsCommitted   uint64                `json:"alerts_committed"`
	AlertLatencyP99MS float64               `json:"alert_latency_p99_ms"`
	Outbox            OutboxStatus          `json:"outbox"`
	Sources           []SourceStatus        `json:"sources"`
	Rules             map[string]RuleStatus `json:"rules"`
	RefusedRules      []rules.Refusal       `json:"refused_rules"`
	StateResets       []string              `json:"state_resets"`
	EngineStats       map[string]uint64     `json:"engine"`
	DeadLetters       uint64                `json:"dead_letters"`
	DeadLetterLast    []DeadLetter          `json:"dead_letter_last"`
	DeadLetterError   string                `json:"dead_letter_error,omitempty"`
}

func (r *runner) publish() {
	t := r.now()
	s := StreamStatus{StreamID: r.def.StreamID, DefinitionDigest: r.def.Digest, PackDigest: r.def.Compiled.Digest, State: r.state, Reason: r.reason, ClockState: r.clock.state,
		CheckpointAgeMS: t.Sub(r.lastCommit).Milliseconds(), AlertsCommitted: r.committed, Rules: map[string]RuleStatus{}, RefusedRules: r.def.Compiled.Refused, StateResets: append([]string{}, r.resets...)}
	if len(r.latencies) > 0 {
		sorted := append([]time.Duration(nil), r.latencies...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		idx := (len(sorted)*99+99)/100 - 1
		s.AlertLatencyP99MS = float64(sorted[idx].Microseconds()) / 1000
	}
	if depth, age, err := r.store.OutboxDepth(r.def.StreamID, t); err == nil {
		s.Outbox = OutboxStatus{Depth: depth, OldestUnsyncedAgeMS: age.Milliseconds()}
	}
	if r.engine != nil {
		stats := r.engine.Stats()
		for id, st := range stats.State {
			s.Rules[id] = RuleStatus{Matches: stats.Matches[id], ActiveKeys: st.ActiveKeys, StateEvicted: st.StateEvicted}
		}
		s.EngineStats = map[string]uint64{"events": stats.Events, "deduplicated": stats.Deduplicated, "rate_limited": stats.RateLimited, "state_rejected": stats.StateRejected}
	}
	for _, h := range r.sources {
		read, drops, gaps, lag, errText := h.stats.view()
		ss := SourceStatus{ID: h.src.ID, Type: h.src.Type, LossClass: h.loss, Read: read, Evaluated: h.evaluated, QueueLen: len(h.ch), QueueCap: cap(h.ch), LagBytes: lag, Drops: drops, Gaps: gaps, Error: errText}
		if p, ok := r.positions[h.src.ID]; ok {
			ss.Resume = &p
		}
		if h.syslog != nil {
			ss.Listening = h.syslog.listening()
			ss.Connection = int(h.syslog.conns.Load())
		}
		s.Sources = append(s.Sources, ss)
	}
	s.DeadLetters, s.DeadLetterLast, s.DeadLetterError = r.dead.snapshot(r.def.StreamID)
	r.mu.Lock()
	r.published = s
	r.mu.Unlock()
}

func (r *runner) status() StreamStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.published
}
