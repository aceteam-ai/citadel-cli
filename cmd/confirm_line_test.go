package cmd

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadConfirmationLineLeavesLaterAnswers(t *testing.T) {
	in := strings.NewReader("y\nn\n")
	for _, want := range []string{"y\n", "n\n"} {
		got, err := readConfirmationLine(in)
		if err != nil || got != want {
			t.Fatalf("read = %q, %v; want %q", got, err, want)
		}
	}
	got, err := readConfirmationLine(in)
	if got != "" || !errors.Is(err, io.EOF) {
		t.Fatalf("after answers: %q, %v", got, err)
	}
}

func TestReadConfirmationLineFinalLineWithoutNewline(t *testing.T) {
	got, err := readConfirmationLine(strings.NewReader("yes"))
	if got != "yes" || !errors.Is(err, io.EOF) {
		t.Fatalf("read = %q, %v", got, err)
	}
}

func TestReadConfirmationLineIsBounded(t *testing.T) {
	in := strings.NewReader(strings.Repeat("x", maxConfirmationLine+10) + "\n")
	got, err := readConfirmationLine(in)
	if err != nil || len(got) != maxConfirmationLine {
		t.Fatalf("len = %d, err = %v", len(got), err)
	}
}
