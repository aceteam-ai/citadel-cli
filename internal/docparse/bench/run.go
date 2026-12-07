package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
)

// SchemaVersion is the version of the JSONL record shapes below.
const SchemaVersion = 1

// Method strings recorded in every run so a reader knows how numbers were made.
const (
	PercentileMethod = "nearest-rank"
	SimilarityMethod = "1 - levenshtein(normalized output, normalized ground truth) / max(length), in runes; markup, case and whitespace removed"
	ThroughputNote   = "pages per minute = successful pages / total measured request time, one request at a time (concurrency 1)"
)

// Config is one benchmark run.
type Config struct {
	Pages  *PageSet
	Specs  []Spec
	Target Target

	// Warmup is the number of discarded runs of the first page before each Spec's
	// measured pages (a cold engine's first request pays for kernel and cache
	// setup). Repeat is how many times each page is measured.
	Warmup int
	Repeat int
	// PageTimeout bounds one request; MaxTokens is passed to the engine (0 =
	// the adapter's default).
	PageTimeout time.Duration
	MaxTokens   int

	// GPU reads nvidia-smi; nil means no GPU facts. VRAMInterval is the sampling
	// period.
	GPU          GPUQuery
	VRAMInterval time.Duration

	// CitadelVersion is recorded in every record that names the run's provenance.
	CitadelVersion string
	// Out receives the JSONL records as they are produced; nil discards them.
	Out io.Writer
	// Progress receives one human line per event; nil is silent.
	Progress func(format string, args ...any)
	// Now is the clock; default time.Now.
	Now func() time.Time
}

// RunRecord is the first JSONL line: what the run was.
type RunRecord struct {
	Type           string      `json:"type"` // "run"
	SchemaVersion  int         `json:"schema_version"`
	StartedAt      time.Time   `json:"started_at"`
	CitadelVersion string      `json:"citadel_version"`
	GoVersion      string      `json:"go_version"`
	OS             string      `json:"os"`
	Arch           string      `json:"arch"`
	GPU            *GPUInfo    `json:"gpu"`
	PageSet        PageSetInfo `json:"page_set"`
	Options        Options     `json:"options"`
	Methods        Methods     `json:"methods"`
	Specs          []string    `json:"specs"`
	Warnings       []string    `json:"warnings,omitempty"`
}

// Options echoes the run's knobs.
type Options struct {
	Warmup           int   `json:"warmup"`
	Repeat           int   `json:"repeat"`
	PageTimeoutMS    int64 `json:"page_timeout_ms"`
	MaxTokens        int   `json:"max_tokens"`
	VRAMIntervalMS   int64 `json:"vram_interval_ms"`
	MaxSimilarityLen int   `json:"max_similarity_runes"`
}

// Methods records how the numbers were computed.
type Methods struct {
	Percentile string `json:"percentile"`
	Similarity string `json:"similarity"`
	Throughput string `json:"throughput"`
}

// PageSetInfo identifies the input.
type PageSetInfo struct {
	Count  int            `json:"count"`
	Digest string         `json:"sha256"`
	Pages  []PageSetEntry `json:"pages"`
}

// PageSetEntry is one page's identity. Names are the operator's file names.
type PageSetEntry struct {
	Name           string `json:"name"`
	SHA256         string `json:"sha256"`
	Bytes          int    `json:"bytes"`
	GroundTruth    bool   `json:"ground_truth"`
	GroundTruthSHA string `json:"ground_truth_sha256,omitempty"`
}

// PageRecord is one request.
type PageRecord struct {
	Type        string `json:"type"` // "page"
	Engine      string `json:"engine"`
	Model       string `json:"model"`
	ServedModel string `json:"served_model,omitempty"`
	Page        string `json:"page"`
	Repeat      int    `json:"repeat"`
	// Warmup marks a discarded run: recorded for transparency, excluded from
	// every statistic.
	Warmup          bool     `json:"warmup"`
	OK              bool     `json:"ok"`
	LatencyMS       float64  `json:"latency_ms"`
	OutputBytes     int      `json:"output_bytes"`
	Blocks          int      `json:"blocks"`
	Degraded        bool     `json:"degraded"`
	DegradedReasons []string `json:"degraded_reasons,omitempty"`
	Error           string   `json:"error,omitempty"`
	ErrorKind       string   `json:"error_kind,omitempty"`
	// Similarity is set when the page has ground truth and the comparison ran.
	Similarity        *float64 `json:"similarity,omitempty"`
	SimilaritySkipped string   `json:"similarity_skipped,omitempty"`
	// TableExpected is set when the page has ground truth: whether it contains a
	// table. TableFound is whether the response has one (a table block or table
	// markup); TableBlock is whether a table block specifically came back.
	TableExpected *bool `json:"table_expected,omitempty"`
	TableFound    *bool `json:"table_found,omitempty"`
	TableBlock    *bool `json:"table_block,omitempty"`
}

