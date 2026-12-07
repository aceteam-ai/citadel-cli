package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// ---- specs -----------------------------------------------------------------

func TestParseSpec(t *testing.T) {
	cases := []struct {
		in, engine, model string
		wantErr           string
	}{
		{"granite-docling", "granite-docling", engine.GraniteDoclingModel2B, ""},
		{"granite-docling:2b", "granite-docling", engine.GraniteDoclingModel2B, ""},
		{"granite-docling:500M", "granite-docling", engine.GraniteDoclingModel500M, ""},
		{"granite-docling:" + engine.GraniteDoclingModel500M, "granite-docling", engine.GraniteDoclingModel500M, ""},
		{"unlimited-ocr", "unlimited-ocr", "baidu/Unlimited-OCR", ""},
		{"unlimited-ocr:other", "", "", "do not name one"},
		{"granite-docling:7b", "", "", "not a granite-docling model"},
		{"vllm", "", "", "not a document_parse engine"},
		{"", "", "", "empty engine"},
	}
	for _, c := range cases {
		got, err := ParseSpec(c.in)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("ParseSpec(%q) err = %v, want %q", c.in, err, c.wantErr)
			}
			continue
		}
		if err != nil || got.Engine != c.engine || got.Model != c.model {
			t.Errorf("ParseSpec(%q) = %+v, %v", c.in, got, err)
		}
	}
	if _, err := ParseSpecs([]string{"granite-docling:2b", "granite-docling"}); err == nil {
		t.Error("a duplicate spec must be refused")
	}
	if got := DefaultSpecs(); len(got) != 3 {
		t.Errorf("default specs = %v", got)
	}
}

// ---- pages -----------------------------------------------------------------

func TestLoadPageSet(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSample(dir); err != nil {
		t.Fatal(err)
	}
	a, err := LoadPageSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadPageSet(dir)
	if err != nil || a.Digest != b.Digest || len(a.Digest) != 64 {
		t.Fatalf("digest not stable: %q vs %q (%v)", a.Digest, b.Digest, err)
	}
	if a.Pages[0].Name != "page-01-memo.png" || a.Pages[0].ContentType != docparse.ContentTypePNG {
		t.Errorf("first page = %+v", a.Pages[0])
	}
	// A changed ground truth changes the digest.
	if err := os.WriteFile(filepath.Join(dir, "page-01-memo.md"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := LoadPageSet(dir)
	if c.Digest == a.Digest {
		t.Error("ground truth change must change the set digest")
	}
}

func TestLoadPageSetRefusals(t *testing.T) {
	empty := t.TempDir()
	if _, err := LoadPageSet(empty); err == nil {
		t.Error("an empty directory must be refused")
	}

	notImage := t.TempDir()
	os.WriteFile(filepath.Join(notImage, "x.png"), []byte("not a png"), 0o644)
	if _, err := LoadPageSet(notImage); err == nil || !strings.Contains(err.Error(), "not a png") {
		t.Errorf("a non-image .png must be refused, got %v", err)
	}

	dup := t.TempDir()
	if err := WriteSample(dup); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dup, "page-01-memo.png"))
	os.WriteFile(filepath.Join(dup, "page-01-memo.jpg"), data, 0o644)
	if _, err := LoadPageSet(dup); err == nil || !strings.Contains(err.Error(), "share the base name") {
		t.Errorf("two images with one base name must be refused, got %v", err)
	}

	big := t.TempDir()
	if err := WriteSample(big); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(big, "page-01-memo.md"), bytes.Repeat([]byte("a"), MaxGroundTruthBytes+1), 0o644)
	if _, err := LoadPageSet(big); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("oversized ground truth must be refused, got %v", err)
	}

	if runtime.GOOS != "windows" {
		link := t.TempDir()
		if err := WriteSample(link); err != nil {
			t.Fatal(err)
		}
		os.Symlink("/etc/hostname", filepath.Join(link, "zz.png"))
		set, err := LoadPageSet(link)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range set.Pages {
			if p.Name == "zz.png" {
				t.Error("a symlink must not be read")
			}
		}
		if len(set.Warnings) == 0 {
			t.Error("a skipped symlink should be a warning")
		}
	}
}

// ---- scoring ---------------------------------------------------------------

func TestNormalizeTextIgnoresMarkup(t *testing.T) {
	md := "# Title\n\n| A | B |\n|---|---|\n| 1 | 2 |\n\n- item one\n1. item two\n\nSome **bold** text.\n"
	html := "<h1>Title</h1><table><tr><td>A</td><td>B</td></tr><tr><td>1</td><td>2</td></tr></table><p>item one</p><p>item two</p>Some bold text."
	if a, b := NormalizeText(md), NormalizeText(html); a != b {
		t.Errorf("same content, different markup:\n%q\n%q", a, b)
	}
	if got := NormalizeText("  A\t\nB  "); got != "a b" {
		t.Errorf("whitespace/case: %q", got)
	}
}

