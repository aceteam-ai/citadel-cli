package cmd

// Record matching builtins (citadel-cli#2865): prl-keygen, prl-encode and
// prl-match. internal/prl owns the construction; this file owns the params,
// the node and organization binding, where keys live, and the inline report.
//
// Keys live outside the workspace, under the node config dir, one directory per
// organization (prlKeyDir). A key is never returned, logged or written to the
// workspace. Every run loads its key before it opens any input, so a missing
// key refuses before data is read. Reports hold only numbers, fixed enum words
// and hashes: row ids, pairs and encodings stay in node-local output files.

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/prl"
)

const (
	prlKeygenBuiltinName = "prl-keygen"
	prlEncodeBuiltinName = "prl-encode"
	prlMatchBuiltinName  = "prl-match"

	prlEncodedOutput = "encoded.prl.jsonl"
	prlPairsOutput   = "pairs.csv"
	prlReportVersion = 1
	prlBindingSchema = "citadel-prl-binding-v1"
)

// The closed input schemas an approved template uses for each runner. The
// builtins decode params with the same exact key set.
const (
	prlKeyNameSchema     = `{"type":"string","pattern":"^[a-z0-9][a-z0-9_-]{0,63}$"}`
	prlKeygenInputSchema = `{"type":"object","additionalProperties":false,"required":["key_name"],"properties":{"key_name":` + prlKeyNameSchema + `}}`
	prlEncodeInputSchema = `{"type":"object","additionalProperties":false,"required":["key_name","fields"],"properties":{"key_name":` + prlKeyNameSchema + `,` +
		`"fields":{"type":"object","additionalProperties":false,"required":["name","dob"],"properties":{"name":{"type":"string","minLength":1,"maxLength":256},"dob":{"type":"string","minLength":1,"maxLength":256},"postal_code":{"type":"string","minLength":1,"maxLength":256},"health_number":{"type":"string","minLength":1,"maxLength":256},"row_id":{"type":"string","minLength":1,"maxLength":256}}},` +
		`"filter_bits":{"type":"integer","minimum":512,"maximum":4096,"multipleOf":64},"hash_count":{"type":"integer","minimum":1,"maximum":64},"blip_flip_probability":{"type":"number","minimum":0,"maximum":0.25}}}`
	prlMatchInputSchema = `{"type":"object","additionalProperties":false,"required":["key_name"],"properties":{"key_name":` + prlKeyNameSchema + `,"threshold":{"type":"number","minimum":0.5,"maximum":1},"high_threshold":{"type":"number","minimum":0.5,"maximum":1}}}`
)

// errPRLOrg refuses a run whose stream organization is not this node's.
var errPRLOrg = errors.New("prl: the job's organization is not this node's organization")

type prlDeps struct {
	// keyRoot is the directory holding every organization's key directory.
	keyRoot func() (string, error)
	nodeOrg func() string
	now     func() time.Time
	// maxRows is the row cap; 0 is prl.MaxRowsPerRun.
	maxRows int
}

var prlDepsFactory = livePRLDeps

func livePRLDeps() prlDeps {
	return prlDeps{
		keyRoot: func() (string, error) {
			dir := network.GetNodeConfigDir()
			if strings.TrimSpace(dir) == "" {
				return "", fmt.Errorf("node config directory is not resolved")
			}
			return filepath.Join(dir, "prl-keys"), nil
		},
		nodeOrg: nodeJobOrgID,
		now:     time.Now,
	}
}

func init() {
	registerAttestedTemplateRunner(prlKeygenBuiltinName, func(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string) (*attestedTemplateResult, error) {
		return runPRLKeygen(ctx, bind, params, inputs, prlDepsFactory())
	})
	registerAttestedTemplateRunner(prlEncodeBuiltinName, func(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string) (*attestedTemplateResult, error) {
		return runPRLEncode(ctx, bind, params, inputs, outDir, prlDepsFactory())
	})
	registerAttestedTemplateRunner(prlMatchBuiltinName, func(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string) (*attestedTemplateResult, error) {
		return runPRLMatch(ctx, bind, params, inputs, outDir, prlDepsFactory())
	})
}

