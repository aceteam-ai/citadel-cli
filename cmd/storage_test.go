package cmd

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/storage"
)

func TestWriteStorageBuckets_Table(t *testing.T) {
	var buf bytes.Buffer
	buckets := []storage.Bucket{{Name: "backups", Bytes: 2048, Objects: 3}}
	if err := writeStorageBuckets(&buf, buckets, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"BUCKET", "backups", "3", "2.0 KiB"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output %q missing %q", out, want)
		}
	}
}

func TestWriteStorageBuckets_Empty(t *testing.T) {
	var buf bytes.Buffer
	if err := writeStorageBuckets(&buf, []storage.Bucket{}, false); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(buf.String()) != "No buckets." {
		t.Fatalf("empty output = %q", buf.String())
	}

	buf.Reset()
	if err := writeStorageBuckets(&buf, []storage.Bucket{}, true); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(buf.String()) != "[]" {
		t.Fatalf("empty JSON output = %q, want []", buf.String())
	}
}

func TestWriteStorageBuckets_JSONRoundTrips(t *testing.T) {
	var buf bytes.Buffer
	buckets := []storage.Bucket{{Name: "a", Bytes: 1, Objects: 1}, {Name: "b", Bytes: 0, Objects: 0}}
	if err := writeStorageBuckets(&buf, buckets, true); err != nil {
		t.Fatal(err)
	}
	var got []storage.Bucket
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", buf.String(), err)
	}
	if !reflect.DeepEqual(got, buckets) {
		t.Fatalf("round trip = %+v, want %+v", got, buckets)
	}
}

func TestFormatStorageCapacity(t *testing.T) {
	if got := formatStorageCapacity(nil); got != "unknown" {
		t.Fatalf("nil capacity = %q", got)
	}
	got := formatStorageCapacity(&storage.Capacity{TotalBytes: 4 << 30, FreeBytes: 1 << 30})
	if got != "1.0 GiB free of 4.0 GiB" {
		t.Fatalf("capacity = %q", got)
	}
	if got := formatStorageCapacity(&storage.Capacity{TotalBytes: ^uint64(0), FreeBytes: 0}); !strings.Contains(got, "EiB") {
		t.Fatalf("huge capacity = %q", got)
	}
}
