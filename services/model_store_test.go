package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// fakeStoreStat installs a statStoreDir seam reporting the given owner and mode
// for every path, and restores it at cleanup. A test cannot chown, so a foreign
// owner is simulated here.
func fakeStoreStat(t *testing.T, st storeDirStat) {
	t.Helper()
	orig := statStoreDir
	t.Cleanup(func() { statStoreDir = orig })
	statStoreDir = func(string) (storeDirStat, error) { return st, nil }
}

func newStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func cfgFor(engine, root string, allow ...string) ModelStoreConfig {
	return ModelStoreConfig{Roots: map[string]string{engine: root}, AllowForeignOwner: allow}
}

func TestResolveModelStoreUnsetIsTheDefaultUntouched(t *testing.T) {
	def := filepath.Join(t.TempDir(), "citadel-cache", "llamacpp") // does not exist
	s, err := ResolveModelStore("llamacpp", ModelStoreConfig{}, def)
	if err != nil {
		t.Fatal(err)
	}
	if s.Custom || s.Root != def || !s.Owned || s.ReadOnly() {
		t.Fatalf("unset store = %+v, want the owned default %s", s, def)
	}
	if !strings.HasSuffix(s.Describe(), "(default)") {
		t.Errorf("Describe() = %q", s.Describe())
	}
	if _, err := os.Stat(def); err == nil {
		t.Error("resolving the default must not create it")
	}
}

func TestResolveModelStoreOwnedDirectory(t *testing.T) {
	dir := newStoreDir(t)
	s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if !s.Custom || s.Root != want || !s.Owned || s.Layout != StoreLayoutEmpty {
		t.Fatalf("store = %+v, want owned empty custom store at %s", s, want)
	}
}

func TestResolveModelStoreRefusals(t *testing.T) {
	tmp := t.TempDir()
	good := newStoreDir(t)
	file := filepath.Join(tmp, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	worldWritable := filepath.Join(tmp, "ww")
	if err := os.Mkdir(worldWritable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(worldWritable, 0o777); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		root string
		want string
	}{
		{"relative", "models/store", "not absolute"},
		{"home shorthand", "~/models", "not absolute"},
		{"dot dot", good + "/../store", ".. segment"},
		{"colon", filepath.Join(tmp, "a:b"), "':'"},
		{"leading space", " " + good, "whitespace"},
		{"control char", good + "\n", "whitespace"},
		{"filesystem root", string(filepath.Separator), "filesystem root"},
		{"missing", filepath.Join(tmp, "nope"), "does not exist"},
		{"not a directory", file, "not a usable directory"},
		{"symlink leaf", link, "symbolic link"},
		{"world writable", worldWritable, "world-writable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", tc.root), "unused")
			if err == nil || !errors.Is(err, ErrModelStoreRefused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tc.want)
			}
		})
	}

	t.Run("unsupported engine", func(t *testing.T) {
		_, err := ResolveModelStore("vllm", cfgFor("vllm", good), "unused")
		if err == nil || !errors.Is(err, ErrModelStoreRefused) || !strings.Contains(err.Error(), "not supported") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestResolveModelStoreForeignOwner(t *testing.T) {
	dir := newStoreDir(t)
	other := processUID() + 1

	t.Run("refused without the allow flag", func(t *testing.T) {
		fakeStoreStat(t, storeDirStat{Perm: 0o755, PermsKnown: true, UID: other, OwnerKnown: true})
		_, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused")
		if err == nil || !errors.Is(err, ErrModelStoreRefused) || !strings.Contains(err.Error(), "model_store_allow_foreign_owner") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("allowed means read-only", func(t *testing.T) {
		fakeStoreStat(t, storeDirStat{Perm: 0o755, PermsKnown: true, UID: other, OwnerKnown: true})
		s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir, "llamacpp"), "unused")
		if err != nil {
			t.Fatal(err)
		}
		if s.Owned || !s.ReadOnly() || s.ReadOnlyReason == "" {
			t.Fatalf("store = %+v, want read-only with a reason", s)
		}
	})
	t.Run("owned but not owner-writable is read-only without the flag", func(t *testing.T) {
		fakeStoreStat(t, storeDirStat{Perm: 0o555, PermsKnown: true, UID: processUID(), OwnerKnown: true})
		s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused")
		if err != nil {
			t.Fatal(err)
		}
		if s.Owned || !s.ReadOnly() {
			t.Fatalf("store = %+v, want read-only", s)
		}
	})
	t.Run("unknown owner (Windows) needs the flag and is read-only", func(t *testing.T) {
		fakeStoreStat(t, storeDirStat{})
		if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused"); err == nil {
			t.Fatal("an unknown owner must be refused without the allow flag")
		}
		s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir, "llamacpp"), "unused")
		if err != nil || s.Owned {
			t.Fatalf("store = %+v, err = %v; want read-only", s, err)
		}
	})
}