// Error kinds.
const (
	ErrKindTimeout  = "timeout"
	ErrKindUpstream = "upstream"
	ErrKindTooLarge = "output_too_large"
	ErrKindInput    = "input"
	ErrKindOther    = "other"
)

// Summary is one Spec's result. It carries the run's provenance so a single
// line is enough to reproduce or cite it.
type Summary struct {
	Type           string     `json:"type"` // "summary"
	Engine         string     `json:"engine"`
	Model          string     `json:"model"`
	ServedModels   []string   `json:"served_models,omitempty"`
	Image          ImageFacts `json:"image"`
	CitadelVersion string     `json:"citadel_version"`
	GPU            *GPUInfo   `json:"gpu"`
	PageSetSHA256  string     `json:"page_set_sha256"`
	Managed        bool       `json:"managed"`
	StartSeconds   float64    `json:"start_seconds,omitempty"`
	// Error is set when the engine never became ready: no pages ran.
	Error string `json:"error,omitempty"`

	// Runs counts measured requests (warm-up excluded); OK and Failed split them.
	Runs   int `json:"runs"`
	OK     int `json:"ok"`
	Failed int `json:"failed"`
	// Degraded counts successful runs the adapter marked degraded; DegradedBy
	// counts each reason.
	Degraded   int            `json:"degraded"`
	DegradedBy map[string]int `json:"degraded_by,omitempty"`
	ErrorsBy   map[string]int `json:"errors_by,omitempty"`

	// Latency statistics are over successful runs only.
	LatencyP50MS  *float64 `json:"latency_p50_ms"`
	LatencyP90MS  *float64 `json:"latency_p90_ms"`
	LatencyMeanMS *float64 `json:"latency_mean_ms"`
	LatencyMaxMS  *float64 `json:"latency_max_ms"`
	// PagesPerMinute = OK / total measured request time (failures included in the
	// time), at concurrency 1.
	PagesPerMinute  *float64 `json:"pages_per_minute"`
	MeanOutputBytes *float64 `json:"mean_output_bytes"`
	MeanBlocks      *float64 `json:"mean_blocks"`

	// Similarity: MeanSimilarity averages successful scored runs
	// (SimilarityN of them); MeanSimilarityAll counts a failed run with ground
	// truth as 0 over SimilarityAllN runs, so an engine cannot look better by
	// failing its hard pages.
	MeanSimilarity    *float64 `json:"mean_similarity"`
	SimilarityN       int      `json:"similarity_n"`
	MeanSimilarityAll *float64 `json:"mean_similarity_all"`
	SimilarityAllN    int      `json:"similarity_all_n"`
	SimilaritySkipped int      `json:"similarity_skipped"`

	// Tables, over runs of pages whose ground truth has a table.
	TableExpectedRuns int `json:"table_expected_runs"`
	TableFoundRuns    int `json:"table_found_runs"`
	TableBlockRuns    int `json:"table_block_runs"`
	// TableFalseRuns counts successful runs on pages whose ground truth has no
	// table but whose response has one.
	TableFalseRuns int `json:"table_false_runs"`

	// VRAM is nil when nvidia-smi was unavailable (null, not zero).
	VRAM *VRAMStats `json:"vram"`
}

// Report is the in-memory result of Run.
type Report struct {
	Run       RunRecord
	Summaries []*Summary
	Pages     []PageRecord
}