// prlBinding is hashed into the signed receipt's input_sha256.
type prlBinding struct {
	Schema              string `json:"schema"`
	Runner              string `json:"runner"`
	TemplateKey         string `json:"template_key"`
	TemplateVersion     int    `json:"template_version"`
	TemplateContentHash string `json:"template_content_hash"`
	NodeID              string `json:"node_id"`
	OrganizationID      string `json:"organization_id"`
	JobID               string `json:"job_id"`
	KeyFingerprint      string `json:"key_fingerprint"`
}

func newPRLBinding(runner string, bind templateRunBinding, fingerprint string) prlBinding {
	return prlBinding{
		Schema:              prlBindingSchema,
		Runner:              runner,
		TemplateKey:         bind.TemplateKey,
		TemplateVersion:     bind.TemplateVersion,
		TemplateContentHash: bind.ContentHash,
		NodeID:              bind.NodeID,
		OrganizationID:      bind.OrgID,
		JobID:               bind.JobID,
		KeyFingerprint:      fingerprint,
	}
}

// prlKeyDir returns this organization's key directory. The organization id is
// hashed so it never becomes a path segment as is.
func prlKeyDir(deps prlDeps, bind templateRunBinding) (string, error) {
	org := deps.nodeOrg()
	if bind.OrgID == "" || org == "" || bind.OrgID != org {
		return "", errPRLOrg
	}
	root, err := deps.keyRoot()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(bind.OrgID))
	return filepath.Join(root, "org-"+hex.EncodeToString(sum[:8])), nil
}

func prlKeyName(m map[string]any) (string, error) {
	name, ok := m["key_name"].(string)
	if !ok {
		return "", fmt.Errorf("%w: key_name is required", prl.ErrInvalidParams)
	}
	if err := prl.ValidateKeyName(name); err != nil {
		return "", err
	}
	return name, nil
}

func prlNumber(m map[string]any, key string, def float64) (float64, error) {
	v, ok := m[key]
	if !ok {
		return def, nil
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%w: %s must be a number", prl.ErrInvalidParams, key)
	}
	f, err := n.Float64()
	if err != nil {
		return 0, fmt.Errorf("%w: %s must be a number", prl.ErrInvalidParams, key)
	}
	return f, nil
}

func prlInt(m map[string]any, key string, def int) (int, error) {
	f, err := prlNumber(m, key, float64(def))
	if err != nil {
		return 0, err
	}
	if f != float64(int(f)) {
		return 0, fmt.Errorf("%w: %s must be an integer", prl.ErrInvalidParams, key)
	}
	return int(f), nil
}

func prlMaxRows(deps prlDeps) int {
	if deps.maxRows > 0 {
		return deps.maxRows
	}
	return prl.MaxRowsPerRun
}

func prlMillis(d time.Duration) int64 { return d.Milliseconds() }

func runPRLKeygen(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, deps prlDeps) (*attestedTemplateResult, error) {
	start := deps.now()
	m, err := decodeBuiltinParams(params, "key_name")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", prl.ErrInvalidParams, err)
	}
	name, err := prlKeyName(m)
	if err != nil {
		return nil, err
	}
	if len(inputs) != 0 {
		return nil, fmt.Errorf("%w: prl-keygen takes no input files", prl.ErrInvalidParams)
	}
	dir, err := prlKeyDir(deps, bind)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fp, err := prl.GenerateKey(dir, name)
	if err != nil {
		return nil, err
	}
	return &attestedTemplateResult{
		Binding: newPRLBinding(prlKeygenBuiltinName, bind, fp),
		Report: map[string]any{
			"report_version":  int64(prlReportVersion),
			"key_fingerprint": fp,
			"durations_ms":    map[string]any{"total": prlMillis(deps.now().Sub(start))},
		},
		Usage: map[string]any{"prl_rows": int64(0)},
	}, nil
}

// prlFieldMap is the encode field map: a prl field (or row_id) to a CSV
// column header.
type prlFieldMap struct {
	columns map[string]string
	fields  []string
}

