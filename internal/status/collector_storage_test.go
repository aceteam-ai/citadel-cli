package status

import (
	"reflect"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

func TestStorageCollectorOnlyAdvertisesFilesAndJobs(t *testing.T) {
	collector := NewCollector(CollectorConfig{
		NodeName:            "synthetic-storage",
		StorageWorkspace:    t.TempDir(),
		JobTypes:            func() []string { return []string{"FILE_LIST", "OBJECT_PULL"} },
		PermissionsProvider: func() *config.Permissions { return &config.Permissions{Files: true} },
	})
	snapshot, err := collector.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Capabilities == nil || snapshot.Capabilities.Files == nil || !*snapshot.Capabilities.Files {
		t.Fatal("storage files capability missing")
	}
	if snapshot.Capabilities.GPU == nil || *snapshot.Capabilities.GPU || snapshot.Capabilities.Desktop == nil || *snapshot.Capabilities.Desktop || snapshot.Capabilities.Console == nil || *snapshot.Capabilities.Console {
		t.Fatal("non-storage capability advertised")
	}
	if !reflect.DeepEqual(snapshot.Capabilities.JobTypes, []string{"FILE_LIST", "OBJECT_PULL"}) {
		t.Fatalf("job types = %v", snapshot.Capabilities.JobTypes)
	}
	if snapshot.System.DiskTotalGB <= 0 || snapshot.System.DiskAvailableGB <= 0 {
		t.Fatal("workspace disk missing")
	}
}
