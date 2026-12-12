package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveBorrowServe(t *testing.T) {
	on, off := true, false
	cases := []struct {
		name    string
		file    *BorrowServe // nil: no file
		raw     string       // raw file content, used when non-empty
		env     string
		wantOn  bool
		wantSrc string
	}{
		{name: "default off", wantSrc: BorrowServeSourceDefault},
		{name: "env on, no file", env: "1", wantOn: true, wantSrc: BorrowServeSourceEnv},
		{name: "env off, no file", env: "0", wantSrc: BorrowServeSourceEnv},
		{name: "file without the key defers to env", raw: "# nothing set\n", env: "yes", wantOn: true, wantSrc: BorrowServeSourceEnv},
		{name: "file on", file: &BorrowServe{Enabled: &on}, wantOn: true, wantSrc: BorrowServeSourceConfig},
		{name: "file off beats env on", file: &BorrowServe{Enabled: &off}, env: "1", wantSrc: BorrowServeSourceConfig},
		{name: "file on beats env off", file: &BorrowServe{Enabled: &on}, env: "0", wantOn: true, wantSrc: BorrowServeSourceConfig},
		{name: "malformed file fails closed even with env on", raw: "enabled: [not a bool\n", env: "1", wantSrc: BorrowServeSourceInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			switch {
			case tc.raw != "":
				if err := os.WriteFile(filepath.Join(dir, BorrowServeFile), []byte(tc.raw), 0o644); err != nil {
					t.Fatal(err)
				}
			case tc.file != nil:
				if err := SaveBorrowServe(dir, tc.file); err != nil {
					t.Fatal(err)
				}
			}
			gotOn, gotSrc := ResolveBorrowServe(dir, tc.env)
			if gotOn != tc.wantOn || gotSrc != tc.wantSrc {
				t.Fatalf("got on=%v source=%q, want on=%v source=%q", gotOn, gotSrc, tc.wantOn, tc.wantSrc)
			}
		})
	}
}

func TestBorrowServe_SaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	on := true
	if err := SaveBorrowServe(dir, &BorrowServe{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, BorrowServeFile))
	if err != nil || string(data) != "enabled: true\n" {
		t.Fatalf("file = %q, %v", data, err)
	}
	b, err := LoadBorrowServe(dir)
	if err != nil || b.Enabled == nil || !*b.Enabled {
		t.Fatalf("load = %+v, %v", b, err)
	}
}