func parsePRLFieldMap(v any) (prlFieldMap, error) {
	raw, ok := v.(map[string]any)
	if !ok {
		return prlFieldMap{}, fmt.Errorf("%w: fields must be an object", prl.ErrInvalidParams)
	}
	fm := prlFieldMap{columns: map[string]string{}}
	for k, col := range raw {
		s, ok := col.(string)
		if !ok || s == "" || len(s) > 256 {
			return prlFieldMap{}, fmt.Errorf("%w: fields.%s must name a column", prl.ErrInvalidParams, k)
		}
		switch k {
		case prl.FieldName, prl.FieldDOB, prl.FieldPostalCode, prl.FieldHealthNumber, "row_id":
		default:
			return prlFieldMap{}, fmt.Errorf("%w: unknown field in fields", prl.ErrInvalidParams)
		}
		fm.columns[k] = s
	}
	if fm.columns[prl.FieldName] == "" || fm.columns[prl.FieldDOB] == "" {
		return prlFieldMap{}, fmt.Errorf("%w: fields.name and fields.dob are required", prl.ErrInvalidParams)
	}
	for _, f := range []string{prl.FieldName, prl.FieldDOB, prl.FieldPostalCode, prl.FieldHealthNumber} {
		if fm.columns[f] != "" {
			fm.fields = append(fm.fields, f)
		}
	}
	return fm, nil
}

func runPRLEncode(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string, deps prlDeps) (*attestedTemplateResult, error) {
	start := deps.now()
	m, err := decodeBuiltinParams(params, "key_name", "fields", "filter_bits", "hash_count", "blip_flip_probability")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", prl.ErrInvalidParams, err)
	}
	name, err := prlKeyName(m)
	if err != nil {
		return nil, err
	}
	fm, err := parsePRLFieldMap(m["fields"])
	if err != nil {
		return nil, err
	}
	p := prl.Params{Fields: fm.fields}
	if p.FilterBits, err = prlInt(m, "filter_bits", prl.DefaultFilterBits); err != nil {
		return nil, err
	}
	if p.HashCount, err = prlInt(m, "hash_count", prl.DefaultHashCount); err != nil {
		return nil, err
	}
	if p.BLIPFlip, err = prlNumber(m, "blip_flip_probability", 0); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if len(inputs) != 1 {
		return nil, fmt.Errorf("%w: prl-encode takes exactly one input file", prl.ErrInvalidParams)
	}
	dir, err := prlKeyDir(deps, bind)
	if err != nil {
		return nil, err
	}
	// The key is loaded before the input is opened.
	key, err := prl.LoadKey(dir, name)
	if err != nil {
		return nil, err
	}
	enc, err := prl.NewEncoder(key, p)
	if err != nil {
		return nil, err
	}
	fp := key.Fingerprint()

	in, err := os.Open(inputs[0])
	if err != nil {
		return nil, fmt.Errorf("%w: input is not readable", prl.ErrInvalidInput)
	}
	defer in.Close()
	inHash := sha256.New()
	outPath := filepath.Join(outDir, prlEncodedOutput)
	if err := removeStaleBuiltinOutput(outPath); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("prl: create encoded output: %w", err)
	}
	outHash := sha256.New()
	stats, err := prlEncodeCSV(ctx, io.TeeReader(in, inHash), io.MultiWriter(out, outHash), enc, fm, prl.Header{Params: p, KeyFingerprint: fp}, prlMaxRows(deps))
	if cerr := out.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("prl: close encoded output: %w", cerr)
	}
	if err != nil {
		_ = os.Remove(outPath)
		return nil, err
	}
	return &attestedTemplateResult{
		Outputs: []string{prlEncodedOutput},
		Binding: newPRLBinding(prlEncodeBuiltinName, bind, fp),
		Report: map[string]any{
			"report_version":  int64(prlReportVersion),
			"key_fingerprint": fp,
			"params":          prlParamsReport(p),
			"rows": map[string]any{
				"read":    int64(stats.read),
				"encoded": int64(stats.encoded),
				"invalid": int64(stats.read - stats.encoded),
			},
			"files": map[string]any{
				"input_sha256":  prlSum(inHash),
				"output_sha256": prlSum(outHash),
			},
			"durations_ms": map[string]any{"total": prlMillis(deps.now().Sub(start))},
		},
		Usage: map[string]any{"prl_rows": int64(stats.read)},
	}, nil
}

