package prl

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var updateVectors = flag.Bool("update-vectors", false, "rewrite testdata/vectors.json")

func testKey(t *testing.T) *Key {
	t.Helper()
	b := make([]byte, KeyBytes)
	for i := range b {
		b[i] = byte(i)
	}
	k, err := KeyFromBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func defaultParams(fields ...string) Params {
	return Params{FilterBits: DefaultFilterBits, HashCount: DefaultHashCount, Fields: append([]string{FieldName, FieldDOB}, fields...)}
}

func TestNormalize(t *testing.T) {
	cases := []struct{ f, in, want string }{
		{FieldName, "  José  O'Brien-Smith ", "jose o brien smith"},
		{FieldName, "ÅSA\tÖberg", "asa oberg"},
		{FieldName, "123", ""},
		{FieldDOB, "1980-02-29", "19800229"},
		{FieldDOB, "1980/02/03", "19800203"},
		{FieldDOB, "19800203", "19800203"},
		{FieldDOB, "03/02/1980", ""},
		{FieldDOB, "1981-02-29", ""},
		{FieldDOB, "1700-01-01", ""},
		{FieldPostalCode, "k1a 0b1", "K1A0B1"},
		{FieldHealthNumber, "1234-567-890 AB", "1234567890"},
	}
	for _, c := range cases {
		if got := Normalize(c.f, c.in); got != c.want {
			t.Errorf("Normalize(%s, %q) = %q, want %q", c.f, c.in, got, c.want)
		}
	}
}

func TestKeyGenerateAndLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keys")
	fp, err := GenerateKey(dir, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 32 {
		t.Fatalf("fingerprint length %d", len(fp))
	}
	info, err := os.Stat(filepath.Join(dir, "alpha.key"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", info.Mode().Perm())
	}
	k, err := LoadKey(dir, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if k.Fingerprint() != fp {
		t.Fatal("loaded key fingerprint differs")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "alpha.key"))
	printed := fmt.Sprintf("%v %s %#v %+v", k, k, k, k)
	if strings.Contains(printed, hex.EncodeToString(raw)) || strings.Contains(fp, hex.EncodeToString(raw)[:16]) {
		t.Fatal("key bytes are printable")
	}
	if _, err := GenerateKey(dir, "alpha"); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("second keygen: %v", err)
	}
	if k2, _ := LoadKey(dir, "alpha"); k2.Fingerprint() != fp {
		t.Fatal("existing key was replaced")
	}
	if _, err := LoadKey(dir, "missing"); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing key: %v", err)
	}
	if _, err := LoadKey(filepath.Join(dir, "nope"), "alpha"); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing dir: %v", err)
	}
	if _, err := LoadKey(dir, "../alpha"); !errors.Is(err, ErrKeyName) {
		t.Fatalf("bad name: %v", err)
	}
}

func TestKeyLoadRefusesUnsafeFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits and symlinks")
	}
	dir := filepath.Join(t.TempDir(), "keys")
	if _, err := GenerateKey(dir, "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "alpha.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(dir, "alpha"); !errors.Is(err, ErrKeyUnsafe) {
		t.Fatalf("readable key: %v", err)
	}
	if err := os.Chmod(filepath.Join(dir, "alpha.key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "alpha.key"), filepath.Join(dir, "beta.key")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(dir, "beta"); !errors.Is(err, ErrKeyUnsafe) {
		t.Fatalf("symlinked key: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(dir, "alpha"); !errors.Is(err, ErrKeyUnsafe) {
		t.Fatalf("open key dir: %v", err)
	}
}

type vector struct {
	Name     string   `json:"name"`
	DOB      string   `json:"dob"`
	Postal   string   `json:"postal_code"`
	DetKey   string   `json:"det_key"`
	CLKHex   string   `json:"clk_hex"`
	Blocks   []string `json:"blocks"`
	Popcount int      `json:"popcount"`
}

type vectorFile struct {
	KeyHex      string   `json:"key_hex"`
	Fingerprint string   `json:"key_fingerprint"`
	Params      Params   `json:"params"`
	Rows        []vector `json:"rows"`
	// DiceFromRow0 holds Dice scores of row 0 against every row, six decimals.
	DiceFromRow0 []string `json:"dice_from_row0"`
}

func clkHex(words []uint64) string {
	var b bytes.Buffer
	for _, w := range words {
		fmt.Fprintf(&b, "%016x", w)
	}
	return b.String()
}

// TestEncodingVectors pins the construction. Regenerate only together with the
// reference implementation: go test ./internal/prl -run Vectors -update-vectors
func TestEncodingVectors(t *testing.T) {
	k := testKey(t)
	p := defaultParams(FieldPostalCode)
	enc, err := NewEncoder(k, p)
	if err != nil {
		t.Fatal(err)
	}
	inputs := [][3]string{
		{"Jane Q. Smith", "1980-02-03", "K1A 0B1"},
		{"Jane Smith", "1980-02-03", "K1A 0B1"},
		{"Jayne Smyth", "1980-02-03", "K1A0B1"},
		{"Robert Brown", "1975-11-30", "M5V 2T6"},
	}
	got := vectorFile{KeyHex: hex.EncodeToString(k.b[:]), Fingerprint: k.Fingerprint(), Params: p}
	var clks [][]uint64
	for i, in := range inputs {
		values := map[string]string{
			FieldName:       NormalizeName(in[0]),
			FieldDOB:        NormalizeDOB(in[1]),
			FieldPostalCode: NormalizePostal(in[2]),
		}
		rec, ok, err := enc.Encode(fmt.Sprintf("r%d", i), values)
		if err != nil || !ok {
			t.Fatalf("encode %d: %v %v", i, ok, err)
		}
		pop := 0
		for _, w := range rec.CLK {
			for ; w != 0; w &= w - 1 {
				pop++
			}
		}
		got.Rows = append(got.Rows, vector{Name: in[0], DOB: in[1], Postal: in[2], DetKey: rec.DetKey, CLKHex: clkHex(rec.CLK), Blocks: rec.Blocks, Popcount: pop})
		clks = append(clks, rec.CLK)
	}
	for _, c := range clks {
		got.DiceFromRow0 = append(got.DiceFromRow0, fmt.Sprintf("%.6f", Dice(clks[0], c)))
	}
	path := filepath.Join("testdata", "vectors.json")
	raw, _ := json.MarshalIndent(got, "", "  ")
	raw = append(raw, '\n')
	if *updateVectors {
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, want) {
		t.Fatalf("encoding vectors changed:\n%s", raw)
	}
	if got.DiceFromRow0[0] != "1.000000" {
		t.Fatal("self dice")
	}
	if got.Rows[0].DetKey == got.Rows[1].DetKey {
		t.Fatal("different names share a deterministic key")
	}
}

func TestDeterministicAndBLIP(t *testing.T) {
	k := testKey(t)
	values := map[string]string{FieldName: "jane smith", FieldDOB: "19800203"}
	a, _ := NewEncoder(k, defaultParams())
	r1, _, _ := a.Encode("x", values)
	r2, _, _ := a.Encode("x", values)
	if clkHex(r1.CLK) != clkHex(r2.CLK) {
		t.Fatal("BLIP off must be deterministic")
	}
	p := defaultParams()
	p.BLIPFlip = 0.1
	b, err := NewEncoder(k, p)
	if err != nil {
		t.Fatal(err)
	}
	r3, _, _ := b.Encode("x", values)
	if clkHex(r3.CLK) == clkHex(r1.CLK) {
		t.Fatal("BLIP on left the filter unchanged")
	}
	if r3.DetKey != r1.DetKey {
		t.Fatal("BLIP must not touch the deterministic key")
	}
	if _, ok, _ := a.Encode("x", map[string]string{FieldName: "jane"}); ok {
		t.Fatal("row without dob encoded")
	}
}

func TestParamsValidate(t *testing.T) {
	bad := []Params{
		{FilterBits: 1000, HashCount: 20, Fields: []string{FieldName, FieldDOB}},
		{FilterBits: 1024, HashCount: 0, Fields: []string{FieldName, FieldDOB}},
		{FilterBits: 1024, HashCount: 20, Fields: []string{FieldName}},
		{FilterBits: 1024, HashCount: 20, Fields: []string{FieldName, FieldDOB, FieldHealthNumber, FieldPostalCode}},
		{FilterBits: 1024, HashCount: 20, Fields: []string{FieldName, FieldDOB}, BLIPFlip: 0.5},
	}
	for i, p := range bad {
		if err := p.Validate(); !errors.Is(err, ErrInvalidParams) {
			t.Errorf("case %d: %v", i, err)
		}
	}
	if err := defaultParams(FieldPostalCode, FieldHealthNumber).Validate(); err != nil {
		t.Fatal(err)
	}
}

func encodeFile(t *testing.T, k *Key, p Params, rows map[string][2]string, order []string) *bytes.Buffer {
	t.Helper()
	enc, err := NewEncoder(k, p)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := NewEncodedWriter(&buf, Header{Params: p, KeyFingerprint: k.Fingerprint()})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range order {
		r := rows[id]
		rec, ok, err := enc.Encode(id, map[string]string{FieldName: NormalizeName(r[0]), FieldDOB: NormalizeDOB(r[1])})
		if err != nil || !ok {
			t.Fatal(err)
		}
		if err := w.Write(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func open(t *testing.T, b *bytes.Buffer) *EncodedReader {
	t.Helper()
	r, err := OpenEncoded(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMatchTiers(t *testing.T) {
	k := testKey(t)
	p := defaultParams()
	a := encodeFile(t, k, p, map[string][2]string{
		"a1": {"Jane Smith", "1980-02-03"},
		"a2": {"Jonathan Williams", "1990-07-14"},
		"a3": {"Maria Garcia", "1985-05-05"},
	}, []string{"a1", "a2", "a3"})
	b := encodeFile(t, k, p, map[string][2]string{
		"b1": {"Jane Smith", "1980-02-03"},
		"b2": {"Jonathon Williams", "1990-07-14"},
		"b3": {"Peter Nguyen", "1985-05-05"},
	}, []string{"b1", "b2", "b3"})
	var out bytes.Buffer
	st, err := Match(k, open(t, a), open(t, b), MatchOptions{Threshold: DefaultThreshold, HighThreshold: DefaultHighThreshold}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if st.RowsA != 3 || st.RowsB != 3 || st.Tiers[TierExact] != 1 || st.Tiers[TierHigh]+st.Tiers[TierPossible] != 1 {
		t.Fatalf("stats %+v\n%s", st, out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if lines[0] != "row_id_a,row_id_b,score,tier" || lines[1] != "a1,b1,1.000000,exact" || !strings.HasPrefix(lines[2], "a2,b2,") {
		t.Fatalf("pairs:\n%s", out.String())
	}
}

func TestMatchRefusals(t *testing.T) {
	k := testKey(t)
	other, _ := KeyFromBytes(bytes.Repeat([]byte{7}, KeyBytes))
	rows := map[string][2]string{"x": {"Jane Smith", "1980-02-03"}, "y": {"Joe Bloggs", "1970-01-01"}}
	order := []string{"x", "y"}
	base := encodeFile(t, k, defaultParams(), rows, order)
	opts := MatchOptions{Threshold: DefaultThreshold, HighThreshold: DefaultHighThreshold}

	foreign := encodeFile(t, other, defaultParams(), rows, order)
	if _, err := Match(k, open(t, base), open(t, foreign), opts, &bytes.Buffer{}); !errors.Is(err, ErrKeyFingerprintMismatch) {
		t.Fatalf("fingerprint: %v", err)
	}
	if _, err := Match(other, open(t, foreign), open(t, foreign), opts, &bytes.Buffer{}); err != nil {
		t.Fatalf("same foreign key: %v", err)
	}
	if _, err := Match(k, open(t, foreign), open(t, foreign), opts, &bytes.Buffer{}); !errors.Is(err, ErrKeyFingerprintMismatch) {
		t.Fatalf("loaded key differs: %v", err)
	}
	for _, p := range []Params{
		{FilterBits: 2048, HashCount: DefaultHashCount, Fields: []string{FieldName, FieldDOB}},
		{FilterBits: DefaultFilterBits, HashCount: 10, Fields: []string{FieldName, FieldDOB}},
	} {
		diff := encodeFile(t, k, p, rows, order)
		if _, err := Match(k, open(t, base), open(t, diff), opts, &bytes.Buffer{}); !errors.Is(err, ErrParameterMismatch) {
			t.Fatalf("params %+v: %v", p, err)
		}
	}
	capped := opts
	capped.MaxRows = 3
	if _, err := Match(k, open(t, base), open(t, base), capped, &bytes.Buffer{}); !errors.Is(err, ErrRowCap) {
		t.Fatalf("row cap: %v", err)
	}
	capped.MaxRows = 4
	if _, err := Match(k, open(t, base), open(t, base), capped, &bytes.Buffer{}); err != nil {
		t.Fatalf("at cap: %v", err)
	}
	if _, err := OpenEncoded(strings.NewReader(`{"format":"other"}` + "\n")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad header: %v", err)
	}
}

func TestHistogramMergesSmallBuckets(t *testing.T) {
	var scores []float64
	for i := 0; i < 12; i++ {
		scores = append(scores, 0.82)
	}
	for i := 0; i < 3; i++ {
		scores = append(scores, 0.87)
	}
	for i := 0; i < 11; i++ {
		scores = append(scores, 0.97)
	}
	got := Histogram(scores)
	want := []Bucket{{0.5, 0.85, 12}, {0.85, 1.0, 14}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("histogram %v, want %v", got, want)
	}
	for _, b := range got {
		if b.Count < MinBucketCount {
			t.Fatalf("small bucket %v", b)
		}
	}
	if got := Histogram([]float64{0.9, 0.95}); len(got) != 1 || got[0].Count != 2 || got[0].Lower != 0.5 || got[0].Upper != 1 {
		t.Fatalf("tiny histogram %v", got)
	}
	if got := Histogram(nil); len(got) != 1 || got[0].Count != 0 {
		t.Fatalf("empty histogram %v", got)
	}
}
