package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/prl"
)

const prlTestOrg = "org-test"

func prlTestDeps(t *testing.T) prlDeps {
	t.Helper()
	root := filepath.Join(t.TempDir(), "prl-keys")
	return prlDeps{
		keyRoot: func() (string, error) { return root, nil },
		nodeOrg: func() string { return prlTestOrg },
		now:     time.Now,
	}
}

func prlTestBind(job string) templateRunBinding {
	return templateRunBinding{JobID: job, NodeID: "node-test", OrgID: prlTestOrg, TemplateKey: "prl", TemplateVersion: 1, ContentHash: "sha256:00"}
}

func writeCSV(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const prlEncodeParams = `{"key_name":"k1","fields":{"name":"full_name","dob":"birth","postal_code":"zip","row_id":"id"}}`

func TestPRLInputSchemasPassTheClosedGate(t *testing.T) {
	out := json.RawMessage(`{"type":"object"}`)
	cases := []struct {
		schema, ok, bad string
	}{
		{prlKeygenInputSchema, `{"key_name":"k1"}`, `{"key_name":"k1","Key_Name":"x"}`},
		{prlEncodeInputSchema, prlEncodeParams, `{"key_name":"k1","fields":{"name":"a","dob":"b","ssn":"c"}}`},
		{prlMatchInputSchema, `{"key_name":"k1","threshold":0.8}`, `{"key_name":"k1","threshold":0.2}`},
	}
	for i, c := range cases {
		if err := jobs.ValidateTemplateParams(json.RawMessage(c.ok), json.RawMessage(c.schema), out); err != nil {
			t.Fatalf("case %d valid params refused: %v", i, err)
		}
		if err := jobs.ValidateTemplateParams(json.RawMessage(c.bad), json.RawMessage(c.schema), out); err == nil {
			t.Fatalf("case %d invalid params accepted", i)
		}
	}
}

func TestPRLBuiltinsAreRegisteredAsAttested(t *testing.T) {
	for _, name := range []string{prlKeygenBuiltinName, prlEncodeBuiltinName, prlMatchBuiltinName} {
		entry, ok := lookupBuiltinTemplateRunner(name)
		if !ok || entry.attested == nil {
			t.Fatalf("%s is not a registered attested builtin", name)
		}
	}
}

// TestPRLEndToEndCanary seeds the source data with unique markers and checks
// that no marker reaches an inline report, an error or the log, while the
// node-local output files do carry the row ids.
func TestPRLEndToEndCanary(t *testing.T) {
	var logs bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	defer log.SetOutput(prevOut)
	defer log.SetFlags(prevFlags)

	deps := prlTestDeps(t)
	ctx := context.Background()
	dir := t.TempDir()

	kg, err := runPRLKeygen(ctx, prlTestBind("j1"), json.RawMessage(`{"key_name":"k1"}`), nil, deps)
	if err != nil {
		t.Fatal(err)
	}
	fp := kg.Report["key_fingerprint"].(string)

	a := writeCSV(t, dir, "a.csv", "id,full_name,birth,zip\n"+
		"CANARYID-A1,Janeqz Canarymarkone,1980-02-03,K1A 0B1\n"+
		"CANARYID-A2,Jonathan Canarymarktwo,1990-07-14,M5V 2T6\n"+
		"CANARYID-A3,,1990-07-14,M5V 2T6\n")
	b := writeCSV(t, dir, "b.csv", "id,full_name,birth,zip\n"+
		"CANARYID-B1,Janeqz Canarymarkone,1980-02-03,K1A 0B1\n"+
		"CANARYID-B2,Jonathon Canarymarktwo,1990-07-14,M5V 2T6\n")
	outA, outB, outM := t.TempDir(), t.TempDir(), t.TempDir()
	encA, err := runPRLEncode(ctx, prlTestBind("j2"), json.RawMessage(prlEncodeParams), []string{a}, outA, deps)
	if err != nil {
		t.Fatal(err)
	}
	encB, err := runPRLEncode(ctx, prlTestBind("j3"), json.RawMessage(prlEncodeParams), []string{b}, outB, deps)
	if err != nil {
		t.Fatal(err)
	}
	rows := encA.Report["rows"].(map[string]any)
	if rows["read"] != int64(3) || rows["encoded"] != int64(2) || rows["invalid"] != int64(1) {
		t.Fatalf("encode rows %v", rows)
	}
	if encA.Report["key_fingerprint"] != fp {
		t.Fatal("encode fingerprint differs from keygen")
	}
	m, err := runPRLMatch(ctx, prlTestBind("j4"), json.RawMessage(`{"key_name":"k1"}`),
		[]string{filepath.Join(outA, prlEncodedOutput), filepath.Join(outB, prlEncodedOutput)}, outM, deps)
	if err != nil {
		t.Fatal(err)
	}
	tiers := m.Report["tiers"].(map[string]any)
	if tiers[prl.TierExact] != int64(1) || tiers[prl.TierHigh].(int64)+tiers[prl.TierPossible].(int64) != 1 {
		t.Fatalf("tiers %v", tiers)
	}
	pairs, err := os.ReadFile(filepath.Join(outM, prlPairsOutput))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pairs), "CANARYID-A1,CANARYID-B1,1.000000,exact") {
		t.Fatalf("pairs file:\n%s", pairs)
	}
	if info, _ := os.Stat(filepath.Join(outM, prlPairsOutput)); info.Mode().Perm() != 0o600 {
		t.Fatalf("pairs mode %v", info.Mode().Perm())
	}

	// Refusals may not echo data either.
	bad := writeCSV(t, dir, "bad.csv", "id,full_name,birth,zip\nCANARYID-X,\"Canary\"markthree,1980-01-01,A\n")
	_, badErr := runPRLEncode(ctx, prlTestBind("j5"), json.RawMessage(prlEncodeParams), []string{bad}, t.TempDir(), deps)
	dup := writeCSV(t, dir, "dup.csv", "id,full_name,birth,zip\nCANARYID-D,Ann Lee,1980-01-01,A\nCANARYID-D,Ann Lee,1980-01-01,A\n")
	_, dupErr := runPRLEncode(ctx, prlTestBind("j6"), json.RawMessage(prlEncodeParams), []string{dup}, t.TempDir(), deps)
	if !errors.Is(badErr, prl.ErrInvalidInput) || !errors.Is(dupErr, prl.ErrDuplicateRowID) {
		t.Fatalf("refusals: %v / %v", badErr, dupErr)
	}

	var blob bytes.Buffer
	for _, r := range []*attestedTemplateResult{kg, encA, encB, m} {
		raw, err := json.Marshal(map[string]any{"report": r.Report, "binding": r.Binding, "usage": r.Usage})
		if err != nil {
			t.Fatal(err)
		}
		blob.Write(raw)
	}
	fmt.Fprint(&blob, badErr, dupErr, logs.String())
	if bytes.Contains(bytes.ToLower(blob.Bytes()), []byte("canary")) {
		t.Fatalf("a source marker reached a report, error or log:\n%s", blob.String())
	}
	// Reports carry no free-text string: every string is a hash, a hex
	// fingerprint or a fixed enum word.
	for _, r := range []*attestedTemplateResult{kg, encA, encB, m} {
		checkPRLReportStrings(t, r.Report)
	}
}