func prlSum(h hash.Hash) string { return "sha256:" + hex.EncodeToString(h.Sum(nil)) }

func prlParamsReport(p prl.Params) map[string]any {
	fields := make([]any, 0, len(p.Fields))
	for _, f := range p.Fields {
		fields = append(fields, f)
	}
	return map[string]any{
		"filter_bits":           int64(p.FilterBits),
		"hash_count":            int64(p.HashCount),
		"fields":                fields,
		"blip_flip_probability": p.BLIPFlip,
	}
}

type prlEncodeStats struct{ read, encoded int }

// prlEncodeCSV reads a CSV with a header row and writes the encoded file.
// Errors name a line number at most, never a cell.
func prlEncodeCSV(ctx context.Context, in io.Reader, out io.Writer, enc *prl.Encoder, fm prlFieldMap, h prl.Header, maxRows int) (prlEncodeStats, error) {
	r := csv.NewReader(in)
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		return prlEncodeStats{}, fmt.Errorf("%w: missing CSV header row", prl.ErrInvalidInput)
	}
	index := map[string]int{}
	dup := map[string]bool{}
	for i, col := range header {
		if i == 0 {
			col = strings.TrimPrefix(col, "\ufeff")
		}
		if _, seen := index[col]; seen {
			dup[col] = true
		}
		index[col] = i
	}
	cols := map[string]int{}
	for f, col := range fm.columns {
		i, ok := index[col]
		if !ok || dup[col] {
			return prlEncodeStats{}, fmt.Errorf("%w: fields.%s does not name exactly one column", prl.ErrInvalidInput, f)
		}
		cols[f] = i
	}
	rowIDCol, hasRowID := cols["row_id"]

	w, err := prl.NewEncodedWriter(out, h)
	if err != nil {
		return prlEncodeStats{}, err
	}
	var st prlEncodeStats
	seen := map[string]struct{}{}
	values := make(map[string]string, len(fm.fields))
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			line := 0
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				line = pe.Line
			}
			return prlEncodeStats{}, fmt.Errorf("%w: CSV line %d is malformed", prl.ErrInvalidInput, line)
		}
		st.read++
		if st.read > maxRows {
			return prlEncodeStats{}, fmt.Errorf("%w: more than %d rows", prl.ErrRowCap, maxRows)
		}
		if st.read%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return prlEncodeStats{}, err
			}
		}
		rowID := fmt.Sprintf("row-%d", st.read)
		if hasRowID {
			rowID = rec[rowIDCol]
			if rowID == "" || len(rowID) > prl.MaxRowIDBytes {
				return prlEncodeStats{}, fmt.Errorf("%w: data row %d has an empty or oversized row id", prl.ErrInvalidInput, st.read)
			}
			if _, dupID := seen[rowID]; dupID {
				return prlEncodeStats{}, fmt.Errorf("%w: data row %d", prl.ErrDuplicateRowID, st.read)
			}
			seen[rowID] = struct{}{}
		}
		for _, f := range fm.fields {
			values[f] = prl.Normalize(f, rec[cols[f]])
		}
		encoded, ok, err := enc.Encode(rowID, values)
		if err != nil {
			return prlEncodeStats{}, err
		}
		if !ok {
			continue
		}
		if err := w.Write(encoded); err != nil {
			return prlEncodeStats{}, fmt.Errorf("prl: write encoded output: %w", err)
		}
		st.encoded++
	}
	if err := w.Flush(); err != nil {
		return prlEncodeStats{}, fmt.Errorf("prl: write encoded output: %w", err)
	}
	return st, nil
}

