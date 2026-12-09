// Package sessionsearch implements bounded, owner-local search without an index.
package sessionsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

const (
	maxFiles       = 16384
	maxSessions    = 4096
	maxFileBytes   = 64 << 20
	maxTotalBytes  = 128 << 20
	maxLineBytes   = 1 << 20
	scanChunkBytes = 1 << 20
	withheld       = "withheld: possible secret"
)

var ErrUnavailable = errors.New("local session search unavailable")
var ErrOptions = errors.New("invalid session search options")
var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var rollout = regexp.MustCompile(`^rollout-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}-([0-9a-fA-F-]{36})\.jsonl$`)
var paneTarget = regexp.MustCompile(`^%[0-9]+$`)
var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type Options struct {
	Query        string
	Harness      string
	Since, Until time.Time
}
type Snippet struct {
	Kind string    `json:"kind"`
	Text string    `json:"text"`
	Time time.Time `json:"time"`
}
type Hit struct {
	ID         string    `json:"session_id"`
	Harness    string    `json:"harness"`
	Title      string    `json:"title"`
	Cwd        string    `json:"cwd,omitempty"`
	State      string    `json:"state"`
	LastActive time.Time `json:"last_active"`
	Snippets   []Snippet `json:"snippets"`
	Location   string    `json:"location,omitempty"`
	Open       string    `json:"open,omitempty"`
}
type Report struct {
	Hits        []Hit     `json:"hits"`
	Partial     bool      `json:"partial"`
	Unavailable []string  `json:"unavailable,omitempty"`
	Oldest      time.Time `json:"oldest"`
	Bounds      []string  `json:"bounds,omitempty"`
}
type group struct {
	Hit
	present, matched bool
	words            map[string]bool
	best             map[string]Snippet
	cohesion         int
}
type candidate struct {
	path, harness, id string
	history           bool
	mtime             time.Time
}
type search struct {
	ctx        context.Context
	opts       Options
	words      []string
	root       *os.Root
	uid        int
	groups     map[string]*group
	report     Report
	files      int
	remaining  int64
	candidates []candidate
}

