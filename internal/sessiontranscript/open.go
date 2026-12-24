package sessiontranscript

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

const (
	maxProjectDirs  = 4096
	maxDayDirs      = 2048
	maxDirNames     = 4096
	claudeProjects  = ".claude/projects"
	qwenProjects    = ".qwen/projects"
	piSessions      = ".pi/agent/sessions"
	codexSessionDir = ".codex/sessions"
)

var (
	slugName    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
	claudeFile  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.jsonl$`)
	codexRollup = regexp.MustCompile(`^rollout-[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$`)
	digits      = regexp.MustCompile(`^[0-9]+$`)
	// piDirName is pi's per-directory folder: the working directory with its
	// leading separator removed and "/", "\\" and ":" turned into "-", between
	// two "--". Nothing else is replaced, so the middle can hold any other
	// character a directory name can (a space, for example), but never a
	// separator or a control character.
	piDirName = regexp.MustCompile(`^--[^/\\\x00-\x1f\x7f]{0,250}--$`)
	// piFile is a pi session file: the 24 character header timestamp with ":"
	// and "." turned into "-", an underscore, the session id.
	piFile = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-[0-9]{3}Z_([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$`)
)

// Bounds on the directory names read to find a pi session. The file name
// carries a timestamp that the session id does not, so the name is found in a
// listing instead of being built. Past either bound the lookup fails closed.
// They are variables only so a test can lower them; nothing else assigns them.
var (
	maxPiDirNames   = 16384
	maxPiTotalNames = 65536
)

// File is an opened transcript. It is a Source.
type File struct{ f *os.File }

func (f *File) ReadAt(p []byte, off int64) (int, error) { return f.f.ReadAt(p, off) }

