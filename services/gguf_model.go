// services/gguf_model.go
//
// Model-file selection for the llama-server engines (aceteam-ai/citadel-cli#2201,
// slice of #2171). llamacpp and bonsai are bring-your-own-GGUF engines: the
// compose command is `--model /models/${LLAMACPP_MODEL}` (BONSAI_MODEL), so the
// value persisted for a SERVICE_START must be a path RELATIVE to the engine's
// model store, and for a sharded GGUF it must be shard 00001 (llama-server
// loads the remaining shards from the same directory itself).
//
// ResolveGGUFModel is the one authority that turns whatever reference a job
// carries into that persisted value. It is pure over a store directory (plus an
// optional repo-to-files lookup), so the job path and any later caller agree.
package services

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// modelFileExts maps the engines whose served model is one file under their
// model store (EngineCacheDirs family CacheFamilyGGUFDir) to its extension.
var modelFileExts = map[string]string{
	"llamacpp":   ".gguf",
	"llamampere": ".gguf",
	"bonsai":     ".gguf",
	"basalt":     ".basalt",
}

// IsModelFileEngine reports whether name serves a model file selected by a path
// under its model store, so a SERVICE_START model goes through ResolveModelFile.
func IsModelFileEngine(name string) bool { return modelFileExts[name] != "" }

// ModelFileExt returns the extension of the model files name serves, or "".
func ModelFileExt(name string) string { return modelFileExts[name] }

// ResolveModelFile resolves ref to the file engine should load: ResolveGGUFModel
// for the llama-server engines, ResolveBasaltPack for basalt.
func ResolveModelFile(engine, storeDir, ref string, repoFiles func(name string) []string) (string, error) {
	if engine == "basalt" {
		return ResolveBasaltPack(storeDir, ref, repoFiles)
	}
	return ResolveGGUFModel(storeDir, ref, repoFiles)
}

// Refusal classes, wrapped (errors.Is) by the errors ResolveGGUFModel returns.
var (
	ErrGGUFInvalidRef   = errors.New("invalid model reference")
	ErrGGUFOutsideStore = errors.New("model path is outside the model store")
	ErrGGUFNotFound     = errors.New("model not found in the model store")
	ErrGGUFAmbiguous    = errors.New("model reference is ambiguous")
	ErrGGUFIncomplete   = errors.New("sharded model is incomplete")
	ErrGGUFScanBound    = errors.New("model store is too large to scan")
)

const (
	// ggufScanMaxEntries bounds the store walk (files and directories both) so a
	// huge or hostile tree cannot stall a job; a store past the bound needs an
	// exact path.
	ggufScanMaxEntries = 20000
	// ggufScanMaxDepth bounds directory nesting below the store root.
	ggufScanMaxDepth = 8
	// ggufListMax caps how many candidates an ambiguity error names.
	ggufListMax = 10
)

