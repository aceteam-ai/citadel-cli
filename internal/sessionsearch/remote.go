package sessionsearch

import (
	"strings"
	"time"
)

// RemoteReport is the narrower wire projection for owner-authorized node jobs.
// It never carries a home path or the unbounded local snippet set.
type RemoteReport struct {
	Hits     []RemoteHit    `json:"hits"`
	Coverage RemoteCoverage `json:"coverage"`
}

type RemoteCoverage struct {
	Oldest      time.Time `json:"oldest"`
	Partial     bool      `json:"partial"`
	Unavailable []string  `json:"unavailable,omitempty"`
	Bounds      []string  `json:"bounds,omitempty"`
}

type RemoteHit struct {
	ID         string    `json:"session_id"`
	Harness    string    `json:"harness"`
	Title      string    `json:"title"`
	State      string    `json:"state"`
	LastActive time.Time `json:"last_active"`
	Location   string    `json:"location,omitempty"`
	Open       string    `json:"open,omitempty"`
	Snippets   []Snippet `json:"snippets"`
}

// ProjectRemote repeats the display guard at the wire boundary. The local
// search may keep one snippet per query word; remote results cap at three.
func ProjectRemote(report Report) RemoteReport {
	out := RemoteReport{Hits: []RemoteHit{}, Coverage: RemoteCoverage{
		Oldest: report.Oldest, Partial: report.Partial,
		Unavailable: append([]string(nil), report.Unavailable...),
		Bounds:      append([]string(nil), report.Bounds...),
	}}
	for _, hit := range report.Hits {
		if len(out.Hits) == 20 {
			out.Coverage.Partial = true
			break
		}
		if !uuid.MatchString(hit.ID) || (hit.Harness != "claude" && hit.Harness != "codex") {
			continue
		}
		projected := RemoteHit{
			ID: hit.ID, Harness: hit.Harness, Title: safe(hit.Title), State: hit.State,
			LastActive: hit.LastActive, Snippets: []Snippet{},
		}
		switch projected.State {
		case "running", "ended", "pruned", "unknown":
		default:
			projected.State = "unknown"
		}
		if paneTarget.MatchString(hit.Location) {
			projected.Location = hit.Location
		}
		switch {
		case hit.Harness == "claude" && hit.Open == "claude -r "+hit.ID:
			projected.Open = hit.Open
		case hit.Harness == "codex" && hit.Open == "codex resume "+hit.ID:
			projected.Open = hit.Open
		case projected.Location != "" && hit.Open == "tmux switch-client -t "+projected.Location:
			projected.Open = hit.Open
		case strings.HasPrefix(hit.Open, "citadel attach ") && projected.Location != "":
			name := strings.TrimPrefix(hit.Open, "citadel attach ")
			if validName(name) && safe(name) != withheld {
				projected.Open = hit.Open
			}
		}
		for _, snippet := range hit.Snippets {
			if len(projected.Snippets) == 3 {
				break
			}
			text := safe(snippet.Text)
			if text != withheld {
				runes := []rune(text)
				if len(runes) > 200 {
					text = string(runes[:200])
				}
			}
			projected.Snippets = append(projected.Snippets, Snippet{Kind: snippet.Kind, Text: text, Time: snippet.Time})
		}
		out.Hits = append(out.Hits, projected)
	}
	return out
}