func checkPRLReportStrings(t *testing.T, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			checkPRLReportStrings(t, e)
		}
	case []any:
		for _, e := range x {
			checkPRLReportStrings(t, e)
		}
	case string:
		switch {
		case strings.HasPrefix(x, "sha256:") && len(x) == 71:
		case len(x) == 32 && strings.Trim(x, "0123456789abcdef") == "":
		case x == prl.FieldName || x == prl.FieldDOB || x == prl.FieldPostalCode || x == prl.FieldHealthNumber:
		default:
			t.Fatalf("free-text string in report: %q", x)
		}
	}
}

func TestPRLRefusesMissingKeyBeforeReadingData(t *testing.T) {
	deps := prlTestDeps(t)
	ctx := context.Background()
	// The input paths do not exist: a refusal that named the input would mean
	// data was opened before the key was checked.
	gone := filepath.Join(t.TempDir(), "absent")
	_, err := runPRLEncode(ctx, prlTestBind("j"), json.RawMessage(prlEncodeParams), []string{gone}, t.TempDir(), deps)
	if !errors.Is(err, prl.ErrKeyMissing) {
		t.Fatalf("encode: %v", err)
	}
	_, err = runPRLMatch(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1"}`), []string{gone, gone}, t.TempDir(), deps)
	if !errors.Is(err, prl.ErrKeyMissing) {
		t.Fatalf("match: %v", err)
	}
}

func TestPRLRefusals(t *testing.T) {
	deps := prlTestDeps(t)
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := runPRLKeygen(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1"}`), nil, deps); err != nil {
		t.Fatal(err)
	}
	if _, err := runPRLKeygen(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1"}`), nil, deps); !errors.Is(err, prl.ErrKeyExists) {
		t.Fatalf("keygen twice: %v", err)
	}
	if _, err := runPRLKeygen(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k2"}`), nil, deps); err != nil {
		t.Fatal(err)
	}
	foreign := prlTestBind("j")
	foreign.OrgID = "other-org"
	if _, err := runPRLKeygen(ctx, foreign, json.RawMessage(`{"key_name":"k3"}`), nil, deps); !errors.Is(err, errPRLOrg) {
		t.Fatalf("org: %v", err)
	}
	if _, err := runPRLKeygen(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1","extra":1}`), nil, deps); !errors.Is(err, prl.ErrInvalidParams) {
		t.Fatalf("extra param: %v", err)
	}

	csv := writeCSV(t, dir, "a.csv", "id,full_name,birth,zip\nr1,Ann Lee,1980-01-01,A1\nr2,Bo Chan,1981-01-01,B2\nr3,Cy Diaz,1982-01-01,C3\n")
	encode := func(key, extra string) (string, error) {
		out := t.TempDir()
		params := `{"key_name":"` + key + `","fields":{"name":"full_name","dob":"birth","row_id":"id"}` + extra + `}`
		_, err := runPRLEncode(ctx, prlTestBind("j"), json.RawMessage(params), []string{csv}, out, deps)
		return filepath.Join(out, prlEncodedOutput), err
	}
	k1, err := encode("k1", "")
	if err != nil {
		t.Fatal(err)
	}
	k2, err := encode("k2", "")
	if err != nil {
		t.Fatal(err)
	}
	bits, err := encode("k1", `,"filter_bits":2048`)
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := encode("k1", `,"hash_count":10`)
	if err != nil {
		t.Fatal(err)
	}
	match := func(a, b string) error {
		_, err := runPRLMatch(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1"}`), []string{a, b}, t.TempDir(), deps)
		return err
	}
	if err := match(k1, k1); err != nil {
		t.Fatal(err)
	}
	if err := match(k1, k2); !errors.Is(err, prl.ErrKeyFingerprintMismatch) {
		t.Fatalf("fingerprint: %v", err)
	}
	if err := match(k1, bits); !errors.Is(err, prl.ErrParameterMismatch) {
		t.Fatalf("filter length: %v", err)
	}
	if err := match(k1, hashes); !errors.Is(err, prl.ErrParameterMismatch) {
		t.Fatalf("hash count: %v", err)
	}

	capped := deps
	capped.maxRows = 2
	if _, err := runPRLEncode(ctx, prlTestBind("j"), json.RawMessage(prlEncodeParams), []string{csv}, t.TempDir(), capped); !errors.Is(err, prl.ErrRowCap) {
		t.Fatalf("encode row cap: %v", err)
	}
	capped.maxRows = 5
	if _, err := runPRLMatch(ctx, prlTestBind("j"), json.RawMessage(`{"key_name":"k1"}`), []string{k1, k1}, t.TempDir(), capped); !errors.Is(err, prl.ErrRowCap) {
		t.Fatalf("match row cap: %v", err)
	}
	if _, err := encode("k1", `,"blip_flip_probability":0.9`); !errors.Is(err, prl.ErrInvalidParams) {
		t.Fatalf("blip bound: %v", err)
	}
	if _, err := encode("k1", `,"blip_flip_probability":0.05`); err != nil {
		t.Fatalf("blip on: %v", err)
	}
}