var (
	// ggufRefPattern is the accepted reference charset: it keeps the value safe
	// in an env file and in compose's whitespace-split command, and it is a
	// subset of the persisted-model allowlist (modelIDPattern in internal/jobs),
	// so a reference accepted here is never refused at persistence. ':' separates
	// an optional quantization (repo:Q4_K_M).
	ggufRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]*$`)
	// GGUFRelPattern is the same charset without ':', for the file actually
	// persisted (a file whose name falls outside it cannot be passed safely).
	GGUFRelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	// ggufQuantRe is the accepted quantization charset.
	ggufQuantRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// ggufShardRe splits a shard stem: <prefix>-00001-of-00003.
	ggufShardRe = regexp.MustCompile(`^(.+)-(\d{5})-of-(\d{5})$`)
)

// ggufUnit is one loadable model: a single .gguf file, or a complete sharded
// set represented by its first shard.
type ggufUnit struct {
	rel   string   // the path to persist: the single file or shard 00001
	files []string // every file of the unit (all shards)
	dir   string   // directory of rel, "" at the store root
	stem  string   // file stem without extension or shard suffix
}

// scopeKey is the unit's path without extension or shard suffix.
func (u ggufUnit) scopeKey() string {
	if u.dir == "" {
		return u.stem
	}
	return u.dir + "/" + u.stem
}

// GGUFScopeKey returns rel, a full repo-relative file path with an extension,
// without that extension and, for a shard, without its -00001-of-00003 suffix,
// in the form ResolveGGUFModel matches quantizations against. internal/jobs uses
// it to pick one quantization's exact files from a repo tree the same way this
// package scopes store units.
func GGUFScopeKey(rel string) string {
	stem := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	if m := ggufShardRe.FindStringSubmatch(stem); m != nil {
		stem = m[1]
	}
	if dir := path.Dir(rel); dir != "." {
		return dir + "/" + stem
	}
	return stem
}

// ResolveGGUFModel resolves ref to the file llama-server should load, returned
// as a slash path relative to storeDir.
//
//   - An exact relative path to a .gguf file is used as is. A shard other than
//     00001 is refused (name the first shard), as is an incomplete sharded set.
//   - Otherwise ref names a model: a repo id (resolved through repoFiles, the
//     files recorded for that pull, when it returns any), a directory or file
//     stem under the store, or a quantization token such as Q4_K_M. A sharded
//     set resolves to its shard 00001, a single file to itself. "name:quant"
//     narrows a name to the files carrying that quantization.
//   - More than one candidate is ErrGGUFAmbiguous and the candidates are listed.
//
// A reference with an absolute path, a ".." segment or a charset outside the
// accepted set is ErrGGUFInvalidRef. Every file access goes through os.Root, so
// a symlink leaving the store is refused (ErrGGUFOutsideStore) rather than
// followed. mmproj (vision projector) files are never candidates, and a draft
// model or embedding side file is set aside when a main model also matches
// (PreferMainGGUF).
func ResolveGGUFModel(storeDir, ref string, repoFiles func(name string) []string) (string, error) {
	name, quant, err := ParseGGUFRef(ref)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(storeDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: the model store does not exist yet (pull the model first)", ErrGGUFNotFound)
		}
		return "", fmt.Errorf("open model store: %w", err)
	}
	defer root.Close()

	if quant == "" && strings.HasSuffix(strings.ToLower(name), ".gguf") {
		return resolveExactGGUF(root, name)
	}
	if strings.HasSuffix(strings.ToLower(name), ".gguf") {
		return "", fmt.Errorf("%w: %q names a file, so a quantization cannot be added", ErrGGUFInvalidRef, ref)
	}

	// aceteam-ai/citadel-cli#2238: when the reference names a repo whose files
	// are known, narrow the walk to the directories holding those files instead
	// of scanning the whole store -- a large shared hub cache around the repo
	// must not hit the scan bound before the narrowing runs.
	var repoSet map[string]bool
	scanDirs := []string{"."}
	if repoFiles != nil {
		if files := repoFiles(name); len(files) > 0 {
			repoSet = map[string]bool{}
			for _, f := range files {
				repoSet[f] = true
			}
			scanDirs = ggufScanDirs(files)
		}
	}

	units, unusable, incomplete, err := scanGGUFUnits(root, scanDirs)
	if err != nil {
		return "", err
	}

	inScope := func(u ggufUnit) bool {
		if repoSet != nil {
			for _, f := range u.files {
				if repoSet[f] {
					return true
				}
			}
			return false
		}
		return u.dir == name || strings.HasPrefix(u.dir, name+"/") ||
			hasNamePrefix(u.scopeKey(), name) ||
			(!strings.Contains(name, "/") && hasNamePrefix(u.stem, name))
	}

	// pick selects the units (complete or not) the reference names.
	pick := func(all []ggufUnit) []ggufUnit {
		var out []ggufUnit
		for _, u := range all {
			if !inScope(u) {
				continue
			}
			if quant != "" && !HasQuantToken(u.scopeKey(), quant) {
				continue
			}
			out = append(out, u)
		}
		// A bare reference that names nothing as a scope is tried as a
		// quantization token across the whole store.
		if len(out) == 0 && quant == "" && repoSet == nil {
			for _, u := range all {
				if HasQuantToken(u.scopeKey(), name) {
					out = append(out, u)
				}
			}
		}
		return out
	}
	matches := PreferMainGGUF(pick(units), func(u ggufUnit) string { return u.rel })

	switch len(matches) {
	case 0:
		return "", notFoundGGUF(ref, pick(incomplete), unusable)
	case 1:
		return finishGGUF(root, matches[0])
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].rel < matches[j].rel })
	list := make([]string, 0, len(matches))
	for _, m := range matches {
		list = append(list, m.rel)
	}
	shown := list
	more := ""
	if len(shown) > ggufListMax {
		more = fmt.Sprintf(" (and %d more)", len(shown)-ggufListMax)
		shown = shown[:ggufListMax]
	}
	return "", fmt.Errorf("%w: %q matches %d models: %s%s; send <repo>:<QUANT> (for example %q) or an allow_patterns filter, or give the exact file path",
		ErrGGUFAmbiguous, ref, len(list), strings.Join(shown, ", "), more, name+":Q4_K_M")
}

// PreferMainGGUF drops companion files (a dflash draft model, a per-layer
// embedding file) from items when something else matches too, so a repo that
// ships its drafter beside the model still resolves by repo id
// (aceteam-ai/citadel-cli#2612). When only companions match, items is returned
// unchanged: naming one still works.
func PreferMainGGUF[T any](items []T, rel func(T) string) []T {
	var main []T
	for _, it := range items {
		if !isGGUFCompanion(rel(it)) {
			main = append(main, it)
		}
	}
	if len(main) == 0 {
		return items
	}
	return main
}

// isGGUFCompanion reports whether the file name carries a `ple` or `dflash`
// token (upstream writes qwen4_ple_q8_0.gguf and Model-Dflash2-Q5_K_M.gguf).
func isGGUFCompanion(rel string) bool {
	for _, tok := range strings.FieldsFunc(strings.ToLower(path.Base(rel)), func(r rune) bool { return strings.ContainsRune("-_.", r) }) {
		if tok == "ple" || strings.HasPrefix(tok, "dflash") {
			return true
		}
	}
	return false
}

// ParseGGUFRef validates ref and splits an optional ":quant" suffix. It is the
// one grammar MODEL_CACHE_PULL and SERVICE_START share, so a reference accepted
// by one is accepted by the other.
func ParseGGUFRef(ref string) (name, quant string, err error) {
	name = ref
	if i := strings.Index(ref, ":"); i >= 0 {
		name = ref[:i]
	}
	if strings.HasPrefix(ref, "/") || strings.Contains(ref, `\`) || strings.HasPrefix(ref, "~") {
		return "", "", fmt.Errorf("%w: %q must be a relative path inside the model store", ErrGGUFOutsideStore, ref)
	}
	if name != "" {
		for _, seg := range strings.Split(name, "/") {
			if seg == ".." {
				return "", "", fmt.Errorf("%w: %q must be a relative path inside the model store", ErrGGUFOutsideStore, ref)
			}
		}
	}
	if ref == "" || !ggufRefPattern.MatchString(ref) {
		return "", "", fmt.Errorf("%w: %q (use letters, digits and . _ - / with an optional :quantization)", ErrGGUFInvalidRef, ref)
	}
	if i := strings.Index(ref, ":"); i >= 0 {
		quant = ref[i+1:]
		if strings.Contains(quant, ":") || !ggufQuantRe.MatchString(quant) || name == "" {
			return "", "", fmt.Errorf("%w: %q (expected name:quantization)", ErrGGUFInvalidRef, ref)
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." {
			return "", "", fmt.Errorf("%w: %q has an empty or . path segment", ErrGGUFInvalidRef, ref)
		}
	}
	return name, quant, nil
}

// resolveExactGGUF validates an exact relative file path.
func resolveExactGGUF(root *os.Root, rel string) (string, error) {
	if !GGUFRelPattern.MatchString(rel) {
		return "", fmt.Errorf("%w: %q", ErrGGUFInvalidRef, rel)
	}
	if strings.HasPrefix(strings.ToLower(path.Base(rel)), "mmproj") {
		return "", fmt.Errorf("%w: %q is a vision projector, not a model", ErrGGUFInvalidRef, rel)
	}
	if err := requireRegularInStore(root, rel); err != nil {
		return "", err
	}
	stem := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	if m := ggufShardRe.FindStringSubmatch(stem); m != nil {
		shard, _ := strconv.Atoi(m[2])
		total, _ := strconv.Atoi(m[3])
		if shard != 1 {
			first := path.Join(path.Dir(rel), fmt.Sprintf("%s-%05d-of-%05d.gguf", m[1], 1, total))
			return "", fmt.Errorf("%w: %q is shard %d of a sharded set; name the first shard %q", ErrGGUFInvalidRef, rel, shard, first)
		}
		u := ggufUnit{rel: rel, dir: dirOrEmpty(rel), stem: m[1]}
		for i := 1; i <= total; i++ {
			u.files = append(u.files, path.Join(path.Dir(rel), fmt.Sprintf("%s-%05d-of-%05d.gguf", m[1], i, total)))
		}
		return finishGGUF(root, u)
	}
	return rel, nil
}

func dirOrEmpty(rel string) string {
	if d := path.Dir(rel); d != "." {
		return d
	}
	return ""
}

// requireRegularInStore stats rel through the root: an escaping symlink is
// ErrGGUFOutsideStore, a missing file ErrGGUFNotFound, a non-file is refused.
func requireRegularInStore(root *os.Root, rel string) error {
	fi, err := root.Stat(rel)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%w: %q", ErrGGUFNotFound, rel)
		case errors.Is(err, fs.ErrPermission):
			return fmt.Errorf("cannot read %q: permission denied", rel)
		case errors.Is(err, syscall.ELOOP):
			return fmt.Errorf("%w: %q is a symlink loop", ErrGGUFInvalidRef, rel)
		case strings.Contains(err.Error(), "escapes"):
			return fmt.Errorf("%w: %q", ErrGGUFOutsideStore, rel)
		}
		return fmt.Errorf("cannot stat %q in the model store: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrGGUFInvalidRef, rel)
	}
	return nil
}

// finishGGUF verifies every file of the chosen unit is a regular file inside
// the store and that the persisted path is safe to pass through env and compose.
func finishGGUF(root *os.Root, u ggufUnit) (string, error) {
	if !GGUFRelPattern.MatchString(u.rel) {
		return "", fmt.Errorf("%w: %q has characters that cannot be passed to the engine", ErrGGUFInvalidRef, u.rel)
	}
	files := u.files
	if len(files) == 0 {
		files = []string{u.rel}
	}
	for _, f := range files {
		if err := requireRegularInStore(root, f); err != nil {
			if errors.Is(err, ErrGGUFNotFound) {
				return "", fmt.Errorf("%w: %q is missing %q", ErrGGUFIncomplete, u.rel, f)
			}
			return "", err
		}
	}
	return u.rel, nil
}

// ggufScanDirs narrows the store walk to the directories that hold the repo's
// files (aceteam-ai/citadel-cli#2238): one entry per distinct directory, with
// any directory nested inside another dropped so no entry is walked twice (a
// duplicate unit would corrupt the ambiguity count).
func ggufScanDirs(files []string) []string {
	set := map[string]bool{}
	for _, f := range files {
		d := dirOrEmpty(f)
		if d == "" {
			d = "."
		}
		set[d] = true
	}
	// The whole store is already the widest walk: nested entries cannot narrow
	// it, and walking it twice would duplicate units (#2238).
	if set["."] {
		return []string{"."}
	}
	dirs := make([]string, 0, len(set))
	for d := range set {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var out []string
	for _, d := range dirs {
		nested := false
		for _, o := range dirs {
			if o != d && strings.HasPrefix(d, o+"/") {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, d)
		}
	}
	return out
}

// scanGGUFUnits walks dirs (store-relative, "." for the whole store) and
// groups files into loadable units. It returns the names of files it could not
// use and of incomplete shard sets.
func scanGGUFUnits(root *os.Root, dirs []string) (units []ggufUnit, unusable []string, incomplete []ggufUnit, err error) {
	type group struct {
		dir, prefix string
		total       int
		shards      map[int]string
	}
	groups := map[string]*group{}
	seen := 0
	walk := func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil // unreadable or absent entry: not a candidate
		}
		if p == "." {
			return nil
		}
		seen++
		if seen > ggufScanMaxEntries {
			return fmt.Errorf("%w: more than %d entries; give the exact file path", ErrGGUFScanBound, ggufScanMaxEntries)
		}
		base := d.Name()
		if strings.HasPrefix(base, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if strings.Count(p, "/") >= ggufScanMaxDepth {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(base), ".gguf") || strings.HasPrefix(strings.ToLower(base), "mmproj") {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if fi, serr := root.Stat(p); serr != nil || !fi.Mode().IsRegular() {
				unusable = append(unusable, p+" (symlink outside the store)")
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		stem := strings.TrimSuffix(base, path.Ext(base))
		fileDir := dirOrEmpty(p)
		if m := ggufShardRe.FindStringSubmatch(stem); m != nil {
			shard, _ := strconv.Atoi(m[2])
			total, _ := strconv.Atoi(m[3])
			key := fileDir + "|" + m[1] + "|" + m[3]
			g := groups[key]
			if g == nil {
				g = &group{dir: fileDir, prefix: m[1], total: total, shards: map[int]string{}}
				groups[key] = g
			}
			g.shards[shard] = p
			return nil
		}
		if !GGUFRelPattern.MatchString(p) {
			unusable = append(unusable, p+" (unsupported characters in the name)")
			return nil
		}
		units = append(units, ggufUnit{rel: p, files: []string{p}, dir: fileDir, stem: stem})
		return nil
	}
	for _, dir := range dirs {
		if walkErr := fs.WalkDir(root.FS(), dir, walk); walkErr != nil {
			return nil, nil, nil, walkErr
		}
	}
	for _, g := range groups {
		var files []string
		complete := g.total > 0
		for i := 1; i <= g.total; i++ {
			f, ok := g.shards[i]
			if !ok {
				complete = false
				break
			}
			files = append(files, f)
		}
		if !complete {
			present := make([]string, 0, len(g.shards))
			for _, f := range g.shards {
				present = append(present, f)
			}
			sort.Strings(present)
			incomplete = append(incomplete, ggufUnit{rel: path.Join(g.dir, g.prefix), files: present, dir: g.dir, stem: g.prefix})
			continue
		}
		if !GGUFRelPattern.MatchString(files[0]) {
			unusable = append(unusable, files[0]+" (unsupported characters in the name)")
			continue
		}
		units = append(units, ggufUnit{rel: files[0], files: files, dir: g.dir, stem: g.prefix})
	}
	sort.Strings(unusable)
	sort.Slice(incomplete, func(i, j int) bool { return incomplete[i].rel < incomplete[j].rel })
	return units, unusable, incomplete, nil
}

// notFoundGGUF builds the no-match error. incomplete is only the incomplete
// shard sets the reference itself names; an unrelated partial set elsewhere in
// the store must not mask a plain not-found.
func notFoundGGUF(ref string, incomplete []ggufUnit, unusable []string) error {
	if len(incomplete) > 0 {
		labels := make([]string, 0, len(incomplete))
		for _, u := range incomplete {
			labels = append(labels, u.rel)
		}
		return fmt.Errorf("%w: sharded sets without every shard present: %s", ErrGGUFIncomplete, strings.Join(labels, ", "))
	}
	extra := ""
	if len(unusable) > 0 {
		extra = "; unusable files: " + strings.Join(unusable, ", ")
	}
	return fmt.Errorf("%w: no GGUF matches %q%s", ErrGGUFNotFound, ref, extra)
}

// hasNamePrefix reports whether key equals name or continues it at a - or .
// boundary (name "Qwen3-8B" selects "Qwen3-8B-Q4_K_M" but not "Qwen3-8Bx").
func hasNamePrefix(key, name string) bool {
	if key == name {
		return true
	}
	return strings.HasPrefix(key, name) && strings.ContainsRune("-.", rune(key[len(name)]))
}

// HasQuantToken reports whether key (a path without extension or shard suffix)
// carries quant as a whole token: bounded by the start or end of the path or by
// one of - . / (so Q4_K does not match Q4_K_M). The comparison ignores case.
func HasQuantToken(key, quant string) bool {
	k, q := strings.ToLower(key), strings.ToLower(quant)
	for from := 0; from <= len(k)-len(q); {
		i := strings.Index(k[from:], q)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(q)
		if (i == 0 || strings.ContainsRune("-./", rune(k[i-1]))) &&
			(end == len(k) || strings.ContainsRune("-./", rune(k[end]))) {
			return true
		}
		from = i + 1
	}
	return false
}