func TestSimilarity(t *testing.T) {
	gt := "# Hello\n\nThe quick brown fox.\n"
	if s, ok, _ := Similarity(gt, gt); !ok || s != 1 {
		t.Errorf("identical = %v %v", s, ok)
	}
	if s, ok, _ := Similarity("", gt); !ok || s != 0 {
		t.Errorf("empty output = %v %v", s, ok)
	}
	s, ok, _ := Similarity("hello the quick brown fax", gt)
	if !ok || s <= 0.8 || s >= 1 {
		t.Errorf("near match = %v", s)
	}
	if _, ok, why := Similarity("x", "---\n"); ok || why == "" {
		t.Errorf("empty ground truth must be skipped with a reason, got ok=%v why=%q", ok, why)
	}
	long := strings.Repeat("word ", MaxSimilarityRunes)
	if _, ok, why := Similarity(long, gt); ok || !strings.Contains(why, "too long") {
		t.Errorf("long text must be skipped, got ok=%v why=%q", ok, why)
	}
	if d := Levenshtein([]rune("kitten"), []rune("sitting")); d != 3 {
		t.Errorf("levenshtein = %d", d)
	}
}

func TestTableDetection(t *testing.T) {
	yes := []string{"| a | b |\n|---|---|\n| 1 | 2 |", "<table><tr></tr></table>", "<otsl><fcel>a", "a\n| --- | --- |\nb", "|---|\n"}
	no := []string{"plain text", "a - b - c", "---\n", "# heading\n\n- list\n- list"}
	for _, s := range yes {
		if !MarkdownHasTable(s) {
			t.Errorf("should detect a table in %q", s)
		}
	}
	for _, s := range no {
		if MarkdownHasTable(s) {
			t.Errorf("should not detect a table in %q", s)
		}
	}
	r := &docparse.Response{Blocks: []docparse.Block{{Type: docparse.BlockTable, Text: "x"}}}
	if !ResponseHasTable(r) {
		t.Error("a table block counts")
	}
}

func TestPercentileNearestRank(t *testing.T) {
	v := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	if p, _ := Percentile(v, 50); p != 50 {
		t.Errorf("p50 = %v", p)
	}
	if p, _ := Percentile(v, 90); p != 90 {
		t.Errorf("p90 = %v", p)
	}
	if p, _ := Percentile([]float64{5}, 90); p != 5 {
		t.Errorf("single = %v", p)
	}
	if _, ok := Percentile(nil, 50); ok {
		t.Error("no values, no percentile")
	}
}

// ---- nvidia-smi ------------------------------------------------------------

func TestParseNvidiaSMI(t *testing.T) {
	out := "0, NVIDIA GeForce RTX 3090, 560.35.03, 1024, 24576\n1, Some, Comma Name, 560.35.03, 2048, 24576\n"
	s, err := ParseNvidiaSMI([]byte(out))
	if err != nil || len(s) != 2 {
		t.Fatalf("%v %v", s, err)
	}
	if s[0].Name != "NVIDIA GeForce RTX 3090" || s[0].Driver != "560.35.03" || s[0].UsedMiB != 1024 || s[0].TotalMiB != 24576 {
		t.Errorf("sample 0 = %+v", s[0])
	}
	if s[1].Name != "Some, Comma Name" || s[1].Index != 1 {
		t.Errorf("sample 1 = %+v", s[1])
	}
	info := InfoFrom(s)
	if info.TotalMiB != 49152 || len(info.Names) != 2 {
		t.Errorf("info = %+v", info)
	}
	for _, bad := range []string{"", "0, x", "a, b, c, d, e"} {
		if _, err := ParseNvidiaSMI([]byte(bad)); err == nil {
			t.Errorf("%q should be an error", bad)
		}
	}
}

