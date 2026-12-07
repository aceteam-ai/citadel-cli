// cmd/docparse_bench.go
//
// `citadel docparse bench`: the document-parse benchmark harness
// (citadel-cli#2298, slice 4). It is a Go command rather than a script because
// it has to use the node's own adapters, loopback guards and engine start path,
// and compute percentiles and edit distance; the measuring lives in
// internal/docparse/bench and this file only wires it to the machine.
// docs/document-parse-benchmark.md is the operator guide.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	docbench "github.com/aceteam-ai/citadel-cli/internal/docparse/bench"
)

var docparseCmd = &cobra.Command{
	Use:   "docparse",
	Short: "Document parsing tools",
}

type docparseBenchOptions struct {
	Pages        string
	Sample       bool
	Engines      []string
	BaseURL      string
	ImageRef     string
	Out          string
	Warmup       int
	Repeat       int
	Timeout      time.Duration
	MaxTokens    int
	StartTimeout time.Duration
	VRAMInterval time.Duration
	GPUIndex     int
	KeepRunning  bool
}

var docparseBenchOpts docparseBenchOptions

var docparseBenchCmd = &cobra.Command{
	Use:   "bench",
	Short: "Benchmark document-parse engines on one set of pages",
	Long: `Run one set of page images through each chosen document_parse engine and model,
one page at a time, and write per-page records (JSONL) and a Markdown summary.

Engines are named engine[:model]. With no --engine the comparison is
unlimited-ocr, granite-docling:2b and granite-docling:500m.

By default the harness starts each engine itself, one at a time, through the
node's own start path (the same compose file and start code a node uses), so it
must run on the node, uses its manifest, and stops any benchmarked engine that
is running. Each engine is stopped when its pages are done. With --base-url it
instead targets one engine that is already running on a loopback address and
starts and stops nothing.

Page images may have ground truth: a Markdown file with the same base name
(page-01.png, page-01.md). Those pages also get a text-similarity score and a
table-presence check. The summary is a rough comparison, not a layout score;
see docs/document-parse-benchmark.md for what each number means and its limits.`,
	Example: `  # Exercise the harness with the bundled synthetic pages, all three engines
  citadel docparse bench --sample

  # Your own pages, two engines, results in ./results
  citadel docparse bench --pages ./pages --engine granite-docling:2b --engine unlimited-ocr --out ./results

  # An engine that is already running (its port is yours to give)
  citadel docparse bench --sample --engine granite-docling:500m --base-url http://127.0.0.1:8218`,
	Args: cobra.NoArgs,
	RunE: runDocparseBench,
}

func init() {
	rootCmd.AddCommand(docparseCmd)
	docparseCmd.AddCommand(docparseBenchCmd)
	f := docparseBenchCmd.Flags()
	f.StringVar(&docparseBenchOpts.Pages, "pages", "", "Directory of page images (png, jpg, webp) with optional ground-truth .md files")
	f.BoolVar(&docparseBenchOpts.Sample, "sample", false, "Use the bundled synthetic sample pages (written under the output directory)")
	f.StringArrayVar(&docparseBenchOpts.Engines, "engine", nil, "Engine to benchmark, as engine[:model] (repeatable; default: unlimited-ocr, granite-docling:2b, granite-docling:500m)")
	f.StringVar(&docparseBenchOpts.BaseURL, "base-url", "", "Benchmark one already-running engine at this loopback address instead of starting engines")
	f.StringVar(&docparseBenchOpts.ImageRef, "image", "", "With --base-url: the image the engine runs, recorded as declared and unverified")
	f.StringVar(&docparseBenchOpts.Out, "out", "", "Output directory (default: docparse-bench-<UTC time> in the current directory)")
	f.IntVar(&docparseBenchOpts.Warmup, "warmup", 1, "Discarded warm-up requests (of the first page) before each engine's measured pages")
	f.IntVar(&docparseBenchOpts.Repeat, "repeat", 1, "Times each page is measured")
	f.DurationVar(&docparseBenchOpts.Timeout, "timeout", 5*time.Minute, "Timeout for one page request")
	f.IntVar(&docparseBenchOpts.MaxTokens, "max-tokens", 0, "Generation bound passed to the engine (0 = the adapter's default)")
	f.DurationVar(&docparseBenchOpts.StartTimeout, "start-timeout", 20*time.Minute, "How long to wait for a started engine to serve its model (covers a first-time download)")
	f.DurationVar(&docparseBenchOpts.VRAMInterval, "vram-interval", 500*time.Millisecond, "nvidia-smi sampling interval")
	f.IntVar(&docparseBenchOpts.GPUIndex, "gpu-index", -1, "Sample only this GPU (default: all)")
	f.BoolVar(&docparseBenchOpts.KeepRunning, "keep-running", false, "Leave the last engine running instead of stopping it")
}

// docparseBenchDeps are the edges of a run, injectable so the command's logic
// is testable without a node, a GPU or an engine.
type docparseBenchDeps struct {
	Now      func() time.Time
	GPU      docbench.GPUQuery
	Version  string
	Stdout   io.Writer
	Progress func(format string, args ...any)
	// NewTarget builds the engine target for the resolved specs. It is called
	// after the options are validated and the output files are created.
	NewTarget func(opts docparseBenchOptions, specs []docbench.Spec, progress func(string, ...any)) (docbench.Target, error)
}

