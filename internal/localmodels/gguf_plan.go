package localmodels

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
)

type HFModelFitPlan struct {
	Repository string
	Commit     string
	Files      []HFFile
	Fit        GGUFFit
}

func (c *hfClient) resolveGGUF(ctx context.Context, ref HFModelRef, quant string) (string, string, []HFFile, error) {
	commit, files, err := c.plan(ctx, ref, quant)
	if err == nil {
		return ref.Repo, commit, files, nil
	}
	if !errors.Is(err, errNoGGUF) || ref.Revision != "main" {
		return "", "", nil, err
	}
	filters := url.Values{}
	filters.Add("filter", "base_model:quantized:"+ref.Repo)
	filters.Add("filter", "gguf")
	filters.Set("limit", "20")
	var related []struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
	}
	_, err = c.metadata(ctx, c.base.String()+"/api/models?"+filters.Encode(), &related)
	if err != nil {
		return "", "", nil, err
	}
	if len(related) > 20 {
		return "", "", nil, fmt.Errorf("too many GGUF conversions returned")
	}
	sort.Slice(related, func(i, j int) bool { return related[i].ID < related[j].ID })
	baseTag := "base_model:quantized:" + ref.Repo
	for _, candidate := range related {
		foundTag := false
		for _, tag := range candidate.Tags {
			if tag == baseTag {
				foundTag = true
				break
			}
		}
		if !foundTag {
			continue
		}
		parsed, parseErr := ParseHFModelRef(candidate.ID)
		if parseErr != nil || parsed.Repo == ref.Repo {
			continue
		}
		commit, files, planErr := c.plan(ctx, parsed, quant)
		if planErr == nil {
			return parsed.Repo, commit, files, nil
		}
		if !errors.Is(planErr, errNoGGUF) {
			return "", "", nil, planErr
		}
	}
	return "", "", nil, fmt.Errorf("no GGUF conversion matches %s", quant)
}

// PlanHFGGUF resolves a pinned commit and reads only bounded GGUF prefixes.
// It is called by a typed local command, never by a background poller.
func PlanHFGGUF(ctx context.Context, ref HFModelRef, quant string, hardware GGUFHardware,
	contextTokens uint64, images bool) (HFModelFitPlan, error) {
	if err := requireExplicitNetworkRequest(ctx); err != nil {
		return HFModelFitPlan{}, err
	}
	client := productionHFClient()
	return client.planGGUF(ctx, ref, quant, hardware, contextTokens, images)
}

func (c *hfClient) planGGUF(ctx context.Context, ref HFModelRef, quant string, hardware GGUFHardware,
	contextTokens uint64, images bool) (HFModelFitPlan, error) {
	repo, commit, files, err := c.resolveGGUF(ctx, ref, quant)
	if err != nil {
		return HFModelFitPlan{}, err
	}
	var headers []GGUFHeader
	for _, file := range files {
		header, err := c.readGGUFHeader(ctx, repo, commit, file)
		if err != nil {
			return HFModelFitPlan{}, fmt.Errorf("read %s header: %w", file.Path, err)
		}
		headers = append(headers, header)
	}
	fit, err := PlanGGUFFit(headers, hardware, contextTokens, images)
	if err != nil {
		return HFModelFitPlan{}, err
	}
	return HFModelFitPlan{Repository: repo, Commit: commit, Files: files, Fit: fit}, nil
}