func TestQueryNvidiaSMIUsesFakeBinaryOnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"0, Fake GPU, 1.2.3, 111, 2222\"\n"
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir) // only the fake is reachable: the real binary is never run
	got, err := QueryNvidiaSMI(-1)(context.Background())
	if err != nil || len(got) != 1 || got[0].Name != "Fake GPU" || got[0].UsedMiB != 111 {
		t.Fatalf("got %+v, %v", got, err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := QueryNvidiaSMI(-1)(context.Background()); err == nil {
		t.Error("a missing nvidia-smi must be an error")
	}
}

func TestVRAMSampler(t *testing.T) {
	var mu sync.Mutex
	vals := []int{1000, 1200, 5000, 4000}
	i := 0
	q := func(context.Context) ([]GPUSample, error) {
		mu.Lock()
		defer mu.Unlock()
		v := vals[min(i, len(vals)-1)]
		i++
		return []GPUSample{{UsedMiB: v, TotalMiB: 24000}}, nil
	}
	s := startVRAMSampler(context.Background(), q, time.Millisecond)
	for {
		mu.Lock()
		n := i
		mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	st := s.stop(context.Background(), q)
	if st.BaselineUsedMiB != 1000 || st.PeakUsedMiB != 5000 || st.DeltaMiB != 4000 || st.Samples < 4 {
		t.Errorf("stats = %+v", st)
	}
	// No reader or a failing baseline means no stats, not zeros.
	if startVRAMSampler(context.Background(), nil, time.Millisecond) != nil {
		t.Error("nil query")
	}
	fail := func(context.Context) ([]GPUSample, error) { return nil, errors.New("no gpu") }
	if sp := startVRAMSampler(context.Background(), fail, time.Millisecond); sp != nil || sp.stop(context.Background(), fail) != nil {
		t.Error("failing baseline must give nil stats")
	}
}

// ---- the run loop ----------------------------------------------------------

// fakeBackend answers by page bytes so a test can make pages differ.
type fakeBackend struct {
	engine string
	mu     sync.Mutex
	calls  []string
	reply  func(call int, data []byte) (*docparse.Response, error)
}

func (f *fakeBackend) Engine() string { return f.engine }
func (f *fakeBackend) Accepts(ct string) bool {
	return strings.HasPrefix(ct, "image/")
}
func (f *fakeBackend) Parse(ctx context.Context, req docparse.Request) (*docparse.Response, error) {
	f.mu.Lock()
	n := len(f.calls)
	f.calls = append(f.calls, "x")
	f.mu.Unlock()
	return f.reply(n, req.Data)
}

type fakeTarget struct {
	backends   map[Spec]*fakeBackend
	prepareErr map[Spec]error
	prepared   []Spec
	released   []string
	image      ImageFacts
	quiesced   []Spec
	finished   int
	panicIn    string // "prepare" panics in Prepare
}

func (f *fakeTarget) Quiesce(_ context.Context, s Spec) error {
	f.quiesced = append(f.quiesced, s)
	return nil
}
func (f *fakeTarget) Finish(context.Context) error { f.finished++; return nil }

func (f *fakeTarget) Prepare(_ context.Context, s Spec) (*Prepared, error) {
	f.prepared = append(f.prepared, s)
	if f.panicIn == "prepare" {
		panic("target exploded")
	}
	if err := f.prepareErr[s]; err != nil {
		return nil, err
	}
	return &Prepared{Backend: f.backends[s], Image: f.image, ServedModel: s.Model, ServedModels: []string{s.Model}, Managed: true, StartSeconds: 3.5}, nil
}
func (f *fakeTarget) Release(_ context.Context, s Spec, last bool) error {
	f.released = append(f.released, fmt.Sprintf("%s last=%v", s, last))
	return nil
}

func samplePageSet(t *testing.T) *PageSet {
	t.Helper()
	dir := t.TempDir()
	if err := WriteSample(dir); err != nil {
		t.Fatal(err)
	}
	set, err := LoadPageSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// perfectReply returns the ground truth of whichever sample page it is given,
// so a faithful engine scores 1 on every page.
func perfectReply(set *PageSet) func(int, []byte) (*docparse.Response, error) {
	return func(_ int, data []byte) (*docparse.Response, error) {
		for _, p := range set.Pages {
			if bytes.Equal(p.Data, data) {
				r := &docparse.Response{Markdown: p.GroundTruth, Model: "m"}
				if MarkdownHasTable(p.GroundTruth) {
					r.Blocks = []docparse.Block{{Type: docparse.BlockTable, Text: "t"}}
				} else {
					r.Blocks = []docparse.Block{{Type: docparse.BlockText, Text: "t"}}
				}
				return r, nil
			}
		}
		return nil, errors.New("unknown page")
	}
}

func TestRunMeasuresAndSummarizes(t *testing.T) {
	set := samplePageSet(t)
	specA := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	specB := Spec{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR"}
	good := &fakeBackend{engine: specA.Engine, reply: perfectReply(set)}
	// B: fails the third request of the run (a measured one), degrades and
	// drops table content elsewhere.
	failing := &fakeBackend{engine: specB.Engine, reply: func(n int, data []byte) (*docparse.Response, error) {
		if n == 3 {
			return nil, fmt.Errorf("%w: HTTP 500", docparse.ErrBadUpstream)
		}
		r, err := perfectReply(set)(n, data)
		if err != nil {
			return nil, err
		}
		r.Markdown = "unrelated words"
		r.Blocks = nil
		r.Degraded, r.DegradedReasons = true, []string{docparse.ReasonNoGeometry, docparse.ReasonTruncated}
		return r, nil
	}}
	tgt := &fakeTarget{
		backends: map[Spec]*fakeBackend{specA: good, specB: failing},
		image:    ImageFacts{Ref: "img@sha256:abc", Digest: "sha256:abc", DigestSource: DigestFromInspect, TransformersVersion: "5.1.0"},
	}
	var jsonl bytes.Buffer
	gpu := func(context.Context) ([]GPUSample, error) {
		return []GPUSample{{Name: "Test GPU", Driver: "9.9", UsedMiB: 500, TotalMiB: 8000}}, nil
	}
	rep, err := Run(context.Background(), Config{
		Pages: set, Specs: []Spec{specA, specB}, Target: tgt, Warmup: 1, Repeat: 2,
		GPU: gpu, VRAMInterval: time.Millisecond, CitadelVersion: "v9.9.9", Out: &jsonl,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, b := rep.Summaries[0], rep.Summaries[1]

	// Good engine: 4 pages x 2 repeats measured, a warm-up excluded.
	if a.Runs != 8 || a.OK != 8 || a.Failed != 0 || a.Degraded != 0 {
		t.Errorf("good counts = %+v", a)
	}
	if a.MeanSimilarity == nil || *a.MeanSimilarity != 1 || a.SimilarityN != 8 {
		t.Errorf("good similarity = %v n=%d", a.MeanSimilarity, a.SimilarityN)
	}
	if a.TableExpectedRuns != 4 || a.TableFoundRuns != 4 || a.TableBlockRuns != 4 || a.TableFalseRuns != 0 {
		t.Errorf("good tables = %+v", a)
	}
	if a.LatencyP50MS == nil || a.PagesPerMinute == nil || a.VRAM == nil || a.GPU == nil || a.GPU.Names[0] != "Test GPU" {
		t.Errorf("good stats missing: %+v", a)
	}
	if a.CitadelVersion != "v9.9.9" || a.Image.Digest != "sha256:abc" || a.Image.TransformersVersion != "5.1.0" || a.PageSetSHA256 != set.Digest {
		t.Errorf("provenance = %+v", a)
	}
	if !a.Managed || a.StartSeconds != 3.5 {
		t.Errorf("managed facts = %+v", a)
	}

	// Failing engine: one failure, the rest degraded, nothing similar.
	if b.Runs != 8 || b.Failed != 1 || b.OK != 7 || b.Degraded != 7 {
		t.Errorf("bad counts = %+v", b)
	}
	if b.DegradedBy[docparse.ReasonNoGeometry] != 7 || b.DegradedBy[docparse.ReasonTruncated] != 7 || b.ErrorsBy[ErrKindUpstream] != 1 {
		t.Errorf("reason counts = %v %v", b.DegradedBy, b.ErrorsBy)
	}
	if b.MeanSimilarity == nil || *b.MeanSimilarity > 0.2 {
		t.Errorf("bad similarity = %v", b.MeanSimilarity)
	}
	if b.MeanSimilarityAll == nil || b.SimilarityAllN != 8 || *b.MeanSimilarityAll >= *b.MeanSimilarity {
		t.Errorf("failures must pull the all-runs mean down: %v vs %v", *b.MeanSimilarityAll, *b.MeanSimilarity)
	}
	if b.TableFoundRuns != 0 || b.TableExpectedRuns != 4 {
		t.Errorf("bad tables = %+v", b)
	}

	// The warm-up call was made but not counted: 1 + 8 calls.
	if len(good.calls) != 9 {
		t.Errorf("good backend saw %d calls, want 9 (1 warm-up + 8)", len(good.calls))
	}
	if tgt.finished != 1 || len(tgt.quiesced) != 2 {
		t.Errorf("finish=%d quiesced=%v", tgt.finished, tgt.quiesced)
	}
	if got := strings.Join(tgt.released, "; "); !strings.Contains(got, "granite-docling:ibm-granite/granite-docling-v2-2b last=false") || !strings.HasSuffix(got, "last=true") {
		t.Errorf("released = %q", got)
	}

	// JSONL: run first, then page records (warm-up marked), then a summary per spec.
	var types []string
	warm := 0
	sc := bufio.NewScanner(&jsonl)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad JSON line: %v", err)
		}
		types = append(types, m["type"].(string))
		if m["type"] == "page" && m["warmup"] == true {
			warm++
		}
	}
	if types[0] != "run" || strings.Count(strings.Join(types, ","), "summary") != 2 || warm != 2 {
		t.Errorf("record order = %v warmups=%d", types, warm)
	}
	if rep.Run.PageSet.Count != 4 || rep.Run.PageSet.Digest != set.Digest || rep.Run.Methods.Percentile != PercentileMethod {
		t.Errorf("run record = %+v", rep.Run)
	}
}

func TestRunRecordsPrepareFailureAndContinues(t *testing.T) {
	set := samplePageSet(t)
	bad := Spec{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR"}
	ok := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel500M}
	tgt := &fakeTarget{
		backends:   map[Spec]*fakeBackend{ok: {engine: ok.Engine, reply: perfectReply(set)}},
		prepareErr: map[Spec]error{bad: errors.New("engine did not start\nwith a second line")},
	}
	rep, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{bad, ok}, Target: tgt})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summaries[0].Error == "" || strings.Contains(rep.Summaries[0].Error, "\n") || rep.Summaries[0].Runs != 0 {
		t.Errorf("failed prepare summary = %+v", rep.Summaries[0])
	}
	if rep.Summaries[1].OK != 4 {
		t.Errorf("the next engine must still run: %+v", rep.Summaries[1])
	}
	if rep.Summaries[0].VRAM != nil || rep.Summaries[0].GPU != nil {
		t.Error("no GPU reader: VRAM and GPU must be null, not zero")
	}
	var md bytes.Buffer
	if err := WriteMarkdown(&md, rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.String(), "not run") || !strings.Contains(md.String(), "not reported (nvidia-smi unavailable)") {
		t.Errorf("markdown:\n%s", md.String())
	}
}

func TestRunTimeoutIsAFailureNotAHang(t *testing.T) {
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	slow := &fakeBackend{engine: spec.Engine, reply: func(int, []byte) (*docparse.Response, error) { return nil, context.DeadlineExceeded }}
	tgt := &fakeTarget{backends: map[Spec]*fakeBackend{spec: slow}}
	rep, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{spec}, Target: tgt, PageTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if s := rep.Summaries[0]; s.Failed != 4 || s.ErrorsBy[ErrKindTimeout] != 4 || s.LatencyP50MS != nil || s.PagesPerMinute != nil {
		t.Errorf("summary = %+v", s)
	}
}

func TestRunCancelStillReleasesAndFinishes(t *testing.T) {
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	ctx, cancel := context.WithCancel(context.Background())
	be := &fakeBackend{engine: spec.Engine, reply: func(n int, d []byte) (*docparse.Response, error) {
		cancel()
		return perfectReply(set)(n, d)
	}}
	tgt := &fakeTarget{backends: map[Spec]*fakeBackend{spec: be}}
	_, err := Run(ctx, Config{Pages: set, Specs: []Spec{spec, spec}, Target: tgt})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(tgt.released) != 1 || !strings.HasSuffix(tgt.released[0], "last=false") || tgt.finished != 1 {
		t.Errorf("a cancelled run releases (not as last) and finishes once, got %v finished=%d", tgt.released, tgt.finished)
	}
}

func TestRunConfigErrors(t *testing.T) {
	set := samplePageSet(t)
	if _, err := Run(context.Background(), Config{Pages: set}); err == nil {
		t.Error("no specs")
	}
	if _, err := Run(context.Background(), Config{Specs: []Spec{{}}, Target: &fakeTarget{}}); err == nil {
		t.Error("no pages")
	}
}

func TestNoGroundTruthMeansNoSimilarityOrTableFields(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSample(dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	for _, f := range entries {
		os.Remove(f)
	}
	set, err := LoadPageSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	be := &fakeBackend{engine: spec.Engine, reply: func(int, []byte) (*docparse.Response, error) { return &docparse.Response{Markdown: "x"}, nil }}
	rep, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{spec}, Target: &fakeTarget{backends: map[Spec]*fakeBackend{spec: be}}})
	if err != nil {
		t.Fatal(err)
	}
	s := rep.Summaries[0]
	if s.MeanSimilarity != nil || s.SimilarityN != 0 || s.TableExpectedRuns != 0 {
		t.Errorf("summary = %+v", s)
	}
	for _, p := range rep.Pages {
		if p.Similarity != nil || p.TableExpected != nil {
			t.Errorf("page record has ground-truth fields: %+v", p)
		}
	}
}

func TestPercentileOfFailuresExcluded(t *testing.T) {
	sum := &Summary{}
	recs := []PageRecord{
		{OK: true, LatencyMS: 100}, {OK: true, LatencyMS: 200},
		{OK: false, LatencyMS: 99999, ErrorKind: ErrKindTimeout},
		{OK: true, LatencyMS: 9999, Warmup: true},
	}
	summarize(sum, recs)
	if *sum.LatencyP50MS != 100 || *sum.LatencyMaxMS != 200 || sum.Runs != 3 {
		t.Errorf("summary = %+v", sum)
	}
	// 2 ok / (100+200+99999 ms) per minute: failures count against throughput.
	if want := 2 * 60000.0 / 100299; math.Abs(*sum.PagesPerMinute-want) > 0.01 {
		t.Errorf("pages/min = %v want %v", *sum.PagesPerMinute, want)
	}
}

// ---- targets ---------------------------------------------------------------

func TestResolveServed(t *testing.T) {
	g2 := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	if m, err := resolveServed(g2, []string{engine.GraniteDoclingModel2B}); err != nil || m != g2.Model {
		t.Errorf("%v %v", m, err)
	}
	if _, err := resolveServed(g2, []string{engine.GraniteDoclingModel500M}); err == nil || !strings.Contains(err.Error(), "not the requested") {
		t.Errorf("a different granite size must be refused, got %v", err)
	}
	u := Spec{Engine: "unlimited-ocr", Model: "baidu/Unlimited-OCR"}
	if m, err := resolveServed(u, []string{"served-name"}); err != nil || m != "served-name" {
		t.Errorf("unrestricted engine takes its one model: %v %v", m, err)
	}
	if _, err := resolveServed(u, []string{"a", "b"}); err == nil {
		t.Error("several models, none requested")
	}
	if _, err := resolveServed(u, nil); err == nil {
		t.Error("no models")
	}
}

// fakeEngine is a loopback OpenAI-compatible server answering /v1/models and a
// chat completion with DocLang or plain text.
func fakeEngine(t *testing.T, model, content string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"model":   model,
			"choices": []map[string]any{{"message": map[string]string{"content": content}, "finish_reason": "stop"}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestURLTargetEndToEnd drives the real Granite adapter over loopback HTTP
// against a fake engine, through Run.
func TestURLTargetEndToEnd(t *testing.T) {
	doclang := "<doclang><title><loc_10><loc_10><loc_400><loc_40>FIELD TRIAL MEMO</title></doclang>"
	srv := fakeEngine(t, engine.GraniteDoclingModel500M, doclang)
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel500M}
	tgt := &URLTarget{BaseURL: srv.URL, ImageRef: "example/image@sha256:" + strings.Repeat("a", 64)}
	rep, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{spec}, Target: tgt, Warmup: 1})
	if err != nil {
		t.Fatal(err)
	}
	s := rep.Summaries[0]
	if s.OK != 4 || s.Managed || s.Image.DigestSource != DigestDeclared || !strings.HasPrefix(s.Image.Digest, "sha256:aaaa") {
		t.Errorf("summary = %+v", s)
	}
	if s.MeanSimilarity == nil || *s.MeanSimilarity <= 0 {
		t.Errorf("similarity = %v", s.MeanSimilarity)
	}

	// A different model than the engine serves is refused, not silently used.
	_, err = (&URLTarget{BaseURL: srv.URL}).Prepare(context.Background(), Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B})
	if err == nil || !strings.Contains(err.Error(), "not the requested") {
		t.Errorf("model mismatch err = %v", err)
	}
}