// Size stats the open descriptor, so growth is visible and a replaced path is not.
func (f *File) Size() (int64, error) {
	info, err := f.f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Close releases the descriptor.
func (f *File) Close() error { return f.f.Close() }

// allowedRel is the per-adapter path allowlist. A path is acceptable only
// when it has exactly the shape of that harness's session file for this id.
// Credential and auth files that sit beside transcripts never match.
func allowedRel(harness, id, rel string) bool {
	if !idShape(harness, id) || rel != path.Clean(rel) || strings.Contains(rel, "\\") {
		return false
	}
	switch harness {
	case "opencode":
		// One database, at exactly this path. The credentials file and the
		// WAL sidecars in the same directory never match, nor does a channel
		// database (opencode-<channel>.db).
		return rel == opencodeDBRel
	case "antigravity":
		// One database per conversation, at exactly this path. The OAuth token
		// file, the history file, the artifacts and the database's WAL
		// sidecars in the state directory never match.
		return rel == antigravityConversationDBRel(id)
	case "claude":
		dir, name := path.Split(rel)
		slug, ok := strings.CutPrefix(dir, claudeProjects+"/")
		slug = strings.TrimSuffix(slug, "/")
		return ok && slug != "." && slug != ".." && slugName.MatchString(slug) &&
			name == id+".jsonl" && claudeFile.MatchString(name)
	case "qwen":
		// .qwen/projects/<slug>/chats/<id>.jsonl, and nothing else in that
		// home: settings, oauth_creds.json and the *.runtime.json and title
		// sidecars beside a chat never match.
		rest, ok := strings.CutPrefix(rel, qwenProjects+"/")
		if !ok {
			return false
		}
		parts := strings.Split(rest, "/")
		return len(parts) == 3 && parts[0] != "." && parts[0] != ".." && slugName.MatchString(parts[0]) &&
			parts[1] == "chats" && parts[2] == id+".jsonl" && claudeFile.MatchString(parts[2])
	case "pi":
		// .pi/agent/sessions/--<cwd>--/<timestamp>_<id>.jsonl, and nothing
		// else in the agent dir: auth.json, oauth.json, mcp-auth.json,
		// models.json, settings.json, the logs and any other name never match.
		rest, ok := strings.CutPrefix(rel, piSessions+"/")
		if !ok {
			return false
		}
		parts := strings.Split(rest, "/")
		if len(parts) != 2 || !piDirName.MatchString(parts[0]) {
			return false
		}
		m := piFile.FindStringSubmatch(parts[1])
		return len(m) == 2 && m[1] == id
	case "codex":
		rest, ok := strings.CutPrefix(rel, codexSessionDir+"/")
		if !ok {
			return false
		}
		parts := strings.Split(rest, "/")
		if len(parts) != 4 || !digits.MatchString(parts[0]) || len(parts[0]) != 4 ||
			!digits.MatchString(parts[1]) || len(parts[1]) != 2 || !digits.MatchString(parts[2]) || len(parts[2]) != 2 {
			return false
		}
		m := codexRollup.FindStringSubmatch(parts[3])
		return len(m) == 2 && m[1] == id
	}
	return false
}

// idShape is the exact, canonical form of a session id for a harness. The
// other harnesses' ids are lowercase UUIDs. An opencode id is mixed case and
// must never be lowercased; an Antigravity conversation id is a lowercase
// UUID path component.
func idShape(harness, id string) bool {
	if harness == "opencode" {
		return opencodeSessionID.MatchString(id)
	}
	if harness == "antigravity" {
		return antigravityConversationID.MatchString(id)
	}
	return sessionUUID.MatchString(id)
}

// OpenSession finds and opens the one transcript file named by a session id
// from a lane binding. The id selects the file; nothing here picks by recency,
// working directory or content, and no file other than the match is opened.
//
// home and uid come from the caller; a remote request must never supply them.
// The directory lookups read names only, within fixed bounds, and a name that
// matches more than once is refused as ambiguous.
func OpenSession(home string, uid int, harness, id string) (*File, error) {
	id = strings.ToLower(id)
	if harness != "claude" && harness != "codex" && harness != "qwen" && harness != "pi" {
		return nil, ErrHarness
	}
	if !sessionUUID.MatchString(id) {
		return nil, ErrRefused
	}
	if !sessionsearch.OwnerSupported(uid) || !pathIsAbs(home) {
		return nil, ErrUnavailable
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer root.Close()
	var rels []string
	var refused bool
	switch harness {
	case "claude":
		rels, refused, err = claudeCandidates(root, uid, id)
	case "codex":
		rels, refused, err = codexCandidates(root, uid, id)
	case "qwen":
		rels, refused, err = qwenCandidates(root, uid, id)
	case "pi":
		rels, refused, err = piCandidates(root, uid, id)
	}
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, rel := range rels {
		if !allowedRel(harness, id, rel) {
			refused = true
			continue
		}
		info, err := root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, ErrUnavailable
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			refused = true
			continue
		}
		matches = append(matches, rel)
	}
	switch {
	case len(matches) > 1:
		return nil, ErrAmbiguous
	case len(matches) == 0 && refused:
		return nil, ErrRefused
	case len(matches) == 0:
		return nil, ErrNotFound
	}
	return openAllowed(root, uid, harness, id, matches[0])
}

// beforeOpen is a test seam for the window between the leaf check and the open.
var beforeOpen func()

// openAllowed re-checks the allowlist and opens with the owner discipline
// shared with session search. os.Root follows a symlink leaf inside the root
// whatever the open flags say, so the leaf is classified with Lstat first and,
// after the open, the descriptor must be that same file: a path swapped for a
// link in between opens something else and is refused.
func openAllowed(root *os.Root, uid int, harness, id, rel string) (*File, error) {
	if !allowedRel(harness, id, rel) {
		return nil, ErrRefused
	}
	before, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, ErrRefused
	}
	if beforeOpen != nil {
		beforeOpen()
	}
	f, err := sessionsearch.OpenOwned(root, rel, uid, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, ErrRefused
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, ErrRefused
	}
	return &File{f: f}, nil
}

func pathIsAbs(p string) bool { return filepath.IsAbs(p) }

// dirNames lists up to max names of an owned directory. ok is false when the
// directory does not exist.
func dirNames(root *os.Root, uid int, rel string, max int) (names []os.DirEntry, ok bool, err error) {
	d, err := sessionsearch.OpenOwned(root, rel, uid, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, ErrRefused
	}
	defer d.Close()
	entries, err := d.ReadDir(max + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, ErrUnavailable
	}
	if len(entries) > max {
		return nil, false, ErrUnavailable
	}
	return entries, true, nil
}

func claudeCandidates(root *os.Root, uid int, id string) (rels []string, refused bool, err error) {
	entries, ok, err := dirNames(root, uid, claudeProjects, maxProjectDirs)
	if err != nil || !ok {
		return nil, false, err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			if e.Type()&os.ModeSymlink != 0 {
				refused = true
			}
			continue
		}
		rels = append(rels, claudeProjects+"/"+e.Name()+"/"+id+".jsonl")
	}
	return rels, refused, nil
}

// qwenCandidates lists project directory names and names the one chat file each
// could hold. The chats directory is classified with Lstat so a link there is
// refused, and cannot turn a real session into an ambiguous one.
func qwenCandidates(root *os.Root, uid int, id string) (rels []string, refused bool, err error) {
	entries, ok, err := dirNames(root, uid, qwenProjects, maxProjectDirs)
	if err != nil || !ok {
		return nil, false, err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			if e.Type()&os.ModeSymlink != 0 {
				refused = true
			}
			continue
		}
		chats := qwenProjects + "/" + e.Name() + "/chats"
		info, err := root.Lstat(chats)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, ErrUnavailable
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			refused = true
			continue
		}
		rels = append(rels, chats+"/"+id+".jsonl")
	}
	return rels, refused, nil
}

