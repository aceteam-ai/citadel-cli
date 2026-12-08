package bench

import (
	"fmt"
	"io"
	"strings"
)

// WriteMarkdown writes the summary table and the reproduction facts of a run.
func WriteMarkdown(w io.Writer, rep *Report) error {
	var b strings.Builder
	r := rep.Run
	b.WriteString("# Document-parse benchmark\n\n")
	fmt.Fprintf(&b, "- Started: %s\n", r.StartedAt.Format("2006-01-02 15:04:05 MST"))
	fmt.Fprintf(&b, "- citadel: %s (%s %s/%s)\n", orUnknown(r.CitadelVersion), r.GoVersion, r.OS, r.Arch)
	if r.GPU != nil {
		fmt.Fprintf(&b, "- GPU: %s; driver %s; %d MiB total\n", strings.Join(r.GPU.Names, ", "), r.GPU.Driver, r.GPU.TotalMiB)
	} else {
		b.WriteString("- GPU: not reported (nvidia-smi unavailable)\n")
	}
	fmt.Fprintf(&b, "- Page set: %d pages, sha256 `%s`\n", r.PageSet.Count, r.PageSet.Digest)
	fmt.Fprintf(&b, "- Warm-up runs discarded per engine: %d; measured passes over the set: %d; page timeout %d ms\n",
		r.Options.Warmup, r.Options.Repeat, r.Options.PageTimeoutMS)
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "- Warning: %s\n", w)
	}
	b.WriteString("\n## Results\n\n")
	b.WriteString("| Engine | Model | OK/runs | Failed | Degraded | p50 ms | p90 ms | Pages/min | Similarity (n) | Tables found/expected | VRAM peak MiB (delta) |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range rep.Summaries {
		if s.Error != "" && s.Runs == 0 {
			fmt.Fprintf(&b, "| %s | %s | not run | | | | | | | | |\n", s.Engine, s.Model)
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %d/%d | %d | %d | %s | %s | %s | %s | %s | %s |\n",
			s.Engine, s.Model, s.OK, s.Runs, s.Failed, s.Degraded,
			f1(s.LatencyP50MS), f1(s.LatencyP90MS), f1(s.PagesPerMinute),
			simCell(s), tableCell(s), vramCell(s.VRAM))
	}
	b.WriteString("\n## Reproduction facts\n\n")
	for _, s := range rep.Summaries {
		fmt.Fprintf(&b, "### %s (%s)\n\n", s.Engine, s.Model)
		if s.Error != "" {
			fmt.Fprintf(&b, "- Did not complete: %s\n", s.Error)
		}
		img := s.Image
		fmt.Fprintf(&b, "- Image: %s\n", orUnknown(img.Ref))
		if img.Digest != "" {
			fmt.Fprintf(&b, "- Image digest: `%s` (source: %s)\n", img.Digest, img.DigestSource)
		} else {
			fmt.Fprintf(&b, "- Image digest: not established (source: %s)\n", img.DigestSource)
		}
		if img.ImageID != "" {
			fmt.Fprintf(&b, "- Local image id: `%s`\n", img.ImageID)
		}
		if img.TransformersVersion != "" {
			fmt.Fprintf(&b, "- transformers in the image: %s\n", img.TransformersVersion)
		}
		if len(s.ServedModels) > 0 {
			fmt.Fprintf(&b, "- Models the engine reported: %s\n", strings.Join(s.ServedModels, ", "))
		}
		if s.Managed {
			fmt.Fprintf(&b, "- Started by the harness; ready after %.1f s\n", s.StartSeconds)
		} else {
			b.WriteString("- Engine was already running; the harness did not start it\n")
		}
		if len(s.DegradedBy) > 0 {
			fmt.Fprintf(&b, "- Degraded reasons: %s\n", countsLine(s.DegradedBy))
		}
		if len(s.ErrorsBy) > 0 {
			fmt.Fprintf(&b, "- Failures by kind: %s\n", countsLine(s.ErrorsBy))
		}
		if s.MeanSimilarityAll != nil {
			fmt.Fprintf(&b, "- Mean similarity counting failed runs as 0: %.3f (n=%d)\n", *s.MeanSimilarityAll, s.SimilarityAllN)
		}
		if s.SimilaritySkipped > 0 {
			fmt.Fprintf(&b, "- Runs too long to compare: %d\n", s.SimilaritySkipped)
		}
		if s.TableFalseRuns > 0 {
			fmt.Fprintf(&b, "- Runs that returned a table where the ground truth has none: %d\n", s.TableFalseRuns)
		}
		if v := s.VRAM; v != nil {
			fmt.Fprintf(&b, "- VRAM: baseline %d MiB, peak %d MiB, delta %d MiB over %d samples every %d ms (whole device)\n",
				v.BaselineUsedMiB, v.PeakUsedMiB, v.DeltaMiB, v.Samples, v.IntervalMS)
		} else {
			b.WriteString("- VRAM: not measured (nvidia-smi unavailable)\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("## How to read this\n\n")
	fmt.Fprintf(&b, "- Latency percentiles: %s, over successful runs only.\n", r.Methods.Percentile)
	fmt.Fprintf(&b, "- Throughput: %s.\n", r.Methods.Throughput)
	fmt.Fprintf(&b, "- Similarity: %s. It is a text proxy, not a layout score.\n", r.Methods.Similarity)
	b.WriteString("- VRAM is the whole device's used memory, not the engine's alone, and vLLM reserves its configured fraction up front, so the peak mostly reflects that setting.\n")
	b.WriteString("- Published numbers from the model authors use a different method and are not comparable.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func f1(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *v)
}

func simCell(s *Summary) string {
	if s.MeanSimilarity == nil {
		return "-"
	}
	return fmt.Sprintf("%.3f (%d)", *s.MeanSimilarity, s.SimilarityN)
}

func tableCell(s *Summary) string {
	if s.TableExpectedRuns == 0 {
		return "-"
	}
	return fmt.Sprintf("%d/%d", s.TableFoundRuns, s.TableExpectedRuns)
}

func vramCell(v *VRAMStats) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%d (+%d)", v.PeakUsedMiB, v.DeltaMiB)
}

func countsLine(m map[string]int) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}