func TestURLTargetRefusesNonLoopback(t *testing.T) {
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	for _, u := range []string{"http://localhost:8000", "http://example.com:8000", "https://127.0.0.1:8000", "http://10.0.0.5:8000", "http://127.0.0.1:8000/v1"} {
		if _, err := (&URLTarget{BaseURL: u}).Prepare(context.Background(), spec); err == nil {
			t.Errorf("%s must be refused", u)
		}
	}
}

type fakeController struct {
	mu       sync.Mutex
	running  map[string]bool
	order    []string
	served   map[string][]string
	pending  int // ServedModels answers "not yet" this many times
	startErr error
	restored int
	kept     string
}

func (c *fakeController) log(s string) { c.mu.Lock(); c.order = append(c.order, s); c.mu.Unlock() }
func (c *fakeController) Running(_ context.Context, e string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running[e]
}
func (c *fakeController) Start(_ context.Context, e, m string) error {
	c.log("start " + e + " " + m)
	if c.startErr != nil {
		return c.startErr
	}
	c.mu.Lock()
	c.running[e] = true
	c.served[e] = []string{m}
	c.mu.Unlock()
	return nil
}
func (c *fakeController) Stop(e string) error {
	c.log("stop " + e)
	c.mu.Lock()
	c.running[e] = false
	c.mu.Unlock()
	return nil
}
func (c *fakeController) ServedModels(_ context.Context, e string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending > 0 {
		c.pending--
		return nil, false
	}
	return c.served[e], c.running[e]
}
func (c *fakeController) Image(context.Context, string) ImageFacts {
	return ImageFacts{DigestSource: DigestUnknown}
}
func (c *fakeController) Restore(keep string) error {
	c.restored++
	c.kept = keep
	return nil
}

