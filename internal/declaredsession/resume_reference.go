package declaredsession

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Resume references (#1715). A declared Claude Code session keeps the harness's
// own conversation id so a holder started after a reboot or crash resumes the
// same conversation instead of opening a fresh one.
//
// The id is never discovered by scanning transcript files: several sessions of
// one harness can share a working directory, so "newest file" would pick a
// sibling. The holder either reads the id the declaration pins with
// --session-id, or assigns one itself with --session-id on a fresh start and
// records it before the child exists. Either way the id is known exactly.
const (
	resumeHarnessClaude = "claude-code"
	resumeFile          = "resume.json"

	ResumeStatusResumed     = "resumed"
	ResumeStatusUnavailable = "resume_unavailable"
)

var resumeIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ResumeReference is the per-declaration record in resume.json. It holds an
// identifier only: no transcript content, argv, environment or credential.
type ResumeReference struct {
	Version    int       `json:"version"`
	Name       string    `json:"name"`
	Harness    string    `json:"harness"`
	ID         string    `json:"id"`
	Source     string    `json:"source"`
	RecordedAt time.Time `json:"recorded_at"`
}

func validResumeID(id string) bool { return resumeIDPattern.MatchString(id) }

func validResumeReference(ref ResumeReference, name string) bool {
	return ref.Version == 1 && ref.Name == name && ref.Harness == resumeHarnessClaude && validResumeID(ref.ID) &&
		oneOf(ref.Source, "declared", "holder") && !ref.RecordedAt.IsZero()
}

// resumeRecords is the holder's view of resume.json.
type resumeRecords interface {
	ReadResume() (ResumeReference, bool, error)
	WriteResume(ResumeReference) error
}

func (s *SessionStore) ReadResume() (ResumeReference, bool, error) {
	raw, present, err := readPrivateAt(s.dir, resumeFile, MaxStateBytes, s.store.uid)
	if err != nil || !present {
		return ResumeReference{}, false, err
	}
	var ref ResumeReference
	if decodeRecord(raw, &ref) != nil || !validResumeReference(ref, s.paths.Name) {
		return ResumeReference{}, false, ErrUnsafe
	}
	return ref, true, nil
}

// WriteResume publishes the reference before the child that uses it starts. It
// keeps the ordinary record budget even inside a holder, because a reference
// that failed to land would let a later start resume an older conversation.
func (s *SessionStore) WriteResume(ref ResumeReference) error {
	if !validResumeReference(ref, s.paths.Name) {
		return ErrUnsafe
	}
	return s.withRecordWait(operationWait, func() error { return s.writeJSON(resumeFile, ref, MaxStateBytes) })
}

// claudeSessionFlags returns the id a Claude Code argv pins with --session-id,
// and whether the argv already chooses a conversation some other way (resume,
// continue, fork, print), in which case the node leaves it alone. An argv with
// "--" is also left alone: a flag appended after it would be read as a prompt.
func claudeSessionFlags(argv []string) (pinned string, selfManaged bool) {
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if value, found := strings.CutPrefix(arg, "--session-id="); found {
			pinned = value
			continue
		}
		switch arg {
		case "--session-id":
			if i+1 < len(argv) {
				pinned = argv[i+1]
				i++
			}
		case "-r", "--resume", "-c", "--continue", "--fork-session", "-p", "--print", "--":
			return "", true
		default:
			if strings.HasPrefix(arg, "--resume=") {
				return "", true
			}
		}
	}
	return pinned, false
}

// withoutSessionID drops --session-id and its value. Claude Code refuses
// --session-id together with --resume unless forking.
func withoutSessionID(argv []string) []string {
	out := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		if strings.HasPrefix(argv[i], "--session-id=") {
			continue
		}
		if argv[i] == "--session-id" {
			i++
			continue
		}
		out = append(out, argv[i])
	}
	return out
}

// claudeProjectSlug mirrors how Claude Code names a working directory's
// project folder: every character outside [A-Za-z0-9] becomes '-'. If the
// harness ever names it differently the transcript is simply not found and the
// start falls back to a fresh conversation; it never selects another one.
func claudeProjectSlug(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// claudeTranscriptPresent checks the one exact path the id names for this cwd.
// root is Claude Code's state directory. It lists no directory and reads no
// content.
func claudeTranscriptPresent(root, cwd, id string) bool {
	if !filepath.IsAbs(root) || !filepath.IsAbs(cwd) || !validResumeID(id) {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, "projects", claudeProjectSlug(cwd), id+".jsonl"))
	return err == nil && info.Mode().IsRegular()
}

