package jobs

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The live-TEI integration test (embedding_handler_integration_test.go, build
// tag `integration`) reads these two settings so scripts/smoke-tei-embedding.sh
// can run it against a tiny model in CI (citadel-cli#1933). They live in an
// untagged file so their parsing is covered by the ordinary unit run.

// defaultLiveTEIDim is the dimensionality of the model the shipped tei.yml
// serves (gte-multilingual-base).
const defaultLiveTEIDim = 768

// liveTEIExpectDim returns the embedding dimensionality the live test requires:
// CITADEL_TEI_EXPECT_DIM when set (a positive integer), else the shipped
// model's 768. A malformed value is an error, never a silent default, so a
// smoke run against a different model cannot pass by checking the wrong size.
func liveTEIExpectDim() (int, error) {
	raw := strings.TrimSpace(os.Getenv("CITADEL_TEI_EXPECT_DIM"))
	if raw == "" {
		return defaultLiveTEIDim, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("CITADEL_TEI_EXPECT_DIM=%q is not a positive integer", raw)
	}
	return n, nil
}

// liveTEIRequired reports whether an unreachable TEI must fail the live test
// instead of skipping it. The smoke script sets CITADEL_REQUIRE_LIVE_TEI after
// it started TEI itself, where a skip would hide a broken path.
func liveTEIRequired() bool {
	return strings.TrimSpace(os.Getenv("CITADEL_REQUIRE_LIVE_TEI")) != ""
}

func TestLiveTEIExpectDim(t *testing.T) {
	cases := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{"", defaultLiveTEIDim, false},
		{"384", 384, false},
		{" 384 ", 384, false},
		{"0", 0, true},
		{"-1", 0, true},
		{"abc", 0, true},
	}
	for _, c := range cases {
		t.Setenv("CITADEL_TEI_EXPECT_DIM", c.raw)
		got, err := liveTEIExpectDim()
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err = %v, wantErr %v", c.raw, err, c.wantErr)
		}
		if !c.wantErr && got != c.want {
			t.Fatalf("%q: got %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestLiveTEIRequired(t *testing.T) {
	t.Setenv("CITADEL_REQUIRE_LIVE_TEI", "")
	if liveTEIRequired() {
		t.Fatal("empty CITADEL_REQUIRE_LIVE_TEI must not require TEI")
	}
	t.Setenv("CITADEL_REQUIRE_LIVE_TEI", "1")
	if !liveTEIRequired() {
		t.Fatal("CITADEL_REQUIRE_LIVE_TEI=1 must require TEI")
	}
}