func TestManagedTargetStartsOneEngineAtATime(t *testing.T) {
	ctl := &fakeController{running: map[string]bool{"unlimited-ocr": true}, served: map[string][]string{}, pending: 2}
	built := []string{}
	tgt := &ManagedTarget{
		Ctl: ctl, Engines: []string{"unlimited-ocr", "granite-docling"}, PollInterval: time.Millisecond,
		Build: func(e, m string) (docparse.Backend, error) {
			built = append(built, e+" "+m)
			return &fakeBackend{engine: e}, nil
		},
		Sleep: func(context.Context, time.Duration) {},
	}
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel500M}
	if err := tgt.Quiesce(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	p, err := tgt.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ctl.order, "; "); got != "stop unlimited-ocr; start granite-docling "+engine.GraniteDoclingModel500M {
		t.Errorf("order = %q", got)
	}
	if !p.Managed || p.ServedModel != spec.Model || len(built) != 1 {
		t.Errorf("prepared = %+v built=%v", p, built)
	}
	if err := tgt.Release(context.Background(), spec, false); err != nil || ctl.running["granite-docling"] || ctl.restored != 0 {
		t.Errorf("release (not last): running=%v restored=%d err=%v", ctl.running, ctl.restored, err)
	}
	// KeepRunning leaves the last engine up; Finish restores config and says
	// which engine to leave alone.
	ctl.running["granite-docling"] = true
	tgt.KeepRunning = true
	if err := tgt.Release(context.Background(), spec, true); err != nil || !ctl.running["granite-docling"] {
		t.Errorf("release (last, keep): running=%v err=%v", ctl.running, err)
	}
	if err := tgt.Finish(context.Background()); err != nil || ctl.restored != 1 || ctl.kept != "granite-docling" {
		t.Errorf("finish: restored=%d kept=%q err=%v", ctl.restored, ctl.kept, err)
	}
	// KeepRunning does not keep an engine when the run did not end normally.
	ctl2 := &fakeController{running: map[string]bool{"granite-docling": true}, served: map[string][]string{}}
	t2 := &ManagedTarget{Ctl: ctl2, Engines: []string{"granite-docling"}, KeepRunning: true}
	t2.Release(context.Background(), spec, false)
	if ctl2.running["granite-docling"] {
		t.Error("an aborted run must stop the engine even with --keep-running")
	}
}