// piCandidates lists the per-directory folder names of pi's sessions directory
// and, in each, the file names that carry exactly this session id. Only names
// are read, within fixed totals; a directory entry that is a link is refused
// and a folder whose name is not pi's encoding is ignored. A name that matches
// is returned as a candidate whatever its type: OpenSession then classifies it
// with Lstat and refuses a link.
func piCandidates(root *os.Root, uid int, id string) (rels []string, refused bool, err error) {
	dirs, ok, err := dirNames(root, uid, piSessions, maxProjectDirs)
	if err != nil || !ok {
		return nil, false, err
	}
	total := 0
	for _, d := range dirs {
		if d.Type()&os.ModeSymlink != 0 {
			refused = true
			continue
		}
		if !d.IsDir() || !piDirName.MatchString(d.Name()) {
			continue
		}
		dir := piSessions + "/" + d.Name()
		names, ok, err := dirNames(root, uid, dir, maxPiDirNames)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		if total += len(names); total > maxPiTotalNames {
			return nil, false, ErrUnavailable
		}
		for _, n := range names {
			if m := piFile.FindStringSubmatch(n.Name()); len(m) == 2 && m[1] == id {
				rels = append(rels, dir+"/"+n.Name())
			}
		}
	}
	return rels, refused, nil
}

// uuidV7Time returns the creation time embedded in a version 7 identifier.
func uuidV7Time(id string) (time.Time, bool) {
	if len(id) != 36 || id[14] != '7' {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(id[0:8]+id[9:13], 16, 64)
	if err != nil || ms <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(ms).UTC(), true
}

func codexCandidates(root *os.Root, uid int, id string) (rels []string, refused bool, err error) {
	var days []string
	if t, ok := uuidV7Time(id); ok {
		for _, d := range []int{-1, 0, 1} {
			days = append(days, t.AddDate(0, 0, d).Format("2006/01/02"))
		}
	} else {
		days, err = codexDayDirs(root, uid)
		if err != nil {
			return nil, false, err
		}
	}
	for _, day := range days {
		dir := codexSessionDir + "/" + day
		entries, ok, err := dirNames(root, uid, dir, maxDirNames)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		for _, e := range entries {
			m := codexRollup.FindStringSubmatch(e.Name())
			if len(m) == 2 && m[1] == id {
				rels = append(rels, dir+"/"+e.Name())
			}
		}
	}
	return rels, false, nil
}

// codexDayDirs lists date directories by name, bounded, for an identifier
// that carries no creation time.
func codexDayDirs(root *os.Root, uid int) ([]string, error) {
	var days []string
	visited := 0
	years, ok, err := dirNames(root, uid, codexSessionDir, 256)
	if err != nil || !ok {
		return nil, err
	}
	for _, y := range years {
		if !y.IsDir() || !digits.MatchString(y.Name()) || len(y.Name()) != 4 {
			continue
		}
		months, ok, err := dirNames(root, uid, codexSessionDir+"/"+y.Name(), 64)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, m := range months {
			if !m.IsDir() || !digits.MatchString(m.Name()) || len(m.Name()) != 2 {
				continue
			}
			ds, ok, err := dirNames(root, uid, codexSessionDir+"/"+y.Name()+"/"+m.Name(), 64)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			for _, d := range ds {
				if !d.IsDir() || !digits.MatchString(d.Name()) || len(d.Name()) != 2 {
					continue
				}
				if visited++; visited > maxDayDirs {
					return nil, ErrUnavailable
				}
				days = append(days, fmt.Sprintf("%s/%s/%s", y.Name(), m.Name(), d.Name()))
			}
		}
	}
	return days, nil
}

// OpenReader opens the transcript of one bound session for any supported
// harness: a session file for most, the one opencode database for opencode, or
// the one conversation database for Antigravity. It is what the node's own
// opener calls after resolving the owner. The returned close function releases
// the file or the database connection.
func OpenReader(home string, uid int, harness, id string) (*Reader, func() error, error) {
	if harness == "antigravity" {
		db, err := OpenAntigravity(home, uid, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := NewAntigravityReader(id, db)
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		return reader, db.Close, nil
	}
	if harness == "opencode" {
		db, err := OpenOpencode(home, uid, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := NewDBReader(id, db)
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		return reader, db.Close, nil
	}
	file, err := OpenSession(home, uid, harness, id)
	if err != nil {
		return nil, nil, err
	}
	reader, err := NewReader(harness, id, file)
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return reader, file.Close, nil
}
