// Command public-text-check scans the title and body about to be posted to
// a public surface (issue, pull request, comment) for private details and
// blocks the post when anything matches.
//
// Usage:
//
//	public-text-check [--denylist <path>] [--allow <category> --reason <text>]
//
// The title and body are read from stdin. Exit codes: 0 when the text is
// clean or fully overridden, 1 when a match blocked the post, 2 on usage
// errors. Matched text is never printed; only the category and line number.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/publictext"
)

func defaultDenylistPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = ""
	}
	return filepath.Join(dir, "citadel-public-text", "deny.txt")
}

func validCategory(c string) bool {
	switch c {
	case publictext.CategoryCobrowseSession, publictext.CategoryNodeID,
		publictext.CategoryPrivateIP, publictext.CategoryInternalHost,
		publictext.CategoryDenylist:
		return true
	}
	return false
}

// logOverride appends an override record to a local log outside the repo and
// mirrors it on stderr. The matched text is never part of the record.
func logOverride(category, reason string) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		if home, err := platform.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".local", "state")
		}
	}
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "citadel-public-text", "allow.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "public-text-check: warning: cannot write override log: %v\n", err)
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "public-text-check: warning: cannot write override log: %v\n", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s allow category=%q reason=%q\n",
		time.Now().UTC().Format(time.RFC3339), category, reason)
}

func run(stdin io.Reader, stdout, stderr io.Writer, denylistPath, allow, reason string) int {
	if allow != "" && !validCategory(allow) {
		fmt.Fprintf(stderr, "public-text-check: unknown category %q\n", allow)
		return 2
	}
	if allow != "" && strings.TrimSpace(reason) == "" {
		fmt.Fprintf(stderr, "public-text-check: --allow requires --reason\n")
		return 2
	}
	denylist, err := publictext.LoadDenylist(denylistPath)
	if err != nil {
		fmt.Fprintf(stderr, "public-text-check: cannot read denylist: %v\n", err)
		return 2
	}
	text, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "public-text-check: cannot read stdin: %v\n", err)
		return 2
	}
	findings := publictext.Scan(string(text), denylist)
	blocked := false
	for _, f := range findings {
		if f.Category == allow {
			logOverride(f.Category, reason)
			fmt.Fprintf(stdout, "public-text-check: override: category %q allowed (reason: %s)\n", f.Category, reason)
			continue
		}
		blocked = true
		fmt.Fprintf(stderr, "public-text-check: blocked: category %q at line %d (matched text withheld)\n", f.Category, f.Line)
	}
	if blocked {
		return 1
	}
	fmt.Fprintf(stdout, "public-text-check: ok\n")
	return 0
}

func main() {
	denylistPath := flag.String("denylist", defaultDenylistPath(), "path to a denylist file kept outside the repo (one term per line)")
	allow := flag.String("allow", "", "category to allow past the check (requires --reason)")
	reason := flag.String("reason", "", "reason for an --allow override; recorded in a local log")
	flag.Parse()
	os.Exit(run(os.Stdin, os.Stdout, os.Stderr, *denylistPath, *allow, *reason))
}