func TestManagedTargetFailures(t *testing.T) {
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	ctl := &fakeController{running: map[string]bool{}, served: map[string][]string{}, startErr: errors.New("compose failed")}
	tgt := &ManagedTarget{Ctl: ctl, Engines: []string{spec.Engine}, Sleep: func(context.Context, time.Duration) {}}
	if _, err := tgt.Prepare(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "compose failed") {
		t.Errorf("start failure = %v", err)
	}

	// The engine comes up serving a different size: refused.
	ctl2 := &fakeController{running: map[string]bool{}, served: map[string][]string{}}
	tgt2 := &ManagedTarget{Ctl: &wrongModelController{ctl2}, Engines: []string{spec.Engine}, Sleep: func(context.Context, time.Duration) {}}
	if _, err := tgt2.Prepare(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "not the requested") {
		t.Errorf("wrong model = %v", err)
	}

	// It never answers: bounded by StartTimeout.
	ctl3 := &fakeController{running: map[string]bool{}, served: map[string][]string{}, pending: 1 << 30}
	tgt3 := &ManagedTarget{Ctl: ctl3, Engines: []string{spec.Engine}, StartTimeout: 20 * time.Millisecond, PollInterval: time.Millisecond}
	if _, err := tgt3.Prepare(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "did not start serving") {
		t.Errorf("timeout = %v", err)
	}
}