func newResumeID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

// planResume reads resume.json and returns the plan for this spawn, or nil when
// the declaration is not one the node resumes. Writing the record is left to the
// caller, after the executable resolved.
func (h *holder) planResume() (*resumePlan, error) {
	if h.resumes == nil {
		return nil, nil
	}
	transcript := h.transcript
	if transcript == nil {
		transcript = claudeTranscriptPresent
	}
	root := harnessRoot(h.environment.Env, "CLAUDE_CONFIG_DIR", ".claude")
	in := resumeInputs{newID: newResumeID, now: time.Now().UTC(), transcript: func(id string) bool {
		return transcript(root, h.declaration.Cwd, id)
	}}
	if _, managed := claudeManaged(h.declaration); !managed {
		return nil, nil
	}
	prior, present, err := h.resumes.ReadResume()
	if err != nil {
		in.priorUnreadable = true
	} else if present {
		in.prior = &prior
	}
	plan, managed, err := planClaudeResume(h.declaration, in)
	if err != nil || !managed {
		return nil, err
	}
	return &plan, nil
}

// claudeManaged reports whether the node chooses the conversation for d, and
// the id d pins, if any. Like resumeTarget, only a directly named harness
// binary is parsed: a wrapper (sh -c) would take the added flag as its own.
func claudeManaged(d Declaration) (string, bool) {
	// A headless loop (#1180) runs its argv exactly as declared: each
	// iteration is a fresh non-interactive run, never a resumed conversation.
	if d.Harness != resumeHarnessClaude || d.Mode == "headless" || d.IsContainer() || len(d.CommandRestart) != 0 || len(d.Command) == 0 || filepath.Base(d.Command[0]) != "claude" {
		return "", false
	}
	pinned, selfManaged := claudeSessionFlags(d.Command)
	if selfManaged || (pinned != "" && !validResumeID(pinned)) {
		return "", false
	}
	return pinned, true
}

// resumePlan is the argv and record one spawn uses.
type resumePlan struct {
	argv   []string
	ref    ResumeReference
	write  bool
	status string
}

type resumeInputs struct {
	prior *ResumeReference
	// priorUnreadable means resume.json exists but could not be trusted. Its id
	// is not used; the start is fresh and reported as resume_unavailable.
	priorUnreadable bool
	transcript      func(id string) bool
	newID           func() (string, error)
	now             time.Time
}

// planClaudeResume decides the launch argv for a host Claude Code declaration.
// With a recorded or pinned id whose transcript exists it resumes exactly that
// id. Otherwise it starts the plain declared command under a known id and, when
// an earlier id existed, reports resume_unavailable.
func planClaudeResume(d Declaration, in resumeInputs) (resumePlan, bool, error) {
	pinned, managed := claudeManaged(d)
	if !managed {
		return resumePlan{}, false, nil
	}
	var prior *ResumeReference
	if in.prior != nil && validResumeReference(*in.prior, d.Name) {
		prior = in.prior
	}
	candidate, source := "", "holder"
	if pinned != "" {
		candidate, source = pinned, "declared"
	} else if prior != nil {
		candidate, source = prior.ID, prior.Source
	}
	if candidate != "" && in.transcript(candidate) {
		plan := resumePlan{argv: append(withoutSessionID(d.Command), "--resume", candidate), status: ResumeStatusResumed}
		plan.ref = ResumeReference{Version: 1, Name: d.Name, Harness: resumeHarnessClaude, ID: candidate, Source: source, RecordedAt: in.now}
		if prior != nil && prior.ID == candidate && prior.Source == source {
			plan.ref = *prior
		} else {
			plan.write = true
		}
		return plan, true, nil
	}
	// An earlier start whose transcript is gone is reported and the plain
	// declared command runs under a known id. A first start reports nothing.
	plan := resumePlan{}
	if in.prior != nil || in.priorUnreadable {
		plan.status = ResumeStatusUnavailable
	}
	id := pinned
	argv := append([]string(nil), d.Command...)
	if id == "" {
		generated, err := in.newID()
		if err != nil || !validResumeID(generated) {
			return resumePlan{}, true, ErrUnavailable
		}
		id, source = generated, "holder"
		argv = append(argv, "--session-id", id)
	}
	plan.argv = argv
	plan.ref = ResumeReference{Version: 1, Name: d.Name, Harness: resumeHarnessClaude, ID: id, Source: source, RecordedAt: in.now}
	plan.write = true
	return plan, true, nil
}