func TestValidateModelStoreConfig(t *testing.T) {
	good := newStoreDir(t)
	for name, cfg := range map[string]ModelStoreConfig{
		"unsupported engine key":   {Roots: map[string]string{"ollama": good}},
		"empty path":               {Roots: map[string]string{"llamacpp": "  "}},
		"allow without a root":     {AllowForeignOwner: []string{"llamacpp"}},
		"allow unsupported engine": {Roots: map[string]string{"llamacpp": good}, AllowForeignOwner: []string{"vllm"}},
	} {
		if err := ValidateModelStoreConfig(cfg); err == nil || !errors.Is(err, ErrModelStoreRefused) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if err := ValidateModelStoreConfig(cfgFor("bonsai", good, "bonsai")); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
}

func TestDetectStoreLayout(t *testing.T) {
	dir := newStoreDir(t)
	if got := detectStoreLayout(dir); got != StoreLayoutEmpty {
		t.Errorf("empty = %s", got)
	}
	if err := os.Mkdir(filepath.Join(dir, "models--org--repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := detectStoreLayout(dir); got != StoreLayoutHFHub {
		t.Errorf("hub = %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.gguf"), []byte("g"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectStoreLayout(dir); got != StoreLayoutMixed {
		t.Errorf("mixed = %s", got)
	}
	flat := newStoreDir(t)
	if err := os.WriteFile(filepath.Join(flat, "x.gguf"), []byte("g"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectStoreLayout(flat); got != StoreLayoutGGUFDir {
		t.Errorf("flat = %s", got)
	}
}

// writeHubSnapshot lays out a Hugging Face hub cache the way huggingface_hub
// does: the bytes live in blobs/<sha256> and the snapshot file is a relative
// symlink to it.
func writeHubSnapshot(t *testing.T, root, repo, commit, file string, data []byte) string {
	t.Helper()
	repoDir := filepath.Join(root, "models--"+strings.ReplaceAll(repo, "/", "--"))
	sum := sha256.Sum256(data)
	blob := filepath.Join(repoDir, "blobs", hex.EncodeToString(sum[:]))
	snap := filepath.Join(repoDir, "snapshots", commit, filepath.FromSlash(file))
	for _, d := range []string{filepath.Dir(blob), filepath.Dir(snap)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(blob, data, 0o644); err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(filepath.Dir(snap), blob)
	if err := os.Symlink(rel, snap); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	return hex.EncodeToString(sum[:])
}

func openStore(t *testing.T, dir string) ModelStore {
	t.Helper()
	s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLocateFileFlatLayout(t *testing.T) {
	dir := newStoreDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "m.gguf"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir)
	f, err := s.LocateFile("org/repo", "", "sub/m.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if f.Rel != "sub/m.gguf" || f.Size != 5 || f.Layout != StoreLayoutGGUFDir {
		t.Fatalf("file = %+v", f)
	}
	if _, err := s.LocateFile("org/repo", "", "missing.gguf"); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
	for _, bad := range []string{"", "/abs", "../x", "a/../b", "a//b", "a\\b"} {
		if _, err := s.LocateFile("org/repo", "", bad); err == nil || errors.Is(err, ErrStoreFileNotFound) {
			t.Errorf("path %q: err = %v, want a validation error", bad, err)
		}
	}
}

func TestLocateFileHubLayout(t *testing.T) {
	dir := newStoreDir(t)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	data := []byte("weights-bytes")
	writeHubSnapshot(t, dir, "org/repo", commit, "m-Q4.gguf", data)
	refs := filepath.Join(dir, "models--org--repo", "refs")
	if err := os.MkdirAll(refs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "main"), []byte(commit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir)
	if s.Layout != StoreLayoutHFHub {
		t.Fatalf("layout = %s", s.Layout)
	}
	wantRel := "models--org--repo/snapshots/" + commit + "/m-Q4.gguf"

	// Default revision follows refs/main; the file is found where it lies.
	f, err := s.LocateFile("org/repo", "", "m-Q4.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if f.Rel != wantRel || f.Size != int64(len(data)) || f.Layout != StoreLayoutHFHub {
		t.Fatalf("file = %+v, want %s", f, wantRel)
	}
	// The pinned commit resolves the same snapshot, as does a ref name.
	if f, err = s.LocateFile("org/repo", commit, "m-Q4.gguf"); err != nil || f.Rel != wantRel {
		t.Fatalf("commit lookup = %+v, %v", f, err)
	}
	if f, err = s.LocateFile("org/repo", "main", "m-Q4.gguf"); err != nil || f.Rel != wantRel {
		t.Fatalf("ref lookup = %+v, %v", f, err)
	}
	// A different commit has no snapshot.
	if _, err = s.LocateFile("org/repo", "fedcba9876543210fedcba9876543210fedcba98", "m-Q4.gguf"); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("other commit err = %v", err)
	}
	// A repo that is not in the store.
	if _, err = s.LocateFile("org/other", "", "m-Q4.gguf"); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("other repo err = %v", err)
	}
	// Nothing was copied: the root holds exactly what the fixture wrote.
	var n int
	_ = filepath.WalkDir(dir, func(string, os.DirEntry, error) error { n++; return nil })
	if n != 9 {
		t.Errorf("store gained entries (%d); lookups must not write", n)
	}
}

func TestLocateFileHubWithoutRefs(t *testing.T) {
	dir := newStoreDir(t)
	writeHubSnapshot(t, dir, "org/repo", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "m.gguf", []byte("one"))
	s := openStore(t, dir)
	if _, err := s.LocateFile("org/repo", "", "m.gguf"); err != nil {
		t.Fatalf("a single snapshot without refs/main must resolve: %v", err)
	}
	writeHubSnapshot(t, dir, "org/repo", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "m.gguf", []byte("two"))
	if _, err := s.LocateFile("org/repo", "", "m.gguf"); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("two snapshots and no ref must not guess, err = %v", err)
	}
	if _, err := s.LocateFile("org/repo", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "m.gguf"); err != nil {
		t.Fatalf("a pinned commit resolves: %v", err)
	}
}

func TestLocateFileRefusesSymlinkEscape(t *testing.T) {
	dir := newStoreDir(t)
	outside := filepath.Join(t.TempDir(), "secret.gguf")
	if err := os.WriteFile(outside, []byte("not yours"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leak.gguf")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s := openStore(t, dir)
	_, err := s.LocateFile("org/repo", "", "leak.gguf")
	if err == nil || errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("err = %v, want an escape error that is not 'not found'", err)
	}
	if err := s.VerifySHA256(context.Background(), "leak.gguf", strings.Repeat("0", 64)); err == nil {
		t.Fatal("hashing through an escaping symlink must fail")
	}
}

func TestVerifySHA256(t *testing.T) {
	dir := newStoreDir(t)
	data := []byte("hello model")
	if err := os.WriteFile(filepath.Join(dir, "m.gguf"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	s := openStore(t, dir)
	if err := s.VerifySHA256(context.Background(), "m.gguf", want); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifySHA256(context.Background(), "m.gguf", strings.Repeat("a", 64)); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("err = %v, want a mismatch", err)
	}
	if err := s.VerifySHA256(context.Background(), "m.gguf", "short"); err == nil {
		t.Fatal("a malformed digest must be refused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.VerifySHA256(ctx, "m.gguf", want); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancellation", err)
	}
}

func envValue(env []string, key string) (string, int) {
	val, n := "", 0
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			val, n = v, n+1
		}
	}
	return val, n
}

func TestModelStoreComposeEnv(t *testing.T) {
	ambient := []string{
		"PATH=/bin",
		EnvLlamacppModelStore + "=/etc",
		EnvLlamacppModelStoreMode + "=",
	}
	dir := newStoreDir(t)
	real, _ := filepath.EvalSymlinks(dir)

	t.Run("unset pins explicit empty entries over ambient values", func(t *testing.T) {
		env, err := ModelStoreComposeEnv(ambient, "llamacpp", ModelStoreConfig{}, "unused")
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{EnvLlamacppModelStore, EnvLlamacppModelStoreMode} {
			if v, n := envValue(env, k); v != "" || n != 1 {
				t.Errorf("%s = %q (x%d), want one empty entry", k, v, n)
			}
		}
		if v, _ := envValue(env, "PATH"); v != "/bin" {
			t.Error("unrelated env must be preserved")
		}
	})
	t.Run("owned custom store", func(t *testing.T) {
		env, err := ModelStoreComposeEnv(ambient, "llamacpp", cfgFor("llamacpp", dir), "unused")
		if err != nil {
			t.Fatal(err)
		}
		if v, n := envValue(env, EnvLlamacppModelStore); v != real || n != 1 {
			t.Errorf("path = %q (x%d), want %q", v, n, real)
		}
		if v, _ := envValue(env, EnvLlamacppModelStoreMode); v != "" {
			t.Errorf("mode = %q, want empty for an owned store", v)
		}
	})
	t.Run("read-only custom store", func(t *testing.T) {
		fakeStoreStat(t, storeDirStat{Perm: 0o755, PermsKnown: true, UID: processUID() + 1, OwnerKnown: true})
		env, err := ModelStoreComposeEnv(nil, "bonsai", cfgFor("bonsai", dir, "bonsai"), "unused")
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := envValue(env, EnvBonsaiModelStore); v != real {
			t.Errorf("path = %q", v)
		}
		if v, _ := envValue(env, EnvBonsaiModelStoreMode); v != "ro" {
			t.Errorf("mode = %q, want ro", v)
		}
	})
	t.Run("refused store degrades to empty entries and reports", func(t *testing.T) {
		env, err := ModelStoreComposeEnv(ambient, "llamacpp", cfgFor("llamacpp", "relative/path"), "unused")
		if err == nil || !errors.Is(err, ErrModelStoreRefused) {
			t.Fatalf("err = %v", err)
		}
		if v, n := envValue(env, EnvLlamacppModelStore); v != "" || n != 1 {
			t.Errorf("a refused store must never inject a path (got %q x%d)", v, n)
		}
	})
	t.Run("engine without the field is unchanged", func(t *testing.T) {
		env, err := ModelStoreComposeEnv(ambient, "vllm", ModelStoreConfig{}, "unused")
		if err != nil || len(env) != len(ambient) {
			t.Fatalf("env = %v, err = %v", env, err)
		}
	})
}

// renderVolume applies the compose interpolation forms the model-store mount
// uses (${VAR:-default} and ${VAR:+alt}, where an empty value counts as unset)
// to a volume spec.
func renderVolume(spec string, env map[string]string) string {
	re := regexp.MustCompile(`\$\{([A-Z0-9_]+):([-+])([^}]*)\}`)
	return re.ReplaceAllStringFunc(spec, func(m string) string {
		g := re.FindStringSubmatch(m)
		v := env[g[1]]
		if g[2] == "-" {
			if v == "" {
				return g[3]
			}
			return v
		}
		if v == "" {
			return ""
		}
		return g[3]
	})
}

func composeVolumes(t *testing.T, file, service string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("compose", file))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Volumes []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return doc.Services[service].Volumes
}

// TestModelStoreMountRendersTheOldMountWhenUnset pins the acceptance criterion
// that an unset store renders the same mount as before #2203, and that the
// configured store and the read-only suffix land where they should.
func TestModelStoreMountRendersTheOldMountWhenUnset(t *testing.T) {
	for _, tc := range []struct{ file, service, dir, pathVar, modeVar string }{
		{"llamacpp.yml", "llamacpp", "llamacpp", EnvLlamacppModelStore, EnvLlamacppModelStoreMode},
		{"llamacpp.darwin.yml", "llamacpp", "llamacpp", EnvLlamacppModelStore, EnvLlamacppModelStoreMode},
		{"bonsai.yml", "bonsai", "bonsai", EnvBonsaiModelStore, EnvBonsaiModelStoreMode},
		{"llamampere.yml", "llamampere", "llamacpp", EnvLlamAmpereModelStore, EnvLlamAmpereModelStoreMode},
	} {
		t.Run(tc.file, func(t *testing.T) {
			vols := composeVolumes(t, tc.file, tc.service)
			if len(vols) != 1 {
				t.Fatalf("volumes = %v", vols)
			}
			if got, want := renderVolume(vols[0], nil), "~/citadel-cache/"+tc.dir+":/models"; got != want {
				t.Errorf("ambient-free render = %q, want the pre-#2203 mount %q", got, want)
			}
			// Citadel's own explicit-empty injection renders the same.
			empty := map[string]string{tc.pathVar: "", tc.modeVar: ""}
			if got, want := renderVolume(vols[0], empty), "~/citadel-cache/"+tc.dir+":/models"; got != want {
				t.Errorf("explicit-empty render = %q, want %q", got, want)
			}
			custom := map[string]string{tc.pathVar: "/srv/models", tc.modeVar: ""}
			if got := renderVolume(vols[0], custom); got != "/srv/models:/models" {
				t.Errorf("custom render = %q", got)
			}
			ro := map[string]string{tc.pathVar: "/srv/models", tc.modeVar: "ro"}
			if got := renderVolume(vols[0], ro); got != "/srv/models:/models:ro" {
				t.Errorf("read-only render = %q", got)
			}
			if !ComposeConsumesModelStore(strings.Join(vols, "\n"), tc.service) {
				t.Error("ComposeConsumesModelStore must recognize the template")
			}
		})
	}
	if ComposeConsumesModelStore("volumes:\n  - ~/citadel-cache/llamacpp:/models\n", "llamacpp") {
		t.Error("a pre-#2203 compose file does not consume the store")
	}
}

// TestResolveModelStoreChecksTheResolvedPath: an ancestor symlink can resolve
// to a path the configured string does not show, and the resolved path is what
// reaches the compose volume entry, so it gets the same checks.
func TestResolveModelStoreChecksTheResolvedPath(t *testing.T) {
	tmp := t.TempDir()
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{tmp}, parts...)...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(name, target string) string {
		l := filepath.Join(tmp, name)
		if err := os.Symlink(target, l); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		return l
	}
	colon := mk("host:data", "store")
	newline := mk("line\nbreak", "store")
	// `<dir>:/models` as the RESOLVED path: dir "victim:" containing "models".
	trick := mk("victim:", "models")

	for name, target := range map[string]string{"colon": colon, "newline": newline, "bind trick": trick} {
		t.Run(name, func(t *testing.T) {
			l := link("via-"+strings.ReplaceAll(name, " ", "-"), filepath.Dir(target))
			configured := filepath.Join(l, filepath.Base(target))
			if strings.ContainsAny(configured, ":\n") {
				t.Fatalf("fixture: the configured path must look clean, got %q", configured)
			}
			_, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", configured), "unused")
			if err == nil || !errors.Is(err, ErrModelStoreRefused) || !strings.Contains(err.Error(), "path") {
				t.Fatalf("err = %v, want a refusal on the resolved path", err)
			}
			if _, err := ModelStoreComposeEnv(nil, "llamacpp", cfgFor("llamacpp", configured), "unused"); err == nil {
				t.Fatal("the compose env must carry no path for a refused store")
			}
		})
	}
}

func TestResolveModelStoreRefusesWritableAncestors(t *testing.T) {
	tmp := t.TempDir()
	open := filepath.Join(tmp, "open")
	if err := os.MkdirAll(filepath.Join(open, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", filepath.Join(open, "store")), "unused")
	if err == nil || !errors.Is(err, ErrModelStoreRefused) || !strings.Contains(err.Error(), "parent directory") {
		t.Fatalf("other-writable ancestor: err = %v", err)
	}

	// A group-writable ancestor the running user owns is the private-group norm.
	mine := filepath.Join(tmp, "mine")
	if err := os.MkdirAll(filepath.Join(mine, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mine, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", filepath.Join(mine, "store")), "unused"); err != nil {
		t.Fatalf("own group-writable ancestor refused: %v", err)
	}
	// ...and one owned by someone else is refused, unless the operator opted in
	// with model_store_allow_foreign_owner (the shared setgid cache tree, #2238).
	orig := statStoreDir
	t.Cleanup(func() { statStoreDir = orig })
	statStoreDir = func(p string) (storeDirStat, error) {
		st, err := orig(p)
		if err == nil && p == mine {
			st.UID = processUID() + 1
		}
		return st, err
	}
	if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", filepath.Join(mine, "store")), "unused"); err == nil || !strings.Contains(err.Error(), "parent directory") {
		t.Fatalf("foreign group-writable ancestor without the flag: err = %v", err)
	}
	// With the flag the store resolves, but only read-only: the root itself is
	// the running user's own, yet the flag is the only reason its group-writable
	// ancestor was accepted, and a member of that group could swap the path.
	s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", filepath.Join(mine, "store"), "llamacpp"), "unused")
	if err != nil {
		t.Fatalf("foreign group-writable ancestor with the flag: %v", err)
	}
	if s.Owned || !s.ReadOnly() || !strings.Contains(s.ReadOnlyReason, "model_store_allow_foreign_owner") {
		t.Fatalf("store = %+v, want a read-only store with a reason naming the flag", s)
	}
}

// fakeProcessGID points the process effective-group seam at a fixed GID (#2238).
func fakeProcessGID(t *testing.T, gid int) {
	t.Helper()
	orig := processGID
	t.Cleanup(func() { processGID = orig })
	processGID = func() int { return gid }
}

// TestResolveModelStoreAncestorGroupCheck (#2238): a group-writable, non-sticky
// ancestor owned by the running user is accepted only when its group is the
// process's effective group; one owned by someone else -- the shared setgid
// cache tree the feature targets -- only under model_store_allow_foreign_owner.
func TestResolveModelStoreAncestorGroupCheck(t *testing.T) {
	dir := newStoreDir(t)
	groupStat := storeDirStat{Perm: 0o775, PermsKnown: true, OwnerKnown: true, GID: 42, GroupKnown: true}

	t.Run("own group-writable ancestor whose group is the process group is accepted", func(t *testing.T) {
		st := groupStat
		st.UID = processUID()
		fakeStoreStat(t, st)
		fakeProcessGID(t, 42)
		if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused"); err != nil {
			t.Fatalf("err = %v, want acceptance", err)
		}
	})

	t.Run("own group-writable ancestor whose group is not the process group is refused unless the flag allows it", func(t *testing.T) {
		st := groupStat
		st.UID = processUID()
		fakeStoreStat(t, st)
		fakeProcessGID(t, 7)
		if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused"); err == nil || !strings.Contains(err.Error(), "parent directory") {
			t.Fatalf("err = %v, want a refusal naming the parent directory", err)
		}
		// The flag accepts the ancestor but must not make the store writable.
		s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir, "llamacpp"), "unused")
		if err != nil {
			t.Fatalf("with the flag: %v", err)
		}
		if s.Owned || !s.ReadOnly() || !strings.Contains(s.ReadOnlyReason, "model_store_allow_foreign_owner") {
			t.Fatalf("store = %+v, want a read-only store with a reason naming the flag", s)
		}
	})

	t.Run("foreign group-writable ancestor needs the allow flag", func(t *testing.T) {
		st := groupStat
		st.UID = processUID() + 1
		fakeStoreStat(t, st)
		fakeProcessGID(t, 42)
		if _, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir), "unused"); err == nil || !strings.Contains(err.Error(), "parent directory") {
			t.Fatalf("err = %v, want a refusal without the flag", err)
		}
		s, err := ResolveModelStore("llamacpp", cfgFor("llamacpp", dir, "llamacpp"), "unused")
		if err != nil {
			t.Fatalf("with the flag: %v", err)
		}
		if !s.ReadOnly() || s.ReadOnlyReason == "" {
			t.Fatalf("store = %+v, want a read-only store with a reason", s)
		}
	})
}