type wrongModelController struct{ *fakeController }

func (c *wrongModelController) Start(ctx context.Context, e, m string) error {
	return c.fakeController.Start(ctx, e, engine.GraniteDoclingModel500M)
}

// TestBaselineIsTakenAfterTheOldEngineStops: an engine left resident from before
// the run must not inflate the first measurement's baseline.
func TestBaselineIsTakenAfterTheOldEngineStops(t *testing.T) {
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	var mu sync.Mutex
	used := 9000 // another parser is resident when the run begins
	ctl := &gpuController{
		fakeController: &fakeController{running: map[string]bool{"unlimited-ocr": true}, served: map[string][]string{}},
		set:            func(v int) { mu.Lock(); used = v; mu.Unlock() },
	}
	tgt := &ManagedTarget{
		Ctl: ctl, Engines: []string{"unlimited-ocr", "granite-docling"}, PollInterval: time.Millisecond,
		Build: func(e, m string) (docparse.Backend, error) {
			return &fakeBackend{engine: e, reply: perfectReply(set)}, nil
		},
	}
	gpu := func(context.Context) ([]GPUSample, error) {
		mu.Lock()
		defer mu.Unlock()
		return []GPUSample{{Name: "g", Driver: "1", UsedMiB: used, TotalMiB: 24000}}, nil
	}
	rep, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{spec}, Target: tgt, GPU: gpu, VRAMInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	v := rep.Summaries[0].VRAM
	if v == nil || v.BaselineUsedMiB != 400 || v.PeakUsedMiB < 5400 || v.DeltaMiB != v.PeakUsedMiB-400 {
		t.Errorf("vram = %+v (the old engine's 9000 MiB must not be in the baseline)", v)
	}
	if ctl.restored != 1 {
		t.Errorf("restore called %d times", ctl.restored)
	}
}

