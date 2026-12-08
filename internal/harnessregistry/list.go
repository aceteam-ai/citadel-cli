package harnessregistry

import (
	"context"
	"strings"
	"unicode"
)

// Version statuses reported by List. None of them is an error: a missing binary
// and a version outside the tested list are ordinary findings.
const (
	VersionTested       = "tested"
	VersionUntested     = "untested"
	VersionNotInstalled = "not_installed"
	VersionUnknown      = "unknown"
	VersionUnprobed     = "unprobed"
)

// Probe is what a probe function reports for one binary.
type Probe struct {
	Installed bool
	// Version is the parsed version, empty when it could not be read.
	Version string
	// Note is a short reason set when the probe could not run or the exec
	// could not start; it is shown, never fatal.
	Note string
}

// ProbeFunc probes one binary name. The caller owns hardening (privilege drop,
// minimal env, bounded output); List only interprets the result. A returned
// error means the binary was not probed at all.
type ProbeFunc func(ctx context.Context, binary string) (Probe, error)

// Row is one line of `citadel harness list`.
type Row struct {
	ID               string   `json:"id"`
	DisplayName      string   `json:"display_name"`
	Binary           string   `json:"binary"`
	Installed        bool     `json:"installed"`
	InstalledVersion string   `json:"installed_version,omitempty"`
	TestedVersions   []string `json:"tested_versions"`
	VersionStatus    string   `json:"version_status"`
	Wire             string   `json:"wire"`
	Auth             string   `json:"auth"`
	ACP              bool     `json:"acp"`
	Gateway          string   `json:"gateway"`
	VerifyStatus     string   `json:"verify_status"`
	VerifyCount      int      `json:"verify_count"`
	Note             string   `json:"note,omitempty"`
}

// List builds one Row per registry entry using probe.
func List(ctx context.Context, r *Registry, probe ProbeFunc) []Row {
	rows := make([]Row, 0, len(r.Harnesses))
	for i := range r.Harnesses {
		e := &r.Harnesses[i]
		row := Row{
			ID: e.ID, DisplayName: e.DisplayName, Binary: e.Binary,
			TestedVersions: make([]string, 0, len(e.TestedVersions)),
			Wire:           e.Wire, Auth: e.AuthMode(), ACP: e.ACP != nil && e.ACP.Support == "yes",
			Gateway:      e.Gateway.Status,
			VerifyStatus: e.VerifyStatus(), VerifyCount: len(e.VerifyPaths()),
		}
		for _, t := range e.TestedVersions {
			row.TestedVersions = append(row.TestedVersions, t.Version)
		}
		p, err := probe(ctx, e.Binary)
		switch {
		case err != nil:
			row.VersionStatus = VersionUnprobed
			row.Note = sanitizeText(err.Error(), maxShownText)
		case !p.Installed:
			row.VersionStatus = VersionNotInstalled
		default:
			row.Installed = true
			row.InstalledVersion = sanitizeText(p.Version, maxShownText)
			row.Note = sanitizeText(p.Note, maxShownText)
			switch {
			case row.InstalledVersion == "":
				row.VersionStatus = VersionUnknown
			case e.HasTestedVersion(row.InstalledVersion):
				row.VersionStatus = VersionTested
			default:
				row.VersionStatus = VersionUntested
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// maxShownText bounds any probe-derived text shown to a person.
const maxShownText = 64

// sanitizeText drops control characters and anything outside printable ASCII
// and cuts the result to max runes. Probe output comes from a binary the target
// account controls and is printed to a terminal, possibly root's, so escape
// sequences must not survive.
func sanitizeText(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r > unicode.MaxASCII || !unicode.IsPrint(r) {
			continue
		}
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