func runDocparseBench(cmd *cobra.Command, _ []string) error {
	opts := docparseBenchOpts
	if err := validateDocparseBenchOptions(cmd, opts); err != nil {
		return err
	}
	cmd.SilenceUsage = true
	if opts.BaseURL == "" {
		// The managed path calls the service handler directly, which cannot see a
		// --node-dir flag (see refuseIfReservationNodeDirUnsupported).
		if err := refuseIfReservationNodeDirUnsupported("citadel docparse bench"); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deps := docparseBenchDeps{
		Now: time.Now, GPU: docbench.QueryNvidiaSMI(opts.GPUIndex), Version: Version, Stdout: cmd.OutOrStdout(),
		Progress: func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) },
		NewTarget: func(o docparseBenchOptions, specs []docbench.Spec, progress func(string, ...any)) (docbench.Target, error) {
			if o.BaseURL != "" {
				return &docbench.URLTarget{BaseURL: o.BaseURL, ImageRef: o.ImageRef}, nil
			}
			_, configDir, err := findAndReadManifest()
			if err != nil {
				return nil, fmt.Errorf("the harness starts engines through this node's manifest: %w", err)
			}
			seen := map[string]bool{}
			var names []string
			for _, s := range specs {
				if !seen[s.Engine] {
					seen[s.Engine] = true
					names = append(names, s.Engine)
				}
			}
			return &docbench.ManagedTarget{
				Ctl:          newDocparseBenchController(configDir, progress),
				Engines:      names,
				StartTimeout: o.StartTimeout,
				KeepRunning:  o.KeepRunning,
				Log:          progress,
			}, nil
		},
	}
	return docparseBenchRun(ctx, opts, deps)
}

func validateDocparseBenchOptions(cmd *cobra.Command, o docparseBenchOptions) error {
	if (o.Pages != "") == o.Sample {
		return errors.New("give exactly one of --pages DIR or --sample")
	}
	if o.Warmup < 0 || o.Repeat < 1 {
		return errors.New("--warmup must be 0 or more and --repeat 1 or more")
	}
	if o.Timeout <= 0 || o.StartTimeout <= 0 || o.VRAMInterval <= 0 {
		return errors.New("--timeout, --start-timeout and --vram-interval must be positive")
	}
	if o.BaseURL != "" {
		if len(o.Engines) != 1 {
			return errors.New("--base-url targets one engine: give exactly one --engine (an engine at a known address)")
		}
		if o.KeepRunning || cmd.Flags().Changed("start-timeout") {
			return errors.New("--keep-running and --start-timeout apply only when the harness starts the engine")
		}
	} else if o.ImageRef != "" {
		return errors.New("--image applies only with --base-url (a started engine's image is read from its container)")
	}
	return nil
}

// docparseBenchRun is the command's body: load pages, create the output files,
// run, write the summary.
func docparseBenchRun(ctx context.Context, opts docparseBenchOptions, deps docparseBenchDeps) error {
	specs := docbench.DefaultSpecs()
	if len(opts.Engines) > 0 {
		var err error
		if specs, err = docbench.ParseSpecs(opts.Engines); err != nil {
			return err
		}
	}
	out := opts.Out
	if out == "" {
		out = "docparse-bench-" + deps.Now().UTC().Format("20060102-150405")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	pagesDir := opts.Pages
	if opts.Sample {
		pagesDir = filepath.Join(out, "sample-pages")
		if err := docbench.WriteSample(pagesDir); err != nil {
			return err
		}
	}
	pages, err := docbench.LoadPageSet(pagesDir)
	if err != nil {
		return err
	}
	// Never overwrite an earlier run's results.
	jsonl, err := os.OpenFile(filepath.Join(out, "results.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("results.jsonl: %w (use a new --out directory)", err)
	}
	defer jsonl.Close()
	summaryPath := filepath.Join(out, "summary.md")
	if _, err := os.Stat(summaryPath); err == nil {
		return fmt.Errorf("%s exists (use a new --out directory)", summaryPath)
	}

	target, err := deps.NewTarget(opts, specs, deps.Progress)
	if err != nil {
		return err
	}
	rep, runErr := docbench.Run(ctx, docbench.Config{
		Pages: pages, Specs: specs, Target: target,
		Warmup: opts.Warmup, Repeat: opts.Repeat, PageTimeout: opts.Timeout, MaxTokens: opts.MaxTokens,
		GPU: deps.GPU, VRAMInterval: opts.VRAMInterval, CitadelVersion: deps.Version,
		Out: jsonl, Progress: deps.Progress, Now: deps.Now,
	})
	if rep != nil && len(rep.Summaries) > 0 {
		var md strings.Builder
		if err := docbench.WriteMarkdown(&md, rep); err != nil {
			return err
		}
		if err := os.WriteFile(summaryPath, []byte(md.String()), 0o644); err != nil {
			return err
		}
		fmt.Fprint(deps.Stdout, md.String())
		fmt.Fprintf(deps.Stdout, "\nWrote %s and %s\n", filepath.Join(out, "results.jsonl"), summaryPath)
	}
	if runErr != nil {
		return runErr
	}
	failed := 0
	for _, s := range rep.Summaries {
		if s.Runs == 0 {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d engine(s) did not run; see the summary", failed)
	}
	return nil
}