// gpuController moves a fake GPU's used memory with engine stops and starts.
type gpuController struct {
	*fakeController
	set func(int)
}

func (c *gpuController) Stop(e string) error { c.set(400); return c.fakeController.Stop(e) }
func (c *gpuController) Start(ctx context.Context, e, m string) error {
	c.set(5400)
	return c.fakeController.Start(ctx, e, m)
}

// failingWriter fails after n writes, to end a run early.
type failingWriter struct{ n int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.n--; w.n < 0 {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// TestEarlyReturnStillFinishes: a write error part-way must still stop the
// engine and put node config back.
func TestEarlyReturnStillFinishes(t *testing.T) {
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	be := &fakeBackend{engine: spec.Engine, reply: perfectReply(set)}
	tgt := &fakeTarget{backends: map[Spec]*fakeBackend{spec: be}}
	_, err := Run(context.Background(), Config{Pages: set, Specs: []Spec{spec, spec}, Target: tgt, Out: &failingWriter{n: 2}})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v", err)
	}
	if tgt.finished != 1 {
		t.Errorf("finish ran %d times", tgt.finished)
	}
	for _, r := range tgt.released {
		if strings.HasSuffix(r, "last=true") {
			t.Errorf("an aborted run must not release as last: %v", tgt.released)
		}
	}
}

func TestNormalizeKeepsLiteralAngleBrackets(t *testing.T) {
	text := "Values where a < b hold.\nLater we show that c > d too."
	got := NormalizeText(text)
	if got != "values where a < b hold. later we show that c > d too." {
		t.Errorf("literal < and > must survive, got %q", got)
	}
	if got := NormalizeText("<doclang><loc_1><text>word</text></doclang>"); got != "word" {
		t.Errorf("tags must go, got %q", got)
	}
	if got := NormalizeText("<!-- note --> kept <br/> text"); got != "kept text" {
		t.Errorf("comment and self-closing tag: %q", got)
	}
}

// TestPanicStillStopsTheEngineAndRestoresConfig: a panic mid-spec must release
// the engine the step started (not as the last spec) and finish once.
func TestPanicStillStopsTheEngineAndRestoresConfig(t *testing.T) {
	set := samplePageSet(t)
	spec := Spec{Engine: "granite-docling", Model: engine.GraniteDoclingModel2B}
	tgt := &fakeTarget{backends: map[Spec]*fakeBackend{}, panicIn: "prepare"}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("the panic must propagate, not be swallowed")
			}
		}()
		Run(context.Background(), Config{Pages: set, Specs: []Spec{spec}, Target: tgt})
	}()
	if len(tgt.released) != 1 || !strings.HasSuffix(tgt.released[0], "last=false") {
		t.Errorf("released = %v", tgt.released)
	}
	if tgt.finished != 1 {
		t.Errorf("finish ran %d times", tgt.finished)
	}
}