// Run executes the benchmark and writes JSONL records to cfg.Out as it goes.
// A Spec whose engine never becomes ready gets a Summary carrying Error and the
// run continues; Run returns an error only for a bad Config, a failed write or a
// cancelled context.
func Run(ctx context.Context, cfg Config) (rep *Report, err error) {
	if cfg.Pages == nil || len(cfg.Pages.Pages) == 0 {
		return nil, errors.New("bench: no pages")
	}
	if len(cfg.Specs) == 0 || cfg.Target == nil {
		return nil, errors.New("bench: no engines or target")
	}
	if cfg.Warmup < 0 || cfg.Repeat < 0 {
		return nil, errors.New("bench: negative warmup or repeat")
	}
	if cfg.Repeat == 0 {
		cfg.Repeat = 1
	}
	if cfg.PageTimeout <= 0 {
		cfg.PageTimeout = docparse.DefaultTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	progress := cfg.Progress
	if progress == nil {
		progress = func(string, ...any) {}
	}
	enc := newRecordWriter(cfg.Out)

	var gpu *GPUInfo
	if cfg.GPU != nil {
		if samples, err := cfg.GPU(ctx); err == nil {
			gpu = InfoFrom(samples)
		} else {
			progress("no GPU facts: %v", err)
		}
	}
	rep = &Report{Run: runRecord(cfg, gpu)}
	// However the run ends, the target puts back what it changed.
	defer func() {
		if ferr := cfg.Target.Finish(context.WithoutCancel(ctx)); ferr != nil {
			progress("cleanup: %v", ferr)
			err = errors.Join(err, ferr)
		}
	}()
	if err := enc.write(rep.Run); err != nil {
		return nil, err
	}

	for i, spec := range cfg.Specs {
		if err := runStep(ctx, cfg, spec, i == len(cfg.Specs)-1, rep, gpu, enc, progress); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// runStep measures one Spec and releases its engine. Release is deferred, so a
// panic anywhere in the step (a target, an adapter) still stops the engine the
// step started; Run's deferred Finish then restores node config.
func runStep(ctx context.Context, cfg Config, spec Spec, final bool, rep *Report, gpu *GPUInfo, enc *recordWriter, progress func(string, ...any)) error {
	sum := &Summary{
		Type: "summary", Engine: spec.Engine, Model: spec.Model,
		CitadelVersion: cfg.CitadelVersion, GPU: gpu, PageSetSHA256: cfg.Pages.Digest,
	}
	released := false
	defer func() {
		if !released {
			_ = cfg.Target.Release(context.WithoutCancel(ctx), spec, false)
		}
	}()
	progress("%s", spec)
	pages, err := runSpec(ctx, cfg, spec, sum, enc, progress)
	rep.Pages = append(rep.Pages, pages...)
	last := final && err == nil && ctx.Err() == nil
	// Cleanup survives a cancelled run: an engine this harness started must not
	// be left behind by Ctrl-C.
	released = true
	if rerr := cfg.Target.Release(context.WithoutCancel(ctx), spec, last); rerr != nil {
		progress("cleanup after %s: %v", spec, rerr)
		if sum.Error == "" {
			sum.Error = "cleanup: " + rerr.Error()
		}
	}
	rep.Summaries = append(rep.Summaries, sum)
	if werr := enc.write(sum); werr != nil {
		return werr
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

func runRecord(cfg Config, gpu *GPUInfo) RunRecord {
	r := RunRecord{
		Type: "run", SchemaVersion: SchemaVersion, StartedAt: cfg.Now().UTC().Truncate(time.Second),
		CitadelVersion: cfg.CitadelVersion, GoVersion: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH,
		GPU: gpu,
		Options: Options{
			Warmup: cfg.Warmup, Repeat: cfg.Repeat, PageTimeoutMS: cfg.PageTimeout.Milliseconds(), MaxTokens: cfg.MaxTokens,
			VRAMIntervalMS: cfg.VRAMInterval.Milliseconds(), MaxSimilarityLen: MaxSimilarityRunes,
		},
		Methods:  Methods{Percentile: PercentileMethod, Similarity: SimilarityMethod, Throughput: ThroughputNote},
		Warnings: cfg.Pages.Warnings,
	}
	r.PageSet = PageSetInfo{Count: len(cfg.Pages.Pages), Digest: cfg.Pages.Digest}
	for _, p := range cfg.Pages.Pages {
		r.PageSet.Pages = append(r.PageSet.Pages, PageSetEntry{
			Name: p.Name, SHA256: p.SHA256, Bytes: len(p.Data), GroundTruth: p.HasGroundTruth, GroundTruthSHA: p.GroundTruthSHA,
		})
	}
	for _, s := range cfg.Specs {
		r.Specs = append(r.Specs, s.String())
	}
	return r
}

// runSpec measures one Spec and fills sum. A non-nil error is a cancelled
// context or failed write, not a failing engine.
func runSpec(ctx context.Context, cfg Config, spec Spec, sum *Summary, enc *recordWriter, progress func(string, ...any)) ([]PageRecord, error) {
	// Quiesce first: the VRAM baseline must be read after anything left over from
	// an earlier engine (or the machine's own state) has been stopped.
	if err := cfg.Target.Quiesce(ctx, spec); err != nil {
		sum.Error = sanitize(err.Error())
		progress("  not ready: %s", sum.Error)
		return nil, ctx.Err()
	}
	sampler := startVRAMSampler(ctx, cfg.GPU, cfg.VRAMInterval)
	finish := func() {
		sum.VRAM = sampler.stop(context.WithoutCancel(ctx), cfg.GPU)
	}
	prep, err := cfg.Target.Prepare(ctx, spec)
	if err != nil {
		sum.Error = sanitize(err.Error())
		progress("  not ready: %s", sum.Error)
		finish()
		return nil, ctx.Err()
	}
	sum.Image = prep.Image
	sum.ServedModels = prep.ServedModels
	sum.Managed = prep.Managed
	sum.StartSeconds = prep.StartSeconds

	var recs []PageRecord
	record := func(r PageRecord) error {
		r.Type = "page"
		recs = append(recs, r)
		return enc.write(r)
	}
	// Warm-up: discarded runs of the first page.
	for w := 0; w < cfg.Warmup && ctx.Err() == nil; w++ {
		r := runOne(ctx, cfg, spec, prep, &cfg.Pages.Pages[0], 0)
		r.Warmup = true
		if err := record(r); err != nil {
			finish()
			return recs, err
		}
	}
	for rep := 1; rep <= cfg.Repeat && ctx.Err() == nil; rep++ {
		for i := range cfg.Pages.Pages {
			if ctx.Err() != nil {
				break
			}
			r := runOne(ctx, cfg, spec, prep, &cfg.Pages.Pages[i], rep)
			progress("  %s repeat %d: %s", r.Page, rep, pageLine(r))
			if err := record(r); err != nil {
				finish()
				return recs, err
			}
		}
	}
	finish()
	summarize(sum, recs)
	return recs, ctx.Err()
}

func pageLine(r PageRecord) string {
	if !r.OK {
		return "failed (" + r.ErrorKind + ")"
	}
	s := fmt.Sprintf("%.0f ms", r.LatencyMS)
	if r.Similarity != nil {
		s += fmt.Sprintf(", similarity %.3f", *r.Similarity)
	}
	if r.Degraded {
		s += ", degraded"
	}
	return s
}

// runOne sends one page and scores the answer.
func runOne(ctx context.Context, cfg Config, spec Spec, prep *Prepared, page *Page, repeat int) PageRecord {
	rec := PageRecord{Engine: spec.Engine, Model: spec.Model, ServedModel: prep.ServedModel, Page: page.Name, Repeat: repeat}
	if page.HasGroundTruth {
		// Set before the request so a failed run still counts against recall.
		expected := MarkdownHasTable(page.GroundTruth)
		rec.TableExpected = &expected
	}
	rctx, cancel := context.WithTimeout(ctx, cfg.PageTimeout)
	defer cancel()
	req := docparse.Request{
		Data: page.Data, ContentType: page.ContentType, Engine: spec.Engine,
		Options: docparse.Options{MaxTokens: cfg.MaxTokens, PageNumber: 1},
	}
	start := cfg.Now()
	resp, err := docparse.ParseWith(rctx, prep.Backend, req)
	rec.LatencyMS = round3(float64(cfg.Now().Sub(start)) / float64(time.Millisecond))
	if err != nil {
		rec.Error = sanitize(err.Error())
		rec.ErrorKind = classifyError(rctx, err)
		return rec
	}
	rec.OK = true
	rec.OutputBytes = len(resp.Markdown)
	rec.Blocks = len(resp.Blocks)
	rec.Degraded = resp.Degraded
	rec.DegradedReasons = append([]string(nil), resp.DegradedReasons...)
	if resp.Model != "" && resp.Model != prep.ServedModel {
		rec.ServedModel = resp.Model
	}
	if page.HasGroundTruth {
		if s, ok, why := Similarity(resp.Markdown, page.GroundTruth); ok {
			rec.Similarity = &s
		} else {
			rec.SimilaritySkipped = why
		}
	}
	return finishTables(rec, page, resp)
}

func finishTables(rec PageRecord, page *Page, resp *docparse.Response) PageRecord {
	if !page.HasGroundTruth {
		return rec
	}
	found := ResponseHasTable(resp)
	block := false
	for _, b := range resp.Blocks {
		if b.Type == docparse.BlockTable {
			block = true
			break
		}
	}
	rec.TableFound, rec.TableBlock = &found, &block
	return rec
}

func classifyError(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return ErrKindTimeout
	case errors.Is(err, docparse.ErrOutputTooLarge):
		return ErrKindTooLarge
	case errors.Is(err, docparse.ErrBadUpstream):
		return ErrKindUpstream
	case errors.Is(err, docparse.ErrUnsupportedContentType), errors.Is(err, docparse.ErrContentTypeMismatch),
		errors.Is(err, docparse.ErrInputTooLarge), errors.Is(err, docparse.ErrEmptyInput), errors.Is(err, docparse.ErrInvalidOptions):
		return ErrKindInput
	}
	return ErrKindOther
}

// sanitize makes an error one bounded line. Adapter errors name sizes and HTTP
// statuses, never page content; the bound is a second line of defense.
func sanitize(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// summarize fills the statistics of sum from the measured (non-warm-up) records.
func summarize(sum *Summary, recs []PageRecord) {
	var lat, outBytes, blocks, sims, simsAll []float64
	var totalMS float64
	for _, r := range recs {
		if r.Warmup {
			continue
		}
		sum.Runs++
		totalMS += r.LatencyMS
		hasGT := r.TableExpected != nil // set exactly when the page has ground truth, failed or not
		if !r.OK {
			sum.Failed++
			if sum.ErrorsBy == nil {
				sum.ErrorsBy = map[string]int{}
			}
			sum.ErrorsBy[r.ErrorKind]++
			if hasGT {
				simsAll = append(simsAll, 0)
				if *r.TableExpected {
					sum.TableExpectedRuns++
				}
			}
			continue
		}
		sum.OK++
		lat = append(lat, r.LatencyMS)
		outBytes = append(outBytes, float64(r.OutputBytes))
		blocks = append(blocks, float64(r.Blocks))
		if r.Degraded {
			sum.Degraded++
			if sum.DegradedBy == nil {
				sum.DegradedBy = map[string]int{}
			}
			for _, why := range r.DegradedReasons {
				sum.DegradedBy[why]++
			}
		}
		if r.SimilaritySkipped != "" {
			sum.SimilaritySkipped++
		}
		if r.Similarity != nil {
			sims = append(sims, *r.Similarity)
			simsAll = append(simsAll, *r.Similarity)
		}
		if hasGT {
			if *r.TableExpected {
				sum.TableExpectedRuns++
				if *r.TableFound {
					sum.TableFoundRuns++
				}
				if *r.TableBlock {
					sum.TableBlockRuns++
				}
			} else if *r.TableFound {
				sum.TableFalseRuns++
			}
		}
	}
	sum.LatencyP50MS = ptr(Percentile(lat, 50))
	sum.LatencyP90MS = ptr(Percentile(lat, 90))
	sum.LatencyMeanMS = ptr(mean(lat))
	if len(lat) > 0 {
		m := lat[0]
		for _, v := range lat {
			m = max(m, v)
		}
		sum.LatencyMaxMS = &m
	}
	if totalMS > 0 && sum.OK > 0 {
		v := round3(float64(sum.OK) * 60000 / totalMS)
		sum.PagesPerMinute = &v
	}
	sum.MeanOutputBytes = ptr(mean(outBytes))
	sum.MeanBlocks = ptr(mean(blocks))
	sum.MeanSimilarity = ptr(mean(sims))
	sum.SimilarityN = len(sims)
	sum.MeanSimilarityAll = ptr(mean(simsAll))
	sum.SimilarityAllN = len(simsAll)
}

// ptr rounds a statistic and turns "no values" into nil (JSON null).
func ptr(v float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	v = round3(v)
	return &v
}

// recordWriter writes one JSON object per line.
type recordWriter struct{ w io.Writer }

func newRecordWriter(w io.Writer) *recordWriter { return &recordWriter{w: w} }

func (r *recordWriter) write(v any) error {
	if r.w == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = r.w.Write(append(b, '\n'))
	return err
}

// sortedKeys is a helper for stable reporting.
func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