// Search reads only fixed harness roots below the supplied owner home. Callers
// must not expose home/uid as remote request parameters. Native supplies them
// from the OS account, not environment variables. Inventory is observation only.
func Search(ctx context.Context, home string, uid int, opts Options, panes []laneinventory.Pane) (Report, error) {
	if strings.TrimSpace(opts.Query) == "" || len(opts.Query) > 1024 || len(strings.Fields(opts.Query)) > 32 ||
		(opts.Harness != "" && opts.Harness != "claude" && opts.Harness != "codex") ||
		(!opts.Until.IsZero() && !opts.Since.IsZero() && opts.Until.Before(opts.Since)) {
		return Report{}, ErrOptions
	}
	if !filepath.IsAbs(home) || !ownerSupported(uid) {
		return Report{}, ErrUnavailable
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return Report{}, ErrUnavailable
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !owned(info, uid) {
		return Report{}, ErrUnavailable
	}
	words := []string{}
	for _, word := range strings.Fields(strings.ToLower(opts.Query)) {
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	s := &search{ctx: ctx, opts: opts, words: words, root: root, uid: uid,
		groups: make(map[string]*group), remaining: maxTotalBytes, report: Report{Hits: []Hit{}}}
	for _, harness := range []string{"claude", "codex"} {
		if opts.Harness != "" && opts.Harness != harness {
			continue
		}
		s.add(filepath.Join("."+harness, "history.jsonl"), harness, "", true)
		base := filepath.Join(".claude", "projects")
		depth := 2
		if harness == "codex" {
			base = filepath.Join(".codex", "sessions")
			depth = 4
		}
		s.walk(base, harness, depth)
	}
	// Reserve bounded reads for prompt histories before transcripts. A query
	// can span a prompt and a reply, even when transcript volume is high.
	// Within each source class, spend the budget on newest eligible files.
	sort.Slice(s.candidates, func(i, j int) bool {
		a, b := s.candidates[i], s.candidates[j]
		if a.history != b.history {
			return a.history
		}
		if a.mtime.Equal(b.mtime) {
			return a.path < b.path
		}
		return a.mtime.After(b.mtime)
	})
	for _, file := range s.candidates {
		if s.ctx.Err() != nil {
			s.bound(file.harness + ": deadline")
			break
		}
		if s.remaining <= 0 {
			s.bound(file.harness + ": total byte limit")
			break
		}
		s.scan(file)
	}
	for _, g := range s.groups {
		g.matched = len(g.words) == len(s.words)
		if !g.matched && !g.LastActive.IsZero() && g.Title != "" && g.Title != withheld {
			g.matched = true
			for _, word := range s.words {
				if !strings.Contains(strings.ToLower(g.Title), word) {
					g.matched = false
					break
				}
			}
		}
		if !g.matched {
			continue
		}
		// Keep the newest evidence for every query word, then fill spare slots
		// with recent messages. One conversation can distribute words across turns.
		selected := make([]Snippet, 0, len(g.best)+3)
		for _, word := range s.words {
			if snippet, ok := g.best[word]; ok {
				found := false
				for _, old := range selected {
					if old == snippet {
						found = true
						break
					}
				}
				if !found {
					selected = append(selected, snippet)
				}
			}
		}
		used := make(map[Snippet]int, len(selected))
		for _, snippet := range selected {
			used[snippet]++
		}
		for _, snippet := range g.Snippets {
			if len(selected) >= max(3, len(s.words)) {
				break
			}
			if used[snippet] > 0 {
				used[snippet]--
				continue
			}
			selected = append(selected, snippet)
		}
		sort.SliceStable(selected, func(i, j int) bool { return selected[i].Time.After(selected[j].Time) })
		g.Snippets = selected
		g.State = "pruned"
		if s.report.Partial {
			g.State = "unknown"
		}
		if g.present {
			g.State = "ended"
			g.Open = "claude -r " + g.ID
			if g.Harness == "codex" {
				g.Open = "codex resume " + g.ID
			}
		}
		if g.Title == "" {
			g.Title = g.Harness + " " + g.ID[:8]
		}
		s.report.Hits = append(s.report.Hits, g.Hit)
	}
	sort.Slice(s.report.Hits, func(i, j int) bool {
		a, b := s.report.Hits[i], s.report.Hits[j]
		ga, gb := s.groups[a.Harness+":"+a.ID], s.groups[b.Harness+":"+b.ID]
		if ga.cohesion != gb.cohesion {
			return ga.cohesion > gb.cohesion
		}
		if a.LastActive.Equal(b.LastActive) {
			return a.Harness+a.ID < b.Harness+b.ID
		}
		return a.LastActive.After(b.LastActive)
	})
	if len(s.report.Hits) > 20 {
		s.report.Hits = s.report.Hits[:20]
		s.report.Partial = true
	}
	for i := range s.report.Hits {
		if ctx.Err() == nil {
			s.hookName(&s.report.Hits[i])
		}
	}
	if ctx.Err() != nil {
		s.report.Partial = true
	}
	Locate(&s.report, panes)
	return s.report, nil
}

// Locate adds only validated, unambiguous observation data. It never attaches.
func Locate(report *Report, panes []laneinventory.Pane) {
	for i := range report.Hits {
		g := &report.Hits[i]
		var matches []laneinventory.Pane
		for _, p := range panes {
			if strings.EqualFold(p.ThreadID, g.ID) && p.Harness == g.Harness {
				matches = append(matches, p)
			}
		}
		if len(matches) != 1 {
			continue
		}
		p := matches[0]
		if !paneTarget.MatchString(p.Target) {
			continue
		}
		g.State = "running"
		g.Location = p.Target
		g.Open = "tmux switch-client -t " + p.Target
		if validName(p.DeclaredSession) && safe(p.DeclaredSession) != withheld {
			g.Title = safe(p.DeclaredSession)
			g.Open = "citadel attach " + p.DeclaredSession
		}
	}
}

func safe(text string) string {
	// Inspect the entire value before clipping, so slicing cannot hide a token.
	if len(trust.CheckSecrets("", text)) != 0 {
		return withheld
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if len(trust.CheckSecrets("", text)) != 0 {
		return withheld
	}
	r := []rune(text)
	if len(r) > 240 {
		r = r[:240]
	}
	display := string(r)
	if len(trust.CheckSecrets("", display)) != 0 {
		return withheld
	}
	return display
}
func validName(s string) bool { return namePattern.MatchString(s) }
func (s *search) get(harness, id string) *group {
	if !uuid.MatchString(id) {
		return nil
	}
	id = strings.ToLower(id)
	key := harness + ":" + id
	if g := s.groups[key]; g != nil {
		return g
	}
	if len(s.groups) >= maxSessions {
		s.report.Partial = true
		return nil
	}
	g := &group{Hit: Hit{ID: id, Harness: harness, Snippets: []Snippet{}}, words: map[string]bool{}, best: map[string]Snippet{}}
	s.groups[key] = g
	return g
}
func (s *search) record(g *group, kind, text string, at time.Time) {
	if g == nil || at.IsZero() {
		return
	}
	if s.report.Oldest.IsZero() || at.Before(s.report.Oldest) {
		s.report.Oldest = at
	}
	if !s.opts.Since.IsZero() && at.Before(s.opts.Since) || !s.opts.Until.IsZero() && at.After(s.opts.Until) {
		return
	}
	if at.After(g.LastActive) {
		g.LastActive = at
	}
	if g.Title == "" && kind == "prompt" {
		g.Title = safe(text)
	}
	lower := strings.ToLower(text)
	var found []string
	for _, word := range s.words {
		if strings.Contains(lower, word) {
			found = append(found, word)
			g.words[word] = true
		}
	}
	if len(found) == 0 {
		return
	}
	if len(found) > g.cohesion {
		g.cohesion = len(found)
	}
	// Validate the whole message before choosing a display window. Every word
	// gets its own centered excerpt when words are far apart in one message.
	guarded := safe(text)
	snippet := Snippet{kind, excerpt(text, lower, found[0], guarded), at}
	for _, word := range found {
		candidate := Snippet{kind, excerpt(text, lower, word, guarded), at}
		if previous, ok := g.best[word]; !ok || at.After(previous.Time) {
			g.best[word] = candidate
		}
	}
	g.Snippets = append(g.Snippets, snippet)
	sort.SliceStable(g.Snippets, func(i, j int) bool { return g.Snippets[i].Time.After(g.Snippets[j].Time) })
	if len(g.Snippets) > 3 {
		g.Snippets = g.Snippets[:3]
	}
}
func excerpt(text, lower, word, guarded string) string {
	if guarded == withheld {
		return withheld
	}
	runes := []rune(text)
	index := strings.Index(lower, word)
	start := len([]rune(text[:min(index, len(text))])) - 80
	if start < 0 {
		start = 0
	}
	return safe(string(runes[start:min(start+240, len(runes))]))
}
func (s *search) unavailable(component string) {
	s.report.Partial = true
	for _, v := range s.report.Unavailable {
		if v == component {
			return
		}
	}
	s.report.Unavailable = append(s.report.Unavailable, component)
}
func (s *search) bound(reason string) {
	s.report.Partial = true
	for _, old := range s.report.Bounds {
		if old == reason {
			return
		}
	}
	s.report.Bounds = append(s.report.Bounds, reason)
}
func (s *search) walk(path, harness string, depth int) {
	if s.ctx.Err() != nil {
		s.bound(harness + ": deadline")
		return
	}
	if s.files >= maxFiles {
		s.bound(harness + ": file limit")
		return
	}
	f, err := openOwned(s.root, path, s.uid, true)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		s.unavailable(harness)
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(maxFiles - s.files + 1)
	if err != nil && err != io.EOF {
		s.unavailable(harness)
		return
	}
	for _, entry := range entries {
		s.files++
		if s.ctx.Err() != nil {
			s.bound(harness + ": deadline")
			return
		}
		if s.files > maxFiles {
			s.bound(harness + ": file limit")
			return
		}
		if entry.Type()&os.ModeSymlink != 0 {
			s.unavailable(harness)
			continue
		}
		child := filepath.Join(path, entry.Name())
		if depth > 1 && entry.IsDir() {
			s.walk(child, harness, depth-1)
			continue
		}
		if depth != 1 || entry.IsDir() {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".jsonl")
		if harness == "codex" {
			match := rollout.FindStringSubmatch(entry.Name())
			if len(match) != 2 {
				continue
			}
			id = match[1]
		}
		if uuid.MatchString(id) && strings.HasSuffix(entry.Name(), ".jsonl") {
			s.add(child, harness, id, false)
		}
	}
}
func (s *search) add(path, harness, id string, history bool) {
	f, err := openOwned(s.root, path, s.uid, false)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		s.unavailable(harness)
		return
	}
	info, err := f.Stat()
	f.Close()
	if err != nil {
		s.unavailable(harness)
		return
	}
	if !s.opts.Since.IsZero() && info.ModTime().Before(s.opts.Since) {
		return
	}
	s.candidates = append(s.candidates, candidate{path, harness, id, history, info.ModTime()})
}
func (s *search) scan(file candidate) {
	if s.ctx.Err() != nil {
		s.bound(file.harness + ": deadline")
		return
	}
	if s.remaining <= 0 {
		s.bound(file.harness + ": total byte limit")
		return
	}
	f, err := openOwned(s.root, file.path, s.uid, false)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		s.unavailable(file.harness)
		return
	}
	defer f.Close()
	if !file.history {
		if g := s.get(file.harness, file.id); g != nil {
			g.present = true
		}
	}
	info, err := f.Stat()
	if err != nil {
		s.unavailable(file.harness)
		return
	}
	fileLimit := int64(maxFileBytes)
	if file.history {
		fileLimit = 16 << 20
	}
	offset := info.Size()
	read := int64(0)
	raw := make([]byte, scanChunkBytes)
	var suffix []byte // the unfinished line at the newer edge of a chunk
	oversized := false
	var oversizedBits uint8
	windowComplete := false
	for offset > 0 && read < fileLimit && s.remaining > 0 && !windowComplete {
		if s.ctx.Err() != nil {
			s.bound(file.harness + ": deadline")
			return
		}
		length := int(min(int64(scanChunkBytes), offset, fileLimit-read, s.remaining))
		start := offset - int64(length)
		n, err := f.ReadAt(raw[:length], start)
		s.remaining -= int64(n)
		read += int64(n)
		if err != nil && err != io.EOF || n != length {
			s.unavailable(file.harness)
			return
		}
		offset = start
		end := n
		for end > 0 {
			if s.ctx.Err() != nil {
				s.bound(file.harness + ": deadline")
				return
			}
			last := bytes.LastIndexByte(raw[:end], '\n')
			if last < 0 {
				break
			}
			line := raw[last+1 : end]
			end = last
			skip := oversized
			if oversized {
				oversizedBits |= contentBits(append(append([]byte(nil), line...), suffix...), file.harness)
				if file.history || candidateBitsMatch(oversizedBits, file.harness) {
					s.bound(file.harness + ": line too long")
				}
				oversized = false
				oversizedBits = 0
			} else if len(suffix) > 0 {
				line = append(append([]byte(nil), line...), suffix...)
			}
			suffix = nil
			if skip || len(line) == 0 {
				continue
			}
			if s.scanLine(file, line) {
				windowComplete = true
				break
			}
		}
		if windowComplete {
			break
		}
		if oversized || end+len(suffix) > maxLineBytes {
			oversizedBits |= contentBits(append(append([]byte(nil), raw[:end]...), suffix...), file.harness)
			oversized = true
			if end > 0 {
				suffix = append([]byte(nil), raw[:min(end, 32)]...)
			}
		} else {
			suffix = append(append([]byte(nil), raw[:end]...), suffix...)
		}
	}
	if offset == 0 && !windowComplete {
		if oversized {
			if file.history || candidateBitsMatch(oversizedBits, file.harness) {
				s.bound(file.harness + ": line too long")
			}
		} else if len(suffix) > 0 {
			s.scanLine(file, suffix)
		}
	}
	if offset > 0 && !windowComplete && read >= fileLimit {
		s.bound(file.harness + ": per-file byte limit")
	} else if offset > 0 && !windowComplete && s.remaining == 0 {
		s.bound(file.harness + ": total byte limit")
	}
}
func contentBits(line []byte, harness string) uint8 {
	var bits uint8
	if harness == "claude" {
		if bytes.Contains(line, []byte("assistant")) {
			bits |= 1
		}
		if bytes.Contains(line, []byte("text")) {
			bits |= 2
		}
		if bytes.Contains(line, []byte("custom-title")) {
			bits |= 4
		}
		if bytes.Contains(line, []byte("agent-name")) {
			bits |= 8
		}
	} else {
		if bytes.Contains(line, []byte("response_item")) {
			bits |= 1
		}
		if bytes.Contains(line, []byte("text")) {
			bits |= 2
		}
		if bytes.Contains(line, []byte("session_meta")) {
			bits |= 4
		}
	}
	return bits
}
func candidateBitsMatch(bits uint8, harness string) bool {
	if harness == "claude" {
		return bits&3 == 3 || bits&12 != 0
	}
	return bits&3 == 3 || bits&4 != 0
}
func (s *search) scanLine(file candidate, line []byte) bool {
	if len(line) == 0 || !file.history && !contentCandidate(line, file.harness) {
		return false
	}
	if len(line) > maxLineBytes {
		s.bound(file.harness + ": line too long")
		return false
	}
	at, eligible := s.line(line, file.harness, file.id, file.history)
	return eligible && !s.opts.Since.IsZero() && !at.IsZero() && at.Before(s.opts.Since)
}
func contentCandidate(line []byte, harness string) bool {
	return candidateBitsMatch(contentBits(line, harness), harness)
}

type entry struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"sessionId"`
	CodexID     string          `json:"session_id"`
	Display     string          `json:"display"`
	Project     string          `json:"project"`
	Cwd         string          `json:"cwd"`
	Text        string          `json:"text"`
	Timestamp   json.RawMessage `json:"timestamp"`
	TS          int64           `json:"ts"`
	Title       string          `json:"customTitle"`
	AgentName   string          `json:"agentName"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	Message     struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Payload struct {
		ID      string          `json:"id"`
		Cwd     string          `json:"cwd"`
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"payload"`
}

func (s *search) line(raw []byte, harness, id string, history bool) (at time.Time, eligible bool) {
	var e entry
	if json.Unmarshal(raw, &e) != nil {
		s.bound(harness + ": invalid line")
		return
	}
	var stamp string
	if json.Unmarshal(e.Timestamp, &stamp) == nil {
		at, _ = time.Parse(time.RFC3339Nano, stamp)
	} else {
		var ms int64
		if json.Unmarshal(e.Timestamp, &ms) == nil && ms > 0 {
			at = time.UnixMilli(ms).UTC()
		}
	}
	if history {
		text := e.Display
		id = e.SessionID
		if harness == "codex" {
			id = e.CodexID
			text = e.Text
			if e.TS > 0 {
				at = time.Unix(e.TS, 0).UTC()
			}
		}
		g := s.get(harness, id)
		if g != nil && filepath.IsAbs(e.Project) {
			g.Cwd = safe(e.Project)
		}
		s.record(g, "prompt", text, at)
		return at, true
	}
	g := s.get(harness, id)
	if g == nil || e.IsMeta || e.IsSidechain {
		return
	}
	if filepath.IsAbs(e.Cwd) {
		g.Cwd = safe(e.Cwd)
	}
	if harness == "codex" && e.Type == "session_meta" && strings.EqualFold(e.Payload.ID, g.ID) && filepath.IsAbs(e.Payload.Cwd) {
		g.Cwd = safe(e.Payload.Cwd)
	}
	if harness == "claude" && (e.Type == "custom-title" || e.Type == "agent-name") {
		title := e.Title
		if title == "" {
			title = e.AgentName
		}
		g.Title = safe(title)
		return
	}
	role, content := e.Message.Role, e.Message.Content
	if harness == "claude" && e.Type != "assistant" {
		return
	}
	if harness == "codex" {
		if e.Type != "response_item" || e.Payload.Type != "message" {
			return
		}
		role, content = e.Payload.Role, e.Payload.Content
	}
	if role != "assistant" {
		return
	}
	eligible = true
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		s.bound(harness + ": invalid content")
		return
	}
	for _, rawBlock := range blocks {
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(rawBlock, &block) != nil {
			s.bound(harness + ": invalid block")
			continue
		}
		if block.Type == "text" && harness == "claude" || block.Type == "output_text" && harness == "codex" {
			s.record(g, "reply", block.Text, at)
		}
	}
	return
}
