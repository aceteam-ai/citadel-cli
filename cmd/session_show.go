package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
	"github.com/spf13/cobra"
)

var (
	errLaneNotFound   = errors.New("no lane matches that name")
	errLaneAmbiguous  = errors.New("more than one lane matches that name")
	errLaneUnbound    = errors.New("that lane has no observed harness session")
	errTranscriptRead = errors.New("transcript unavailable")
	laneThreadID      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// transcriptOpener opens the transcript for one harness session id. The
// production one reads only the invoking account's own harness directories.
type transcriptOpener func(harness, id string) (*sessiontranscript.Reader, func() error, error)

func openNativeTranscript(harness, id string) (*sessiontranscript.Reader, func() error, error) {
	home, uid, err := sessiontranscript.NativeOwner()
	if err != nil {
		return nil, nil, err
	}
	file, err := sessiontranscript.OpenSession(home, uid, harness, id)
	if err != nil {
		return nil, nil, err
	}
	reader, err := sessiontranscript.NewReader(harness, id, file)
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return reader, file.Close, nil
}

// resolveLane maps a lane name to the harness session observed for it. The
// session id is whatever the lane inventory attributed to that pane. The
// inventory takes it from the pane's open transcript descriptors or, when the
// harness holds none open, from the harness process arguments (a resume or
// session-id flag). Either way it is the invoking user's own process, and
// sessiontranscript.OpenSession confines it to that user's session files by
// exact id, so a name cannot select an arbitrary file.
func resolveLane(panes []laneinventory.Pane, lane string) (harness, id string, err error) {
	if lane == "" || len(lane) > 128 {
		return "", "", errLaneNotFound
	}
	seen := map[string]bool{}
	matched := false
	for _, p := range panes {
		if p.DeclaredSession != lane && p.Target != lane {
			continue
		}
		matched = true
		if !laneinventory.TranscriptHarness(p.Harness) || !laneThreadID.MatchString(strings.ToLower(p.ThreadID)) {
			continue
		}
		key := p.Harness + ":" + strings.ToLower(p.ThreadID)
		if !seen[key] {
			seen[key] = true
			harness, id = p.Harness, strings.ToLower(p.ThreadID)
		}
	}
	switch {
	case len(seen) > 1:
		return "", "", errLaneAmbiguous
	case len(seen) == 1:
		return harness, id, nil
	case matched:
		return "", "", errLaneUnbound
	}
	return "", "", errLaneNotFound
}

type sessionShowResult struct {
	Lane  string                   `json:"lane"`
	Page  sessiontranscript.Page   `json:"page"`
	Index *sessiontranscript.Index `json:"index,omitempty"`
}

func newSessionShowCommand(selected *string, open transcriptOpener, inventory func(context.Context, string) (laneinventory.Report, error)) *cobra.Command {
	var asJSON bool
	var before, after string
	command := &cobra.Command{
		Use:   "show <lane>",
		Short: "Show the last turns of a lane's Claude Code, Codex or Qwen Code conversation without ssh",
		Long: "Reads the bound lane's own transcript on this node, newest 50 turns at most, redacted and size capped.\n" +
			"Use --before with the cursor from a page to go further back, and --after with newer_cursor to follow new turns.",
		Args: cobra.ExactArgs(1), SilenceErrors: true, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if before != "" && after != "" {
				return errors.New("use only one of --before and --after")
			}
			dir, err := selectedDeclaredNodeDir(cmd, *selected)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			report, err := inventory(ctx, dir)
			if err != nil {
				Debug("sessions show: lane inventory unavailable")
				return errTranscriptRead
			}
			harness, id, err := resolveLane(report.Panes, args[0])
			if err != nil {
				return err
			}
			reader, closeFile, err := open(harness, id)
			if err != nil {
				// Only the sentinel kind is logged: never a path or file text.
				Debug("sessions show: transcript open refused or unavailable")
				return errTranscriptRead
			}
			defer closeFile()
			var page sessiontranscript.Page
			switch {
			case after != "":
				page, err = reader.After(ctx, after)
			default:
				page, err = reader.Before(ctx, before)
			}
			if err != nil {
				if errors.Is(err, sessiontranscript.ErrCursor) {
					return sessiontranscript.ErrCursor
				}
				Debug("sessions show: transcript read failed")
				return errTranscriptRead
			}
			result := sessionShowResult{Lane: args[0], Page: page}
			if before == "" && after == "" {
				if idx, err := reader.Summary(ctx); err == nil {
					result.Index = &idx
				}
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			return writeSessionShow(cmd.OutOrStdout(), result)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "Print the bounded page and index as JSON")
	command.Flags().StringVar(&before, "before", "", "Page cursor from an earlier result (older turns)")
	command.Flags().StringVar(&after, "after", "", "newer_cursor from an earlier result (turns added since)")
	return command
}

// plainText makes harness text safe for a terminal: control and format
// characters (escape sequences included) become spaces, except that newlines
// are kept and indented.
func plainText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString("\n    ")
		case r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func writeSessionShow(w io.Writer, res sessionShowResult) error {
	p := res.Page
	if _, err := fmt.Fprintf(w, "Lane %s: %s session %s\n", plainText(res.Lane), p.Harness, p.SessionID); err != nil {
		return err
	}
	for _, t := range p.Turns {
		when := t.Time
		if when == "" {
			when = "-"
		}
		if _, err := fmt.Fprintf(w, "[%s] %s: %s\n", when, t.Role, plainText(t.Text)); err != nil {
			return err
		}
		if t.ToolSummary != "" {
			if _, err := fmt.Fprintf(w, "  tool: %s\n", plainText(t.ToolSummary)); err != nil {
				return err
			}
		}
	}
	if len(p.Turns) == 0 {
		if _, err := fmt.Fprintln(w, "No complete turns yet."); err != nil {
			return err
		}
	}
	if p.Degraded {
		if _, err := fmt.Fprintf(w, "Degraded: %s; turns may be incomplete.\n", p.DegradedReason); err != nil {
			return err
		}
	}
	if p.Truncated {
		if _, err := fmt.Fprintln(w, "Some turns were shortened."); err != nil {
			return err
		}
	}
	if p.Older != "" {
		if _, err := fmt.Fprintf(w, "Older: --before %s\n", p.Older); err != nil {
			return err
		}
	}
	if p.Newer != "" {
		if _, err := fmt.Fprintf(w, "Newer: --after %s\n", p.Newer); err != nil {
			return err
		}
	}
	return nil
}
