package cmd

import (
	"reflect"
	"testing"
)

func TestParseWorkerQueues(t *testing.T) {
	queues, ok := parseWorkerQueues([]byte(`{"worker":{"queues":["jobs:v1:cpu-general","jobs:v1:gpu-general"]}}`))
	if !ok || len(queues) != 2 || queues[1] != "jobs:v1:gpu-general" {
		t.Fatalf("live queues = %v, reported=%t", queues, ok)
	}
	for _, body := range []string{`{}`, `{"worker":{}}`, `{"worker":{"queues":null}}`, `not json`} {
		if _, ok := parseWorkerQueues([]byte(body)); ok {
			t.Fatalf("accepted missing queue report: %q", body)
		}
	}
}

func TestWorkerQueueMarkerMatchesCurrentWorker(t *testing.T) {
	dir := t.TempDir()
	queues := []string{"jobs:v1:cpu-general", "jobs:v1:gpu-general"}
	if err := writeWorkerQueueMarker(dir, 314, queues); err != nil {
		t.Fatal(err)
	}
	queues[0] = "changed"
	got, ok := readWorkerQueueMarker(dir, 314)
	if !ok || !reflect.DeepEqual(got, []string{"jobs:v1:cpu-general", "jobs:v1:gpu-general"}) {
		t.Fatalf("current worker queues = %v, reported=%t", got, ok)
	}
	if _, ok := readWorkerQueueMarker(dir, 315); ok {
		t.Fatal("accepted a previous worker's queue snapshot")
	}
	if _, ok := readWorkerQueueMarker(dir, 0); ok {
		t.Fatal("accepted a queue snapshot without a live lock holder")
	}
	statusQueues, statusOK := workerQueuesForStatus(0, dir, 314)
	if !statusOK || !reflect.DeepEqual(statusQueues, got) {
		t.Fatalf("status without HTTP listener = %v, reported=%t", statusQueues, statusOK)
	}
	if err := writeWorkerQueueMarker(dir, 314, []string{"jobs:v1:cpu-general"}); err != nil {
		t.Fatal(err)
	}
	got, ok = readWorkerQueueMarker(dir, 314)
	if !ok || !reflect.DeepEqual(got, []string{"jobs:v1:cpu-general"}) {
		t.Fatalf("updated queue snapshot = %v, reported=%t", got, ok)
	}
}