func runPRLMatch(ctx context.Context, bind templateRunBinding, params json.RawMessage, inputs []string, outDir string, deps prlDeps) (*attestedTemplateResult, error) {
	start := deps.now()
	m, err := decodeBuiltinParams(params, "key_name", "threshold", "high_threshold")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", prl.ErrInvalidParams, err)
	}
	name, err := prlKeyName(m)
	if err != nil {
		return nil, err
	}
	opts := prl.MatchOptions{MaxRows: prlMaxRows(deps)}
	if opts.Threshold, err = prlNumber(m, "threshold", prl.DefaultThreshold); err != nil {
		return nil, err
	}
	if opts.HighThreshold, err = prlNumber(m, "high_threshold", prl.DefaultHighThreshold); err != nil {
		return nil, err
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if len(inputs) != 2 {
		return nil, fmt.Errorf("%w: prl-match takes exactly two encoded files", prl.ErrInvalidParams)
	}
	dir, err := prlKeyDir(deps, bind)
	if err != nil {
		return nil, err
	}
	// The key is loaded before either input is opened.
	key, err := prl.LoadKey(dir, name)
	if err != nil {
		return nil, err
	}
	fp := key.Fingerprint()

	var readers [2]*prl.EncodedReader
	var hashes [2]hash.Hash
	for i, path := range inputs {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("%w: encoded file %d is not readable", prl.ErrInvalidInput, i+1)
		}
		defer f.Close()
		hashes[i] = sha256.New()
		readers[i], err = prl.OpenEncoded(io.TeeReader(f, hashes[i]))
		if err != nil {
			return nil, err
		}
	}
	if err := prl.CheckHeaders(key, readers[0].Header(), readers[1].Header()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	outPath := filepath.Join(outDir, prlPairsOutput)
	if err := removeStaleBuiltinOutput(outPath); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("prl: create pairs output: %w", err)
	}
	outHash := sha256.New()
	matchStart := deps.now()
	stats, err := prl.Match(key, readers[0], readers[1], opts, io.MultiWriter(out, outHash))
	if cerr := out.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("prl: close pairs output: %w", cerr)
	}
	if err != nil {
		_ = os.Remove(outPath)
		return nil, err
	}
	matchDur := deps.now().Sub(matchStart)

	histogram := make([]any, 0, len(prl.HistogramEdges))
	for _, b := range prl.Histogram(stats.FuzzyScores) {
		histogram = append(histogram, map[string]any{"lower": b.Lower, "upper": b.Upper, "count": int64(b.Count)})
	}
	paramsReport := prlParamsReport(readers[0].Header().Params)
	paramsReport["threshold"] = opts.Threshold
	paramsReport["high_threshold"] = opts.HighThreshold
	paramsReport["min_bucket_count"] = int64(prl.MinBucketCount)
	return &attestedTemplateResult{
		Outputs: []string{prlPairsOutput},
		Binding: newPRLBinding(prlMatchBuiltinName, bind, fp),
		Report: map[string]any{
			"report_version":  int64(prlReportVersion),
			"key_fingerprint": fp,
			"params":          paramsReport,
			"rows":            map[string]any{"a": int64(stats.RowsA), "b": int64(stats.RowsB)},
			"tiers": map[string]any{
				prl.TierExact:    int64(stats.Tiers[prl.TierExact]),
				prl.TierHigh:     int64(stats.Tiers[prl.TierHigh]),
				prl.TierPossible: int64(stats.Tiers[prl.TierPossible]),
			},
			"score_histogram":  histogram,
			"blocks_oversized": int64(stats.BlocksOversized),
			"files": map[string]any{
				"input_a_sha256": prlSum(hashes[0]),
				"input_b_sha256": prlSum(hashes[1]),
				"output_sha256":  prlSum(outHash),
			},
			"durations_ms": map[string]any{
				"match": prlMillis(matchDur),
				"total": prlMillis(deps.now().Sub(start)),
			},
		},
		Usage: map[string]any{"prl_rows": int64(stats.RowsA + stats.RowsB)},
	}, nil
}
