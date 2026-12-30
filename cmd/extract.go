// cmd/extract.go
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/aceteam-ai/citadel-cli/internal/extract"
	"github.com/spf13/cobra"
)

var extractJSON bool

var extractCmd = &cobra.Command{
	Use:   "extract",
	Short: "On-node text extraction for documents the index cannot read as text",
	Long: `Plan text extraction for PDFs, Office files, mail archives and images so the
node-local index can include them.

  citadel extract plan ~/archive         # what an extraction run would do

The plan is read-only: it writes no sidecar, index row or cache, and it runs
no extractor. PDF pages are measured one by one, and a page is counted for OCR
when its own text layer holds fewer than 100 non-whitespace characters.`,
	SilenceUsage: true,
}

var extractPlanCmd = &cobra.Command{
	Use:   "plan <path>",
	Short: "Report what an extraction run over <path> would do, writing nothing",
	Long: `Walk <path> (a directory or one file) and count, per type, the files an
extractor would handle, the files the index already reads as text, and the
files no extractor supports (reported as skipped_unsupported). For PDFs it
measures each page's text layer and estimates the pages that need OCR.

Symlinks below <path> are not followed, and .git, node_modules, __pycache__,
.venv and vendor directories are skipped, as the indexer skips them.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		rep, err := extract.Plan(ctx, args[0], extract.PlanOptions{})
		if err != nil {
			return err
		}
		if extractJSON {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(rep)
		}
		renderExtractPlan(cmd.OutOrStdout(), rep)
		return nil
	},
}

func init() {
	extractPlanCmd.Flags().BoolVar(&extractJSON, "json", false, "Emit the plan as JSON")
	extractCmd.AddCommand(extractPlanCmd)
	rootCmd.AddCommand(extractCmd)
}

// isExtractPlanCommand scopes the root pre-run exemption to the read-only plan
// leaf.
func isExtractPlanCommand(cmd *cobra.Command) bool {
	return cmd.CommandPath() == "citadel extract plan"
}

func renderExtractPlan(w io.Writer, rep extract.Report) {
	fmt.Fprintf(w, "Extraction plan for %s\n", rep.Root)
	fmt.Fprintf(w, "  files: %d (%d bytes)\n", rep.Files, rep.Bytes)
	formats := make([]string, 0, len(rep.Formats))
	for f := range rep.Formats {
		formats = append(formats, string(f))
	}
	sort.Strings(formats)
	for _, f := range formats {
		c := rep.Formats[extract.Format(f)]
		fmt.Fprintf(w, "  %-6s %6d files %12d bytes\n", f, c.Files, c.Bytes)
	}
	fmt.Fprintf(w, "  text (indexed as is): %d\n", rep.Text.Files)
	fmt.Fprintf(w, "  skipped_unsupported: %d\n", rep.Unsupported.Files)
	exts := make([]string, 0, len(rep.Unsupported.ByExtension))
	for e := range rep.Unsupported.ByExtension {
		exts = append(exts, e)
	}
	sort.Strings(exts)
	for _, e := range exts {
		fmt.Fprintf(w, "    %s: %d\n", e, rep.Unsupported.ByExtension[e])
	}
	p := rep.PDF
	fmt.Fprintf(w, "  pdf: %d files, %d pages, %d pages need OCR in %d files, %d fully digital", p.Files, p.Pages, p.OCRPages, p.FilesWithOCRPages, p.FullyDigital)
	if p.Unmeasured > 0 {
		fmt.Fprintf(w, ", %d not measured", p.Unmeasured)
	}
	if p.Truncated > 0 {
		fmt.Fprintf(w, ", %d over the page limit", p.Truncated)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  OCR pages (thin PDF pages plus images): %d\n", rep.OCRPagesEstimate)
	s := rep.Skipped
	if s.Symlinks+s.NonRegular+s.NoiseDirs+s.Unreadable > 0 {
		fmt.Fprintf(w, "  not examined: %d symlinks, %d special files, %d noise dirs, %d unreadable\n", s.Symlinks, s.NonRegular, s.NoiseDirs, s.Unreadable)
	}
}
