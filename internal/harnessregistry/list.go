package harnessregistry

import "context"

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
			Wire:           e.Wire, Gateway: e.Gateway.Status,
			VerifyStatus: e.VerifyStatus(), VerifyCount: len(e.VerifyPaths()),
		}
		for _, t := range e.TestedVersions {
			row.TestedVersions = append(row.TestedVersions, t.Version)
		}
		p, err := probe(ctx, e.Binary)
		switch {
		case err != nil:
			row.VersionStatus = VersionUnprobed
			row.Note = err.Error()
		case !p.Installed:
			row.VersionStatus = VersionNotInstalled
		default:
			row.Installed = true
			row.InstalledVersion = p.Version
			row.Note = p.Note
			switch {
			case p.Version == "":
				row.VersionStatus = VersionUnknown
			case e.HasTestedVersion(p.Version):
				row.VersionStatus = VersionTested
			default:
				row.VersionStatus = VersionUntested
			}
		}
		rows = append(rows, row)
	}
	return rows
}