func TestLocateFilePinnedRevisionIgnoresFlatFiles(t *testing.T) {
	dir := newStoreDir(t)
	if err := os.WriteFile(filepath.Join(dir, "m.gguf"), []byte("flat impostor"), 0o644); err != nil {
		t.Fatal(err)
	}
	const commit = "0123456789abcdef0123456789abcdef01234567"
	writeHubSnapshot(t, dir, "org/repo", commit, "m.gguf", []byte("pinned"))
	s := openStore(t, dir)

	f, err := s.LocateFile("org/repo", "", "m.gguf")
	if err != nil || f.Layout != StoreLayoutGGUFDir {
		t.Fatalf("unpinned lookup = %+v, %v; the flat file wins without a revision", f, err)
	}
	f, err = s.LocateFile("org/repo", commit, "m.gguf")
	if err != nil || f.Layout != StoreLayoutHFHub || f.Size != int64(len("pinned")) {
		t.Fatalf("pinned lookup = %+v, %v; the snapshot must win", f, err)
	}
	// With no matching snapshot a flat file must not satisfy the pin.
	if _, err := s.LocateFile("org/repo", "fedcba9876543210fedcba9876543210fedcba98", "m.gguf"); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("pin with no snapshot err = %v", err)
	}
}

func TestSnapshotFiles(t *testing.T) {
	dir := newStoreDir(t)
	const commit = "0123456789abcdef0123456789abcdef01234567"
	writeHubSnapshot(t, dir, "org/repo", commit, "m-Q4.gguf", []byte("a"))
	writeHubSnapshot(t, dir, "org/repo", commit, "sub/tok.json", []byte("b"))
	if err := os.WriteFile(filepath.Join(dir, "models--org--repo", "refs-placeholder"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir)
	got, err := s.SnapshotFiles("org/repo", "")
	if err != nil {
		t.Fatal(err)
	}
	base := "models--org--repo/snapshots/" + commit + "/"
	if len(got) != 2 || got[0] != base+"m-Q4.gguf" || got[1] != base+"sub/tok.json" {
		t.Fatalf("files = %v", got)
	}
	if _, err := s.SnapshotFiles("org/none", ""); !errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("absent repo err = %v", err)
	}
}

func TestHubLookupReportsASymlinkedRepoDirEscape(t *testing.T) {
	dir := newStoreDir(t)
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(filepath.Join(outside, "snapshots", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "models--org--repo")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s := openStore(t, dir)
	for _, rev := range []string{"", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
		_, err := s.LocateFile("org/repo", rev, "m.gguf")
		if err == nil || errors.Is(err, ErrStoreFileNotFound) {
			t.Fatalf("revision %q: err = %v, want an escape error that is not 'not found'", rev, err)
		}
	}
	if _, err := s.SnapshotFiles("org/repo", ""); err == nil || errors.Is(err, ErrStoreFileNotFound) {
		t.Fatalf("SnapshotFiles err = %v", err)
	}
}
